package bootstrap

import (
	"context"
	"crypto/sha256"
	"fmt"
)

// Compte d'administration de Grafana : nom fixe, mot de passe généré dans le cluster.
const grafanaAdminUser = "admin"

const (
	monitoringNamespace = "monitoring"
	// grafanaOIDCSecret : identifiants de l'application « grafana » de Zitadel ; créé en dernier, il vaut preuve que
	// Grafana est relié à la connexion de la plateforme.
	grafanaOIDCSecret = "grafana-oidc"
	// grafanaTLSSecret : certificat de grafana.<domaine> ; sa clé ca.crt sert à vérifier Zitadel (même émetteur).
	grafanaTLSSecret = "grafana-tls"
)

// grafanaRole : ouvre Grafana ; donné et retiré dans la console.
var grafanaRole = serviceRole{"grafana-user", "Grafana"}

// monitoringPrepare crée le namespace et le compte d'administration de Grafana (lu par le chart via existingSecret),
// puis relie Grafana à la connexion de la plateforme quand il y en a une.
func monitoringPrepare(ctx context.Context, in *Installer, req Request) error {
	if err := in.cluster.EnsureNamespace(ctx, monitoringNamespace); err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{monitoringNamespace, "grafana-admin", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"admin-user": grafanaAdminUser, "admin-password": p}, err
	}}); err != nil {
		return err
	}
	if !req.hasSSO() || req.TLSIssuer() == "" {
		return nil
	}
	ip, err := in.grafanaSignIn(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		_, linked, readErr := in.cluster.GetSecret(ctx, monitoringNamespace, grafanaOIDCSecret)
		if readErr != nil {
			return readErr
		}
		if linked {
			return fmt.Errorf("%w: %v", errKeepInstalled, err)
		}
		in.warn("monitoring", "single sign-on not set up, local sign-in only: "+err.Error())
		return nil
	}
	creds, _, err := in.cluster.GetSecret(ctx, monitoringNamespace, grafanaOIDCSecret)
	if err != nil {
		return err
	}
	in.override("monitoring", func(r Request) map[string]any {
		values := monitoringValuesWith(r, ip)
		// Pourquoi : les identifiants sont lus au démarrage ; sans cette empreinte, Grafana garderait les anciens.
		values["grafana"].(map[string]any)["podAnnotations"] = map[string]any{
			signInAnnotation: fmt.Sprintf("%x", sha256.Sum256([]byte(creds["client-id"]+"\n"+creds["client-secret"]))),
		}
		return values
	})
	return nil
}

// grafanaSignIn crée le rôle et son contrôle devant Grafana, puis l'application Zitadel. Renvoie l'adresse de Traefik,
// à laquelle le pod résout zitadel.<domaine>.
func (in *Installer) grafanaSignIn(ctx context.Context, req Request) (string, error) {
	if err := in.ensureServiceRoles(ctx, req, grafanaRole); err != nil {
		return "", err
	}
	ip, err := in.traefikIP(ctx)
	if err != nil {
		return "", err
	}
	_, err = in.ensureSecret(ctx, secretSpec{monitoringNamespace, grafanaOIDCSecret, "Opaque", func() (map[string]string, error) {
		var out map[string]string
		err := in.withZitadelAdmin(ctx, func(adminToken string) error {
			call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
			projectID, err := ssoProject(call)
			if err != nil {
				return err
			}
			url := "https://" + req.Host("grafana")
			id, secret, err := oidcApp(call, projectID, "grafana", url+"/login/generic_oauth", url)
			out = map[string]string{"client-id": id, "client-secret": secret}
			return err
		})
		return out, err
	}})
	return ip, err
}

// memoryBounds : mémoire demandée et limite d'un composant.
func memoryBounds(request, limit string) map[string]any {
	return map[string]any{"requests": map[string]any{"memory": request}, "limits": map[string]any{"memory": limit}}
}

// monitoringValues : valeurs sans connexion de la plateforme (compte local généré).
func monitoringValues(req Request) map[string]any { return monitoringValuesWith(req, "") }

// monitoringValuesWith : Prometheus, Alertmanager et Grafana légers pour un cluster de développement ; Grafana publié
// sous grafana.<domaine>. traefikIP, s'il est donné, relie Grafana à la connexion de la plateforme. Pourquoi sans etcd,
// scheduler, controller-manager ni kube-proxy : leurs métriques ne sont pas joignables sur les distributions visées
// (minikube, Docker Desktop, clusters managés) et produiraient des alertes permanentes. Alertmanager n'a ni adresse
// publique ni destinataire : la console lit ses alertes en cours.
func monitoringValuesWith(req Request, traefikIP string) map[string]any {
	host := req.Host("grafana")
	annotations, tls := ingressTLS(req, host, grafanaTLSSecret)
	off := map[string]any{"enabled": false}
	grafana := map[string]any{
		"admin": map[string]any{
			"existingSecret": "grafana-admin", "userKey": "admin-user", "passwordKey": "admin-password",
		},
		"resources": memoryBounds("448Mi", "768Mi"),
		"sidecar":   map[string]any{"resources": memoryBounds("96Mi", "192Mi")},
	}
	if traefikIP == "" {
		portalLink(annotations, "Grafana", "Metrics and dashboards")
	} else {
		portalLink(annotations, "Grafana", "Metrics and dashboards", grafanaRole.Key)
		annotations["traefik.ingress.kubernetes.io/router.middlewares"] = req.roleMiddlewareRef(grafanaRole)
		zitadel := "https://" + req.Host("zitadel")
		grafana["hostAliases"] = []any{map[string]any{"ip": traefikIP, "hostnames": []any{req.Host("zitadel")}}}
		grafana["envValueFrom"] = map[string]any{
			"GF_AUTH_GENERIC_OAUTH_CLIENT_ID":     secretKey(grafanaOIDCSecret, "client-id"),
			"GF_AUTH_GENERIC_OAUTH_CLIENT_SECRET": secretKey(grafanaOIDCSecret, "client-secret"),
		}
		// ca.crt du certificat de Grafana : l'autorité qui signe aussi celui de Zitadel (même émetteur).
		grafana["extraSecretMounts"] = []any{map[string]any{
			"name": "devzone-ca", "secretName": grafanaTLSSecret, "mountPath": "/etc/devzone-ca", "readOnly": true,
			"items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}},
		}}
		grafana["grafana.ini"] = map[string]any{
			"server": map[string]any{"root_url": "https://" + host},
			"auth.generic_oauth": map[string]any{
				"enabled": true, "name": "devzone", "auto_login": true, "allow_sign_up": true, "use_pkce": true,
				"scopes":               "openid profile email",
				"auth_url":             zitadel + "/oauth/v2/authorize",
				"token_url":            zitadel + "/oauth/v2/token",
				"api_url":              zitadel + "/oidc/v1/userinfo",
				"tls_client_ca":        "/etc/devzone-ca/ca.crt",
				"login_attribute_path": "preferred_username",
				// Le claim groups porte les rôles de la console (action groupsClaim de sso.go).
				"role_attribute_path": "contains(groups[*], '" + superadminRole + "') && 'Admin' || 'Viewer'",
			},
		}
	}
	grafana["ingress"] = map[string]any{
		"enabled": true, "ingressClassName": IngressClass, "annotations": annotations,
		"hosts": []any{host}, "tls": tls,
	}
	return map[string]any{
		"alertmanager": map[string]any{"alertmanagerSpec": map[string]any{
			"replicas": int64(1), "resources": memoryBounds("64Mi", "128Mi"),
		}},
		"kubeEtcd":              off,
		"kubeScheduler":         off,
		"kubeControllerManager": off,
		"kubeProxy":             off,
		"prometheus": map[string]any{"prometheusSpec": map[string]any{
			"retention": "7d",
			"resources": memoryBounds("384Mi", "1536Mi"),
		}},
		"prometheusOperator":       map[string]any{"resources": memoryBounds("64Mi", "192Mi")},
		"kube-state-metrics":       map[string]any{"resources": memoryBounds("48Mi", "128Mi")},
		"prometheus-node-exporter": map[string]any{"resources": memoryBounds("24Mi", "64Mi")},
		"grafana":                  grafana,
	}
}

func secretKey(name, key string) map[string]any {
	return map[string]any{"secretKeyRef": map[string]any{"name": name, "key": key}}
}
