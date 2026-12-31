package bootstrap

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	nexusNamespace = "nexus"
	// nexusService : Service du chart (release devzone-nexus) ; son Ingress porte le même nom.
	nexusService = "devzone-nexus-nexus3"
	nexusPort    = 8081
	// nexusIdentityHeader : identifiant Zitadel posé par le SSO, cru par Nexus (realm Rut Auth). Effacé à l'entrée
	// de toutes les routes : il ne doit jamais venir du client.
	nexusIdentityHeader = "X-Auth-Request-User"
	// nexusStrip et nexusAccess : middlewares qui efface l'en-tête, et qui exige l'un des rôles de Nexus.
	nexusStrip, nexusAccess = "strip-identity", "sso-nexus-access"
	// nexusLinked : ConfigMap posée une fois Nexus placé derrière le SSO ; KeepAccess règle alors sa connexion.
	nexusLinked = "devzone-sso"
)

// nexusRoles : rôle de la plateforme et rôle Nexus correspondant ; le premier porté l'emporte.
var nexusRoles = []struct {
	serviceRole
	nexus string
}{
	{serviceRole{"nexus", "Nexus"}, "nx-admin"},
	// nx-anonymous : parcourir, chercher et télécharger dans tous les dépôts, sans rien modifier.
	{serviceRole{"nexus-read", "Nexus (read only)"}, "nx-anonymous"},
}

// nexusPrepare crée le namespace, le mot de passe root de Nexus et sa clé de chiffrement, puis
// place l'interface derrière le SSO quand il y en a un.
func nexusPrepare(ctx context.Context, in *Installer, req Request) error {
	if err := in.cluster.EnsureNamespace(ctx, nexusNamespace); err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{nexusNamespace, "nexus-root", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"password": p}, err
	}}); err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{nexusNamespace, nexusKeySecret, "Opaque", newNexusKey}); err != nil {
		return err
	}
	if !req.hasSSO() || req.TLSIssuer() == "" {
		return nil
	}
	err := in.nexusBehindSSO(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		_, linked, readErr := in.cluster.GetConfigMap(ctx, nexusNamespace, nexusLinked)
		if readErr != nil {
			return readErr
		}
		if linked {
			return fmt.Errorf("%w: %v", errKeepInstalled, err)
		}
		in.warn("nexus", "single sign-on not set up, local sign-in only: "+err.Error())
		return nil
	}
	in.override("nexus", func(r Request) map[string]any { return nexusValuesWith(r, true) })
	return nil
}

// nexusBehindSSO crée les rôles et les routes. Nexus ne croit l'en-tête d'identité que plus tard (syncNexusAccess),
// quand toutes ses routes l'effacent.
func (in *Installer) nexusBehindSSO(ctx context.Context, req Request) error {
	roles, keys := make([]serviceRole, 0, len(nexusRoles)), ""
	for _, r := range nexusRoles {
		roles = append(roles, r.serviceRole)
		if keys != "" {
			keys += ","
		}
		keys += r.Key
	}
	if err := in.ensureServiceRoles(ctx, req, roles...); err != nil {
		return err
	}
	objs := append(accessMiddlewares(req.ssoNS(), nexusAccess, keys), nexusRoutes(req)...)
	objs = append(objs, nexusBrowserRoute(req, keys)...)
	for _, o := range objs {
		if err := in.applyCR(ctx, o); err != nil {
			return fmt.Errorf("%s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	if err := in.saveAccess(ctx, req); err != nil {
		return err
	}
	return in.cluster.Apply(ctx, nexusObject("v1", "ConfigMap", nexusLinked, map[string]any{"data": map[string]any{"header": nexusIdentityHeader}}))
}

func nexusObject(apiVersion, kind, name string, fields map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": nexusNamespace, "labels": map[string]any{ManagedLabel: "true"}},
	}
	for k, v := range fields {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

// nexusUIMiddlewares : en-tête effacé puis connexion et rôle exigés, pour l'interface.
func nexusUIMiddlewares(req Request) string {
	return nexusNamespace + "-" + nexusStrip + "@kubernetescrd," + req.ssoNS() + "-" + nexusAccess + "@kubernetescrd"
}

// nexusRoutes : effacement de l'en-tête, routes hors du chart et accès réseau.
// Les outils de build et l'API ne savent pas se connecter par un navigateur : pas de SSO, Nexus y applique ses
// propres comptes. Leurs chemins, plus longs, passent avant « / » (route du chart).
func nexusRoutes(req Request) []*unstructured.Unstructured {
	ingress := func(name, middlewares string, paths ...string) *unstructured.Unstructured {
		var list []any
		for _, p := range paths {
			list = append(list, map[string]any{"path": p, "pathType": "Prefix", "backend": map[string]any{
				"service": map[string]any{"name": nexusService, "port": map[string]any{"name": "http"}},
			}})
		}
		host := req.Host("nexus")
		o := nexusObject("networking.k8s.io/v1", "Ingress", name, map[string]any{"spec": map[string]any{
			"ingressClassName": IngressClass,
			"rules":            []any{map[string]any{"host": host, "http": map[string]any{"paths": list}}},
			"tls":              []any{map[string]any{"hosts": []any{host}, "secretName": "nexus-tls"}},
		}})
		o.SetAnnotations(map[string]string{"traefik.ingress.kubernetes.io/router.middlewares": middlewares})
		return o
	}
	from := func(namespace string) map[string]any {
		return map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": namespace}}}
	}
	return []*unstructured.Unstructured{
		nexusObject("traefik.io/v1alpha1", "Middleware", nexusStrip, map[string]any{"spec": map[string]any{
			"headers": map[string]any{"customRequestHeaders": map[string]any{nexusIdentityHeader: ""}},
		}}),
		ingress("nexus-api", nexusNamespace+"-"+nexusStrip+"@kubernetescrd", "/repository", "/service/rest", "/v2"),
		// Appels internes de l'interface : derrière le SSO comme elle.
		ingress("nexus-ui-internal", nexusUIMiddlewares(req), "/service/rest/internal"),
		// Seconde barrière : un pod qui joindrait Nexus sans passer par Traefik pourrait écrire l'en-tête lui-même.
		nexusObject("networking.k8s.io/v1", "NetworkPolicy", "nexus-ingress", map[string]any{"spec": map[string]any{
			"podSelector": map[string]any{},
			"policyTypes": []any{"Ingress"},
			"ingress":     []any{map[string]any{"from": []any{from(traefikNamespace), from(nexusNamespace), from("devzone-agent")}}},
		}}),
	}
}

// nexusSessionCookie : cookie de session d'oauth2-proxy, parfois découpé (_oauth2_proxy_0, _1) ; pas _oauth2_proxy_csrf.
const nexusSessionCookie = `(^|; ?)_oauth2_proxy(_[0-9]+)?=`

// nexusBrowserRoute : les pages de Nexus appellent aussi l'API et les dépôts réservés aux outils. Avec le cookie de
// session de devzone, ces adresses passent par le SSO ; sans lui (npm, Maven, CI), nexus-api garde les comptes de Nexus.
// Le cookie ne fait que choisir la route : oauth2-proxy le vérifie, et l'en-tête d'identité du client est effacé avant.
// Middlewares créés ici : une IngressRoute ne peut pas désigner ceux d'un autre namespace.
func nexusBrowserRoute(req Request, roles string) []*unstructured.Unstructured {
	out := []*unstructured.Unstructured{ssoMiddleware(nexusNamespace, "sso-login", map[string]any{"forwardAuth": map[string]any{
		"address": ssoAuthURL(req.ssoNS()), "trustForwardHeader": true, "authResponseHeaders": ssoHeaders(),
	}})}
	out = append(out, accessMiddlewaresVia(req.ssoNS(), nexusNamespace, nexusAccess, roles)...)
	return append(out, nexusObject("traefik.io/v1alpha1", "IngressRoute", "nexus-browser", map[string]any{"spec": map[string]any{
		"entryPoints": []any{"websecure"},
		"routes": []any{map[string]any{
			"kind": "Rule",
			"match": fmt.Sprintf("Host(`%s`) && (PathPrefix(`/service/rest`) || PathPrefix(`/repository`)) && HeaderRegexp(`Cookie`, `%s`)",
				req.Host("nexus"), nexusSessionCookie),
			// Au-dessus des routes des Ingress, dont la priorité est la longueur de leur règle.
			"priority":    int64(1000),
			"middlewares": []any{map[string]any{"name": nexusStrip}, map[string]any{"name": nexusAccess}},
			"services":    []any{map[string]any{"name": nexusService, "port": "http"}},
		}},
		"tls": map[string]any{"secretName": "nexus-tls"},
	}}))
}

// nexusValues : valeurs sans SSO (rendu du catalogue).
func nexusValues(req Request) map[string]any { return nexusValuesWith(req, false) }

// nexusValuesWith : stockage persistant, mot de passe root généré, ingress Traefik sous le domaine ; avec sso,
// l'interface exige la connexion et l'un des rôles de Nexus.
func nexusValuesWith(req Request, sso bool) map[string]any {
	host := req.Host("nexus")
	annotations, tls := ingressTLS(req, host, "nexus-tls")
	roles := []string{}
	if sso {
		annotations["traefik.ingress.kubernetes.io/router.middlewares"] = nexusUIMiddlewares(req)
		for _, r := range nexusRoles {
			roles = append(roles, r.Key)
		}
	}
	portalLink(annotations, "Nexus", "Maven, npm and PyPI libraries", roles...)
	return map[string]any{
		"image":       map[string]any{"tag": appVersion("nexus")},
		"persistence": map[string]any{"enabled": true, "size": "20Gi"},
		// Pourquoi : sans limite propre, le namespace peut en imposer une de 1 Gio, soit la seule mémoire de Java
		// (-Xmx1024m) : Nexus est alors arrêté par manque de mémoire. 3 Gio : la part comptée par le catalogue.
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "250m", "memory": "1536Mi"},
			"limits":   map[string]any{"memory": "3Gi"},
		},
		"rootPassword": map[string]any{"secret": "nexus-root", "key": "password"},
		// Pourquoi sans le Job de configuration du chart : il n'agit qu'en autorisant les scripts, qui exécutent du code
		// dans Nexus. L'agent ferme lui-même l'accès anonyme (hardenNexus) ; ses réglages de premier démarrage restent.
		"config": map[string]any{"enabled": false},
		"properties": []any{
			"nexus.scripts.allowCreation=false", "nexus.scripts.allowExecution=false",
			"nexus.blobstore.provisionDefaults=true", "nexus.skipDefaultRepositories=true",
		},
		"env":               []any{map[string]any{"name": "NEXUS_SECRETS_KEY_FILE", "value": nexusKeyDir + "/" + nexusKeyFile}},
		"extraVolumes":      []any{map[string]any{"name": "secrets-key", "secret": map[string]any{"secretName": nexusKeySecret}}},
		"extraVolumeMounts": []any{map[string]any{"name": "secrets-key", "mountPath": nexusKeyDir, "readOnly": true}},
		"ingress": map[string]any{
			"enabled": true, "ingressClassName": IngressClass, "annotations": annotations,
			"hosts": []any{host}, "tls": tls,
		},
	}
}
