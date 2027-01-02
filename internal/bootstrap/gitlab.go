package bootstrap

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// GitLab : image Omnibus officielle (PostgreSQL externe, Redis et stockage inclus sur un volume), servie par le
// chart générique app-template ; même configuration que le rôle gitlab de la plateforme.
const (
	gitlabNamespace = "gitlab"
	gitlabDBUser    = "gitlab"
	gitlabRootUser  = "root"
	gitlabDatabase  = "gitlab-db"
	// gitlabOIDCSecret : identifiants de l'application OIDC « gitlab » de Zitadel (clés clientId, clientSecret).
	gitlabOIDCSecret = "gitlab-oidc"
	// gitlabConfigSecret : configuration Omnibus (gitlab.rb), clé config.
	gitlabConfigSecret = "gitlab-omnibus"
	// gitlabCallback : retour de la connexion par Zitadel, seule route soumise au rôle gitlab-user (Git, API et
	// runners n'y passent pas).
	gitlabCallback = "/users/auth/openid_connect/callback"
	// traefikNamespace : namespace de Traefik, dont le Service est la cible des hostAliases.
	traefikNamespace = "traefik"
)

// traefikServices : noms possibles du Service de Traefik, celui du module devzone d'abord, puis celui d'un Traefik
// adopté (infra-ansible).
var traefikServices = []string{"devzone-traefik", "traefik"}

// gitlabOIDC : connexion par Zitadel, calculée par la préparation quand la demande la permet.
type gitlabOIDC struct {
	ClientID, ClientSecret string
	// Gated : l'accès est filtré par le rôle gitlab-user (middleware du SSO sur le retour de connexion). Les
	// comptes créés à la connexion sont alors actifs d'emblée ; sinon un administrateur les débloque.
	Gated bool
	// TraefikIP : adresse du Service Traefik, à laquelle le pod résout zitadel.<domaine>.
	TraefikIP string
}

// gitlabWantsOIDC : connexion par Zitadel s'il est demandé ou déjà installé, et si les certificats ont un émetteur ;
// sans émetteur, Traefik sert un certificat par défaut, régénéré à chaque démarrage, que GitLab ne peut tenir pour sûr.
func (in *Installer) gitlabWantsOIDC(ctx context.Context, req Request) (bool, error) {
	if req.TLSIssuer() == "" {
		return false, nil
	}
	if req.has("zitadel") {
		return true, nil
	}
	_, found, err := in.cluster.GetSecret(ctx, "zitadel", zitadelAdminSecret)
	return found, err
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
	oidc, err := in.gitlabSignIn(ctx, req)
	if err != nil {
		return err
	}
	if oidc != nil {
		in.override("gitlab", func(r Request) map[string]any { return gitlabValuesWith(r, oidc) })
	}
	if err := in.gitlabConfig(ctx, req, db["password"], oidc); err != nil {
		return err
	}
	if err := in.waitCRDs(ctx, []string{cnpgClusterCRD}, dependencyWait); err != nil {
		return err
	}
	if err := in.applyCR(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": gitlabDatabase, "namespace": ns},
		"spec": map[string]any{
			// Image épinglée (versions.yaml) : connue du paquet hors ligne, réécrite vers son registre local.
			"imageName":  req.Image(PinnedImage("postgresql")),
			"instances":  int64(1),
			"storage":    map[string]any{"size": "10Gi"},
			"postgresql": singleInstance(),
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
	}}); err != nil {
		return err
	}
	// Arrêtée par un retrait qui a gardé les données.
	return in.cluster.HibernateDatabase(ctx, ns, gitlabDatabase, false)
}

// gitlabSignIn prépare la connexion par Zitadel ; nil : connexion locale seule.
// Une panne ne bloque pas GitLab : neuf, il s'installe avec sa connexion locale et le module le signale ; déjà
// relié à Zitadel, il reste tel quel (errKeepInstalled).
func (in *Installer) gitlabSignIn(ctx context.Context, req Request) (*gitlabOIDC, error) {
	wanted, err := in.gitlabWantsOIDC(ctx, req)
	if err != nil {
		return nil, err
	}
	if !wanted {
		return nil, nil
	}
	oidc, err := in.gitlabOIDCSetup(ctx, req)
	if err == nil {
		return oidc, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	_, linked, readErr := in.cluster.GetSecret(ctx, gitlabNamespace, gitlabOIDCSecret)
	if readErr != nil {
		return nil, readErr
	}
	if linked {
		return nil, fmt.Errorf("%w: %v", errKeepInstalled, err)
	}
	in.warn("gitlab", "single sign-on not set up, local sign-in only: "+err.Error())
	return nil, nil
}

// gitlabConfig range la configuration Omnibus. Déjà là, seul son bloc de connexion est remplacé : réglages et mot
// de passe de la base restent, et l'ancienne configuration est gardée sous config.previous pour un retour arrière.
func (in *Installer) gitlabConfig(ctx context.Context, req Request, dbPassword string, oidc *gitlabOIDC) error {
	current, err := in.ensureSecret(ctx, secretSpec{gitlabNamespace, gitlabConfigSecret, "Opaque", fixed(map[string]string{
		"config": gitlabOmnibusConfig(req, dbPassword, oidc),
	})})
	if err != nil {
		return err
	}
	updated := current["config"]
	if oidc != nil {
		updated = replaceGitlabSignIn(updated, gitlabSignInBlock(req, oidc))
	}
	updated = gitlabEconomy(updated, req.economy)
	if updated == current["config"] {
		return nil
	}
	return in.cluster.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata":   map[string]any{"name": gitlabConfigSecret, "namespace": gitlabNamespace, "labels": map[string]any{ManagedLabel: "true"}},
		"stringData": map[string]any{"config": updated, "config.previous": current["config"]},
	}})
}

// Bornes du mode économe dans gitlab.rb. En fin de fichier : la dernière valeur d'un réglage l'emporte.
const gitlabEconomyStart, gitlabEconomyEnd = "# devzone: economy\n", "# devzone: end of economy\n"

// gitlabEconomy pose ou retire le mode économe : réglages de GitLab pour les petites machines
// (https://docs.gitlab.com/omnibus/settings/memory_constrained_envs/).
func gitlabEconomy(config string, on bool) string {
	if start := strings.Index(config, gitlabEconomyStart); start >= 0 {
		if end := strings.Index(config[start:], gitlabEconomyEnd); end >= 0 {
			config = config[:start] + config[start+end+len(gitlabEconomyEnd):]
		}
	}
	if !on {
		return config
	}
	return strings.TrimRight(config, "\n") + "\n" + gitlabEconomyStart + strings.Join([]string{
		"puma['worker_processes'] = 0",
		"sidekiq['concurrency'] = 5",
		"gitlab_rails['env'] = { 'MALLOC_CONF' => 'dirty_decay_ms:1000,muzzy_decay_ms:1000' }",
		"gitaly['env'] = { 'MALLOC_CONF' => 'dirty_decay_ms:1000,muzzy_decay_ms:1000', 'GITALY_COMMAND_SPAWN_MAX_PARALLEL' => '2' }",
	}, "\n") + "\n" + gitlabEconomyEnd
}

// Bornes du bloc de connexion dans gitlab.rb, tel que gitlabSignInBlock l'écrit.
const gitlabSignInStart, gitlabSignInEnd = "gitlab_rails['omniauth_enabled'] = ", "\n}]\n"

// replaceGitlabSignIn remplace le bloc de connexion de config, ou l'ajoute à la fin s'il n'y en a pas.
func replaceGitlabSignIn(config, block string) string {
	start := strings.Index(config, gitlabSignInStart)
	if start < 0 {
		return strings.TrimRight(config, "\n") + "\n" + block
	}
	end := strings.Index(config[start:], gitlabSignInEnd)
	if end < 0 {
		return config // bloc écrit à la main : laissé tel quel.
	}
	return config[:start] + block + config[start+end+len(gitlabSignInEnd):]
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
	ip, err := in.traefikIP(ctx)
	if err != nil {
		return nil, fmt.Errorf("gitlab: %w", err)
	}
	oidc := &gitlabOIDC{ClientID: creds["clientId"], ClientSecret: creds["clientSecret"], TraefikIP: ip}
	if req.hasSSO() {
		if err := in.ensureServiceRoles(ctx, req, gitlabRole); err != nil {
			return nil, err
		}
		// Avant la configuration de GitLab : la connexion ne s'ouvre qu'une fois le rôle exigé par Zitadel.
		if err := in.withZitadelAdmin(ctx, func(adminToken string) error {
			return syncGitlabAccess(in.zitadelCall(ctx, req.Host("zitadel"), adminToken))
		}); err != nil {
			return nil, err
		}
		if err := in.saveAccess(ctx, req); err != nil {
			return nil, err
		}
		oidc.Gated = true
	}
	return oidc, nil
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
	config := strings.Join(lines, "\n") + "\n"
	if oidc != nil {
		config += gitlabSignInBlock(req, oidc)
	}
	return config
}

// gitlabSignInBlock : bloc de connexion par Zitadel de gitlab.rb. Avec le rôle vérifié par le SSO, la page de
// connexion mène droit à Zitadel ; secours si Zitadel est en panne : /users/sign_in?auto_sign_in=false.
func gitlabSignInBlock(req Request, oidc *gitlabOIDC) string {
	lines := []string{
		gitlabSignInStart + "true",
		"gitlab_rails['omniauth_allow_single_sign_on'] = ['openid_connect']",
		fmt.Sprintf("gitlab_rails['omniauth_block_auto_created_users'] = %t", !oidc.Gated),
		"gitlab_rails['omniauth_auto_link_user'] = ['openid_connect']",
	}
	if oidc.Gated {
		lines = append(lines, "gitlab_rails['omniauth_auto_sign_in_with_provider'] = 'openid_connect'")
	}
	lines = append(lines,
		"gitlab_rails['omniauth_providers'] = [{",
		"  name: 'openid_connect', label: 'Zitadel',",
		"  args: {",
		"    name: 'openid_connect', scope: ['openid', 'profile', 'email'], response_type: 'code',",
		fmt.Sprintf("    issuer: 'https://%s', discovery: true, client_auth_method: 'basic',", req.Host("zitadel")),
		"    uid_field: 'preferred_username', pkce: true,",
		"    client_options: {",
		// Identifiants émis par Zitadel (alphanumériques) : aucun guillemet à échapper.
		fmt.Sprintf("      identifier: '%s', secret: '%s',", oidc.ClientID, oidc.ClientSecret),
		fmt.Sprintf("      redirect_uri: 'https://%s%s'", req.Host("gitlab"), gitlabCallback),
		"    }",
		"  }",
		"}]",
	)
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
			"image": map[string]any{"repository": appImage("gitlab"), "tag": req.tag("gitlab")},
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
	if req.economy {
		controller["pod"] = map[string]any{"annotations": map[string]any{economyAnnotation: "on"}}
	}
	persistence := map[string]any{
		"logs": map[string]any{"type": "emptyDir", "globalMounts": []any{map[string]any{"path": "/var/log/gitlab"}}},
		"shm": map[string]any{
			"type": "emptyDir", "medium": "Memory", "sizeLimit": "256Mi",
			"globalMounts": []any{map[string]any{"path": "/dev/shm"}},
		},
	}
	if oidc != nil {
		pod := map[string]any{
			"hostAliases": []any{map[string]any{"ip": oidc.TraefikIP, "hostnames": []any{req.Host("zitadel")}}},
			// Pourquoi : la configuration est lue dans une variable d'environnement ; sans cette empreinte, un pod
			// déjà lancé garderait l'ancienne.
			"annotations": map[string]any{signInAnnotation: fmt.Sprintf("%x", sha256.Sum256([]byte(gitlabSignInBlock(req, oidc))))},
		}
		if req.economy {
			pod["annotations"].(map[string]any)[economyAnnotation] = "on"
		}
		controller["pod"] = pod
		// Pourquoi attendre : cert-manager émet le certificat après l'ingress, donc après la création du pod. Une
		// autorité publique ne donne pas de ca.crt : rien à copier. Au bout de 5 min, GitLab démarre quand même.
		controller["initContainers"] = map[string]any{"trusted-certs": map[string]any{
			"image": map[string]any{"repository": appImage("gitlab"), "tag": req.tag("gitlab")},
			"command": []any{"sh", "-c", `mkdir -p /etc/gitlab/trusted-certs
i=0
while [ ! -s /ca/tls.crt ] && [ "$i" -lt 60 ]; do i=$((i+1)); sleep 5; done
if [ -s /ca/ca.crt ]; then cp /ca/ca.crt /etc/gitlab/trusted-certs/devzone-ca.crt
else echo "no private authority in gitlab-tls: Zitadel must have a public certificate"; fi`},
		}}
		// ca.crt du certificat gitlab-tls : l'autorité qui signe aussi celui de Zitadel (même émetteur).
		persistence["devzone-ca"] = map[string]any{
			"type": "custom",
			"volumeSpec": map[string]any{"secret": map[string]any{
				"secretName": "gitlab-tls", "optional": true,
				"items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}, map[string]any{"key": "tls.crt", "path": "tls.crt"}},
			}},
			"globalMounts": []any{map[string]any{"path": "/ca", "readOnly": true}},
		}
	}
	route := func(path string) []any {
		return []any{map[string]any{"host": host, "paths": []any{map[string]any{
			"path": path, "pathType": "Prefix",
			"service": map[string]any{"identifier": "gitlab", "port": "http"},
		}}}}
	}
	if oidc != nil && oidc.Gated {
		portalLink(annotations, "GitLab", "Git repositories and CI", gitlabRole.Key)
	} else {
		portalLink(annotations, "GitLab", "Git repositories and CI")
	}
	ingress := map[string]any{"gitlab": map[string]any{
		"className": IngressClass, "annotations": annotations, "hosts": route("/"), "tls": tls,
	}}
	if oidc != nil && oidc.Gated {
		ingress["callback"] = map[string]any{
			"className": IngressClass,
			"annotations": map[string]any{
				"traefik.ingress.kubernetes.io/router.middlewares": req.roleMiddlewareRef(gitlabRole),
				// Pourquoi : cette route technique ne doit pas devenir l'adresse de GitLab montrée par la console.
				"argocd.argoproj.io/ignore-default-links": "true",
			},
			// Même certificat que la route principale, qui seule le demande à cert-manager.
			"hosts": route(gitlabCallback), "tls": tls,
		}
	}
	return map[string]any{
		"controllers": map[string]any{"gitlab": controller},
		"service": map[string]any{"gitlab": map[string]any{
			"controller": "gitlab",
			"ports":      map[string]any{"http": map[string]any{"port": int64(80)}},
		}},
		"ingress":     ingress,
		"persistence": persistence,
	}
}
