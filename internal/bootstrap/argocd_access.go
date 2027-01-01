package bootstrap

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// argocdAccess : nom de l'interface d'Argo CD (adresse, application OIDC, avertissement).
	argocdAccess = "argocd"
	// argocdOIDCSecret : identifiants OIDC ; Argo CD ne lit que les Secrets portant son étiquette part-of.
	argocdOIDCSecret = "argocd-oidc"
	// argocdUITLS : certificat de argocd.<domaine>. Pourquoi pas argocd-server-tls : Argo CD réserve ce nom.
	argocdUITLS = "argocd-ui-tls"
	// AccessFieldManager : gestionnaire des réglages de connexion d'Argo CD. Pourquoi distinct de FieldManager et de
	// ConfigFieldManager : une nouvelle application du manifeste ou du dépôt de configuration ne les retire pas.
	AccessFieldManager = "devzone-argocd-access"
)

// Rôles d'Argo CD ; donnés et retirés depuis la page Membres de la console.
var (
	argocdReadRole  = serviceRole{"argocd-read", "Argo CD read-only"}
	argocdAdminRole = serviceRole{"argocd-admin", "Argo CD administration"}
)

// argocdOwnKeys : réglages posés par exposeArgoCD, retirés du manifeste (ConfigMap, puis clés).
var argocdOwnKeys = map[string][]string{
	"argocd-cm":      {"url", "admin.enabled"},
	"argocd-rbac-cm": {"policy.csv"},
}

// dropAccessKeys retire du manifeste les réglages de connexion : sinon chaque installation remettrait les valeurs
// par défaut (compte admin local ouvert, adresse d'exemple).
func dropAccessKeys(objs []*unstructured.Unstructured) {
	for _, o := range objs {
		if o.GetKind() != "ConfigMap" {
			continue
		}
		for _, key := range argocdOwnKeys[o.GetName()] {
			unstructured.RemoveNestedField(o.Object, "data", key)
		}
	}
}

// openArgoCD ouvre l'interface d'Argo CD ; une panne est un avertissement, repris comme celui d'un module.
func (in *Installer) openArgoCD(ctx context.Context, req Request) {
	in.clearWarning(argocdAccess)
	// Sans SSO ni autorité, Argo CD reste fermé : ne jamais publier son seul compte admin local.
	if req.Domain == "" || !req.hasSSO() || req.TLSIssuer() == "" {
		return
	}
	if err := in.exposeArgoCD(ctx, req); err != nil {
		in.warn(argocdAccess, "address or single sign-on not set up: "+err.Error())
	}
}

// exposeArgoCD relie Argo CD à Zitadel puis publie argocd.<domaine>. L'adresse vient en dernier : à ce moment la
// connexion passe par Zitadel et le compte admin local est fermé (secours : « argocd admin » avec le kubeconfig).
func (in *Installer) exposeArgoCD(ctx context.Context, req Request) error {
	external, err := in.cluster.HelmReleasePresent(ctx, ArgoNamespace, "")
	if err != nil || external {
		return err
	}
	address := "https://" + req.Host(argocdAccess)
	creds, err := in.ensureLabeledSecret(ctx, secretSpec{ArgoNamespace, argocdOIDCSecret, "Opaque", func() (map[string]string, error) {
		var out map[string]string
		err := in.withZitadelAdmin(ctx, func(adminToken string) error {
			call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
			projectID, err := ssoProject(call)
			if err != nil {
				return err
			}
			id, secret, err := oidcApp(call, projectID, argocdAccess, address+"/auth/callback", address)
			out = map[string]string{"clientId": id, "clientSecret": secret}
			return err
		})
		return out, err
	}}, map[string]string{"app.kubernetes.io/part-of": "argocd"})
	if err != nil {
		return err
	}
	if creds["clientId"] == "" {
		return fmt.Errorf("secret %s/%s: no clientId", ArgoNamespace, argocdOIDCSecret)
	}
	if err := in.withZitadelAdmin(ctx, func(adminToken string) error {
		call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
		projectID, err := ssoProject(call)
		if err != nil {
			return err
		}
		return grantServiceRoles(call, projectID, []serviceRole{argocdReadRole, argocdAdminRole})
	}); err != nil {
		return err
	}
	ip, err := in.traefikIP(ctx)
	if err != nil {
		return err
	}
	if err := in.applyCR(ctx, argocdCertificate(req)); err != nil {
		return fmt.Errorf("certificate %s: %w", argocdUITLS, err)
	}
	ca, err := in.issuedCA(ctx, ArgoNamespace, argocdUITLS)
	if err != nil {
		return err
	}
	for _, o := range append(argocdSignIn(req, ca, ip), argocdIngress(req)) {
		if err := in.applyAccess(ctx, o); err != nil {
			return fmt.Errorf("argo cd %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return nil
}

// issuedCA attend le certificat et renvoie son autorité ; vide si elle est publique, donc déjà reconnue.
func (in *Installer) issuedCA(ctx context.Context, namespace, name string) (string, error) {
	deadline := in.now().Add(dependencyWait)
	for {
		data, found, err := in.cluster.GetSecret(ctx, namespace, name)
		if err != nil {
			return "", err
		}
		if found && data["tls.crt"] != "" {
			return data["ca.crt"], nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if in.now().After(deadline) {
			return "", fmt.Errorf("certificate %s/%s not issued", namespace, name)
		}
		in.sleep(5 * time.Second)
	}
}

func (in *Installer) applyAccess(ctx context.Context, obj *unstructured.Unstructured) error {
	if m, ok := in.cluster.(managerApplier); ok {
		return m.ApplyAs(ctx, AccessFieldManager, obj)
	}
	return in.cluster.Apply(ctx, obj)
}

func argocdCertificate(req Request) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": argocdUITLS, "namespace": ArgoNamespace, "labels": map[string]any{ManagedLabel: "true"}},
		"spec": map[string]any{
			"secretName": argocdUITLS,
			"dnsNames":   []any{req.Host(argocdAccess)},
			"issuerRef":  map[string]any{"name": req.TLSIssuer(), "kind": "ClusterIssuer", "group": "cert-manager.io"},
		},
	}}
}

// argocdSignIn : droits par rôle, connexion par Zitadel (joint par Traefik), compte admin local fermé.
func argocdSignIn(req Request, ca, traefikIP string) []*unstructured.Unstructured {
	oidc := []string{
		"name: Zitadel",
		"issuer: https://" + req.Host("zitadel"),
		"clientID: $" + argocdOIDCSecret + ":clientId",
		"clientSecret: $" + argocdOIDCSecret + ":clientSecret",
		"requestedScopes: [openid, profile, email]",
	}
	if ca = strings.TrimSpace(ca); ca != "" {
		oidc = append(oidc, "rootCA: |", "  "+strings.ReplaceAll(ca, "\n", "\n  "))
	}
	configMap := func(name string, data map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": name, "namespace": ArgoNamespace}, "data": data,
		}}
	}
	return []*unstructured.Unstructured{
		// policy.default reste vide (manifeste) : sans l'un de ces rôles, rien n'est visible.
		configMap("argocd-rbac-cm", map[string]any{
			"policy.csv": "g, " + argocdAdminRole.Key + ", role:admin\ng, " + argocdReadRole.Key + ", role:readonly\n",
		}),
		{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": "argocd-server", "namespace": ArgoNamespace},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"hostAliases": []any{map[string]any{"ip": traefikIP, "hostnames": []any{req.Host("zitadel")}}},
			}}},
		}},
		configMap("argocd-cm", map[string]any{
			"url": "https://" + req.Host(argocdAccess), "admin.enabled": "false", "oidc.config": strings.Join(oidc, "\n") + "\n",
		}),
	}
}

// argocdIngress publie l'interface et l'annonce à la console ; le lien mène droit à la connexion par Zitadel.
func argocdIngress(req Request) *unstructured.Unstructured {
	host := req.Host(argocdAccess)
	annotations := map[string]any{
		"gethomepage.dev/href": "https://" + host + "/auth/login?return_url=https%3A%2F%2F" + host + "%2Fapplications",
	}
	portalLink(annotations, "Argo CD", "GitOps deployments", argocdReadRole.Key, argocdAdminRole.Key)
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
		"metadata": map[string]any{
			"name": "argocd-server", "namespace": ArgoNamespace,
			"labels": map[string]any{ManagedLabel: "true"}, "annotations": annotations,
		},
		"spec": map[string]any{
			"ingressClassName": IngressClass,
			"tls":              []any{map[string]any{"hosts": []any{host}, "secretName": argocdUITLS}},
			"rules": []any{map[string]any{"host": host, "http": map[string]any{"paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				// server.insecure (manifeste) : Traefik termine le HTTPS.
				"backend": map[string]any{"service": map[string]any{"name": "argocd-server", "port": map[string]any{"number": int64(80)}}},
			}}}}},
		},
	}}
}
