package bootstrap

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// GitLab : image Omnibus officielle (PostgreSQL externe, Redis et stockage inclus sur un volume), servie par le
// chart générique app-template ; même configuration que le rôle gitlab de la plateforme.
const (
	gitlabImage     = "gitlab/gitlab-ce"
	gitlabImageTag  = "19.6.3-ce.0"
	gitlabNamespace = "gitlab"
	gitlabDBUser    = "gitlab"
	gitlabRootUser  = "root"
	// gitlabOIDCSecret : identifiants de l'application OIDC « gitlab » de Zitadel (clés clientId, clientSecret).
	gitlabOIDCSecret = "gitlab-oidc"
	// traefikService : Service du module traefik (Application devzone-traefik), cible des hostAliases.
	traefikNamespace, traefikService = "traefik", "devzone-traefik"
)

// gitlabOIDC : connexion par Zitadel, calculée par la préparation quand la demande la permet.
type gitlabOIDC struct {
	ClientID, ClientSecret string
	// TraefikIP : adresse du Service Traefik, à laquelle le pod résout zitadel.<domaine>.
	TraefikIP string
}

// gitlabWantsOIDC : connexion par Zitadel si zitadel est demandé avec l'émetteur autosigné ; sans émetteur,
// Traefik sert un certificat par défaut, régénéré à chaque démarrage, que GitLab ne peut tenir pour sûr.
func gitlabWantsOIDC(req Request) bool {
	if req.Issuer != IssuerSelfSigned {
		return false
	}
	for _, m := range req.Modules {
		if m.Name == "zitadel" {
			return true
		}
	}
	return false
}

// gitlabPrepare : secrets (base, compte root, configuration Omnibus) puis base CloudNativePG, avant l'Application.
// Le mot de passe de la base est relu s'il existe : la configuration reste cohérente avec la base.
func gitlabPrepare(ctx context.Context, in *Installer, req Request) error {
	ns := gitlabNamespace
	if err := in.cluster.EnsureNamespace(ctx, ns); err != nil {
		return err
	}
	db, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-db-app", "kubernetes.io/basic-auth", func() (map[string]string, error) {
		p, err := randomString(32)
		return map[string]string{"username": gitlabDBUser, "password": p}, err
	}})
	if err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-root", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"username": gitlabRootUser, "password": p}, err
	}}); err != nil {
		return err
	}
	var oidc *gitlabOIDC
	if gitlabWantsOIDC(req) {
		if oidc, err = in.gitlabOIDCSetup(ctx, req); err != nil {
			return err
		}
		if in.overrides == nil {
			in.overrides = map[string]func(Request) map[string]any{}
		}
		in.overrides["gitlab"] = func(r Request) map[string]any { return gitlabValuesWith(r, oidc) }
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-omnibus", "Opaque", fixed(map[string]string{
		"config": gitlabOmnibusConfig(req, db["password"], oidc),
	})}); err != nil {
		return err
	}
	if err := in.waitCRDs(ctx, []string{cnpgClusterCRD}, dependencyWait); err != nil {
		return err
	}
	return in.applyCR(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "gitlab-db", "namespace": ns},
		"spec": map[string]any{
			// Image épinglée (versions.yaml) : connue du paquet hors ligne, réécrite vers son registre local.
			"imageName": req.Image(PinnedImage("postgresql")),
			"instances": int64(1),
			"storage":   map[string]any{"size": "10Gi"},
			"bootstrap": map[string]any{"initdb": map[string]any{
				"database": "gitlabhq_production",
				"owner":    gitlabDBUser,
				"secret":   map[string]any{"name": "gitlab-db-app"},
				// Extensions exigées par GitLab, créées par le superutilisateur à l'initialisation.
				"postInitApplicationSQL": []any{
					"CREATE EXTENSION IF NOT EXISTS pg_trgm",
					"CREATE EXTENSION IF NOT EXISTS btree_gist",
				},
			}},
		},
	}})
}

// gitlabOIDCSetup range une fois les identifiants OIDC (application « gitlab » créée dans Zitadel) et lit
// l'adresse de Traefik ; Zitadel et Traefik viennent d'être demandés à Argo CD, on les attend.
func (in *Installer) gitlabOIDCSetup(ctx context.Context, req Request) (*gitlabOIDC, error) {
	creds, err := in.ensureSecret(ctx, secretSpec{gitlabNamespace, gitlabOIDCSecret, "Opaque", func() (map[string]string, error) {
		var out map[string]string
		err := in.withZitadelAdmin(ctx, func(adminToken string) error {
			id, secret, err := in.gitlabOIDCApp(ctx, req, adminToken)
			if err == nil {
				out = map[string]string{"clientId": id, "clientSecret": secret}
			}
			return err
		})
		return out, err
	}})
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(dependencyWait)
	for {
		ip, err := in.cluster.ServiceIP(ctx, traefikNamespace, traefikService)
		if err == nil && ip != "" {
			return &gitlabOIDC{ClientID: creds["clientId"], ClientSecret: creds["clientSecret"], TraefikIP: ip}, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("gitlab: service %s/%s has no address", traefikNamespace, traefikService)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		in.sleep(5 * time.Second)
	}
}

// gitlabOIDCApp trouve ou crée le projet et l'application OIDC « gitlab » ; une application déjà là (Secret
// perdu) reçoit un nouveau secret client.
func (in *Installer) gitlabOIDCApp(ctx context.Context, req Request, adminToken string) (clientID, clientSecret string, err error) {
	call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
	byName := map[string]any{"queries": []any{map[string]any{
		"nameQuery": map[string]any{"name": "gitlab", "method": "TEXT_QUERY_METHOD_EQUALS"},
	}}}
	var projects struct {
		Result []struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/projects/_search", byName, &projects); err != nil {
		return "", "", err
	}
	var projectID string
	if len(projects.Result) > 0 {
		projectID = projects.Result[0].ID
	} else {
		var created struct {
			ID string `json:"id"`
		}
		if err := call(http.MethodPost, "/management/v1/projects", map[string]any{"name": "gitlab"}, &created); err != nil {
			return "", "", err
		}
		projectID = created.ID
	}
	if projectID == "" {
		return "", "", fmt.Errorf("%w: no project id", errZitadelNotReady)
	}
	apps := "/management/v1/projects/" + projectID + "/apps"
	var found struct {
		Result []struct {
			ID         string `json:"id"`
			OIDCConfig struct {
				ClientID string `json:"clientId"`
			} `json:"oidcConfig"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, apps+"/_search", byName, &found); err != nil {
		return "", "", err
	}
	var app struct {
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
	}
	if len(found.Result) > 0 {
		app.ClientID = found.Result[0].OIDCConfig.ClientID
		err = call(http.MethodPost, apps+"/"+found.Result[0].ID+"/oidc_config/_generate_client_secret", map[string]any{}, &app)
	} else {
		host := req.Host("gitlab")
		err = call(http.MethodPost, apps+"/oidc", map[string]any{
			"name":                     "gitlab",
			"redirectUris":             []string{"https://" + host + "/users/auth/openid_connect/callback"},
			"postLogoutRedirectUris":   []string{"https://" + host},
			"responseTypes":            []string{"OIDC_RESPONSE_TYPE_CODE"},
			"grantTypes":               []string{"OIDC_GRANT_TYPE_AUTHORIZATION_CODE"},
			"appType":                  "OIDC_APP_TYPE_WEB",
			"authMethodType":           "OIDC_AUTH_METHOD_TYPE_BASIC",
			"idTokenUserinfoAssertion": true,
		}, &app)
	}
	if err != nil {
		return "", "", err
	}
	if app.ClientID == "" || app.ClientSecret == "" {
		return "", "", fmt.Errorf("%w: incomplete oidc credentials", errZitadelNotReady)
	}
	return app.ClientID, app.ClientSecret, nil
}

// gitlabOmnibusConfig rend gitlab.rb : TLS terminé par Traefik, base externe, services inutiles coupés ;
// connexion par Zitadel si oidc est fourni (comptes créés bloqués jusqu'à leur validation par l'admin).
func gitlabOmnibusConfig(req Request, dbPassword string, oidc *gitlabOIDC) string {
	lines := []string{
		fmt.Sprintf("external_url 'https://%s'", req.Host("gitlab")),
		"nginx['listen_port'] = 80",
		"nginx['listen_https'] = false",
		"nginx['real_ip_trusted_addresses'] = ['10.0.0.0/8']",
		"nginx['real_ip_header'] = 'X-Forwarded-For'",
		"letsencrypt['enable'] = false",
		"gitlab_rails['trusted_proxies'] = ['10.0.0.0/8']",
		"gitlab_rails['monitoring_whitelist'] = ['127.0.0.0/8', '10.0.0.0/8']",
		"postgresql['enable'] = false",
		"gitlab_rails['db_adapter'] = 'postgresql'",
		"gitlab_rails['db_encoding'] = 'unicode'",
		fmt.Sprintf("gitlab_rails['db_host'] = 'gitlab-db-rw.%s.svc.cluster.local'", gitlabNamespace),
		"gitlab_rails['db_port'] = 5432",
		"gitlab_rails['db_database'] = 'gitlabhq_production'",
		fmt.Sprintf("gitlab_rails['db_username'] = '%s'", gitlabDBUser),
		// Mot de passe tiré par randomString (alphanumérique) : aucun guillemet à échapper.
		fmt.Sprintf("gitlab_rails['db_password'] = '%s'", dbPassword),
		"gitlab_rails['db_sslmode'] = 'require'",
		"gitlab_rails['registry_enabled'] = false",
		"registry['enable'] = false",
		"gitlab_kas['enable'] = false",
		"prometheus_monitoring['enable'] = false",
		"puma['worker_processes'] = 2",
		"sidekiq['concurrency'] = 10",
	}
	if oidc != nil {
		host := req.Host("gitlab")
		lines = append(lines,
			"gitlab_rails['omniauth_enabled'] = true",
			"gitlab_rails['omniauth_allow_single_sign_on'] = ['openid_connect']",
			"gitlab_rails['omniauth_block_auto_created_users'] = true",
			"gitlab_rails['omniauth_auto_link_user'] = ['openid_connect']",
			"gitlab_rails['omniauth_providers'] = [{",
			"  name: 'openid_connect', label: 'Zitadel',",
			"  args: {",
			"    name: 'openid_connect', scope: ['openid', 'profile', 'email'], response_type: 'code',",
			fmt.Sprintf("    issuer: 'https://%s', discovery: true, client_auth_method: 'basic',", req.Host("zitadel")),
			"    uid_field: 'preferred_username', pkce: true,",
			"    client_options: {",
			// Identifiants émis par Zitadel (alphanumériques) : aucun guillemet à échapper.
			fmt.Sprintf("      identifier: '%s', secret: '%s',", oidc.ClientID, oidc.ClientSecret),
			fmt.Sprintf("      redirect_uri: 'https://%s/users/auth/openid_connect/callback'", host),
			"    }",
			"  }",
			"}]",
		)
	}
	return strings.Join(lines, "\n") + "\n"
}

// gitlabValues : valeurs sans connexion par Zitadel (celles du catalogue, avant toute préparation).
func gitlabValues(req Request) map[string]any { return gitlabValuesWith(req, nil) }

// gitlabValuesWith : StatefulSet Omnibus (config et données sur volumes), service HTTP et ingress gitlab.<domaine> ;
// avec oidc, le pod résout zitadel.<domaine> vers Traefik et tient la CA devzone-ca pour sûre (copiée par un
// conteneur d'initialisation : Omnibus réécrit /etc/gitlab/trusted-certs, qui ne peut être en lecture seule).
func gitlabValuesWith(req Request, oidc *gitlabOIDC) map[string]any {
	host := req.Host("gitlab")
	annotations, tls := ingressTLS(req, host, "gitlab-tls")
	probe := func(path string, period, failures int64) map[string]any {
		return map[string]any{"enabled": true, "custom": true, "spec": map[string]any{
			"httpGet":          map[string]any{"path": path, "port": int64(80)},
			"periodSeconds":    period,
			"failureThreshold": failures,
		}}
	}
	secretEnv := func(name, key string) map[string]any {
		return map[string]any{"valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": name, "key": key}}}
	}
	claim := func(name, size, path string) map[string]any {
		return map[string]any{
			"name": name, "accessMode": "ReadWriteOnce", "size": size,
			"globalMounts": []any{map[string]any{"path": path}},
		}
	}
	controller := map[string]any{
		"type": "statefulset",
		"statefulset": map[string]any{"volumeClaimTemplates": []any{
			claim("config", "1Gi", "/etc/gitlab"),
			claim("data", "20Gi", "/var/opt/gitlab"),
		}},
		"containers": map[string]any{"gitlab": map[string]any{
			"image": map[string]any{"repository": gitlabImage, "tag": gitlabImageTag},
			"env": map[string]any{
				"GITLAB_OMNIBUS_CONFIG": secretEnv("gitlab-omnibus", "config"),
				"GITLAB_ROOT_PASSWORD":  secretEnv("gitlab-root", "password"),
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "1", "memory": "4Gi"},
				"limits":   map[string]any{"memory": "6Gi"},
			},
			"probes": map[string]any{
				// Premier démarrage : migrations de la base, jusqu'à 20 minutes.
				"startup":   probe("/-/readiness", 10, 120),
				"readiness": probe("/-/readiness", 15, 3),
				"liveness":  probe("/-/liveness", 30, 5),
			},
		}},
	}
	persistence := map[string]any{
		"logs": map[string]any{"type": "emptyDir", "globalMounts": []any{map[string]any{"path": "/var/log/gitlab"}}},
		"shm": map[string]any{
			"type": "emptyDir", "medium": "Memory", "sizeLimit": "256Mi",
			"globalMounts": []any{map[string]any{"path": "/dev/shm"}},
		},
	}
	if oidc != nil {
		controller["pod"] = map[string]any{"hostAliases": []any{map[string]any{
			"ip": oidc.TraefikIP, "hostnames": []any{req.Host("zitadel")},
		}}}
		controller["initContainers"] = map[string]any{"trusted-certs": map[string]any{
			"image": map[string]any{"repository": gitlabImage, "tag": gitlabImageTag},
			"command": []any{"sh", "-c",
				"mkdir -p /etc/gitlab/trusted-certs && cp /ca/ca.crt /etc/gitlab/trusted-certs/devzone-ca.crt"},
		}}
		// ca.crt du certificat gitlab-tls : la CA devzone-ca, qui signe aussi celui de Zitadel.
		persistence["devzone-ca"] = map[string]any{
			"type": "secret", "name": "gitlab-tls",
			"items":        []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}},
			"globalMounts": []any{map[string]any{"path": "/ca", "readOnly": true}},
		}
	}
	return map[string]any{
		"controllers": map[string]any{"gitlab": controller},
		"service": map[string]any{"gitlab": map[string]any{
			"controller": "gitlab",
			"ports":      map[string]any{"http": map[string]any{"port": int64(80)}},
		}},
		"ingress": map[string]any{"gitlab": map[string]any{
			"className":   IngressClass,
			"annotations": annotations,
			"hosts": []any{map[string]any{"host": host, "paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				"service": map[string]any{"identifier": "gitlab", "port": "http"},
			}}}},
			"tls": tls,
		}},
		"persistence": persistence,
	}
}
