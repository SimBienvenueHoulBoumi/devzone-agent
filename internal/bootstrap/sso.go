package bootstrap

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// ssoNamespace : namespace d'oauth2-proxy et de ses middlewares Traefik (sso-<rôle>).
	ssoNamespace = "sso"
	// ssoSecret : identifiants OIDC et secret de cookie d'oauth2-proxy (clés lues par son chart).
	ssoSecret = "oauth2-proxy"
	// ssoTLSSecret : certificat de auth.<domaine> ; sa clé ca.crt (CA devzone-ca) sert à vérifier Zitadel.
	ssoTLSSecret = "oauth2-proxy-tls"
	// SSOProject : projet Zitadel dont les rôles ouvrent les services (claim « groups »).
	SSOProject = "devzone"
	// ssoApp : application OIDC d'oauth2-proxy dans le projet.
	ssoApp = "oauth2-proxy"
	// ssoAction : action Zitadel qui copie les rôles dans le claim « groups ».
	ssoAction = "groupsClaim"
	// middlewareCRD : CRD des middlewares, installée par le module traefik.
	middlewareCRD = "middlewares.traefik.io"
	// complementTokenFlow et ses déclencheurs : avant les informations utilisateur (4) et avant le jeton (5).
	complementTokenFlow = "2"
)

// SSORoles : rôles du projet devzone ; chacun a son middleware sso-<rôle> (connecté et porteur du rôle).
// portal ouvre la console ; superadmin, sa supervision. Le premier administrateur humain reçoit les deux.
var SSORoles = []struct{ Key, DisplayName string }{
	{"portal", "Console devzone"},
	{"superadmin", "Platform supervision"},
}

// RoleRenames : rôles renommés (infra-ansible #348). Une base Zitadel ancienne ou restaurée peut encore porter
// l'ancienne clé : la nouvelle est créée, chaque accès passe de l'ancienne à la nouvelle, puis l'ancienne est
// supprimée du projet avec ses middlewares (ssoMigrateRenamedRoles, ssoPrepare).
var RoleRenames = []struct{ Old, New, DisplayName string }{
	{"portail", "portal", "Console devzone"},
	{"argocd-lecture", "argocd-read", "Argo CD read-only"},
}

// complementTokenTriggers : déclencheurs du flux auxquels l'action est branchée.
var complementTokenTriggers = []string{"4", "5"}

// groupsClaimScript : ajoute au jeton la liste « groups » des rôles de l'utilisateur, sous deux formes :
// « <rôle> » (middlewares Traefik) et « <organisation>:<rôle> » (projets Argo CD de l'opérateur).
const groupsClaimScript = `function groupsClaim(ctx, api) {
  if (ctx.v1.user.grants == undefined || ctx.v1.user.grants.count == 0) {
    return;
  }
  var groups = [];
  ctx.v1.user.grants.grants.forEach(function (grant) {
    grant.roles.forEach(function (role) {
      groups.push(role);
      groups.push(ctx.v1.user.resourceOwner + ':' + role);
    });
  });
  api.v1.claims.setClaim('groups', groups);
}`

// ssoSetup : ce que la préparation transmet aux valeurs du chart.
type ssoSetup struct {
	ProjectID string
	TraefikIP string
}

// ssoValues : valeurs sans préparation (rendu du catalogue) ; l'installation les remplace par ssoValuesWith.
func ssoValues(req Request) map[string]any { return ssoValuesWith(req, ssoSetup{}) }

// ssoValuesWith : oauth2-proxy derrière auth.<domaine>, fournisseur Zitadel joint par Traefik (hostAliases) et
// vérifié avec la CA de son propre certificat, cookie partagé par tous les services du domaine.
func ssoValuesWith(req Request, s ssoSetup) map[string]any {
	host := req.Host("auth")
	annotations, tls := ingressTLS(req, host, ssoTLSSecret)
	scope := "openid profile email"
	if s.ProjectID != "" {
		scope += " urn:zitadel:iam:org:project:id:" + s.ProjectID + ":aud"
	}
	values := map[string]any{
		"fullnameOverride": "oauth2-proxy",
		"config":           map[string]any{"existingSecret": ssoSecret},
		"extraArgs": map[string]any{
			"provider":             "oidc",
			"oidc-issuer-url":      "https://" + req.Host("zitadel"),
			"provider-ca-file":     "/etc/devzone-ca/ca.crt",
			"redirect-url":         "https://" + host + "/oauth2/callback",
			"scope":                scope,
			"oidc-groups-claim":    "groups",
			"cookie-domain":        "." + req.Domain,
			"whitelist-domain":     "." + req.Domain,
			"cookie-secure":        "true",
			"email-domain":         "*",
			"reverse-proxy":        "true",
			"set-xauthrequest":     "true",
			"skip-provider-button": "true",
			"upstream":             "static://202",
		},
		// Pourquoi le certificat d'auth.<domaine> : émis par la même CA devzone-ca que celui de Zitadel.
		"extraVolumes": []any{map[string]any{
			"name":   "devzone-ca",
			"secret": map[string]any{"secretName": ssoTLSSecret, "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}},
		}},
		"extraVolumeMounts": []any{map[string]any{"name": "devzone-ca", "mountPath": "/etc/devzone-ca", "readOnly": true}},
		"ingress": map[string]any{
			"enabled":     true,
			"className":   IngressClass,
			"path":        "/",
			"pathType":    "Prefix",
			"hosts":       []any{host},
			"annotations": annotations,
			"tls":         tls,
		},
	}
	if s.TraefikIP != "" {
		values["hostAliases"] = []any{map[string]any{"ip": s.TraefikIP, "hostnames": []any{req.Host("zitadel")}}}
	}
	return values
}

// ssoPrepare configure Zitadel (projet, rôles, action, application OIDC, rôles du premier administrateur),
// range une fois les identifiants d'oauth2-proxy, puis applique les middlewares Traefik sso-<rôle>.
func ssoPrepare(ctx context.Context, in *Installer, req Request) error {
	if err := in.cluster.EnsureNamespace(ctx, ssoNamespace); err != nil {
		return err
	}
	var setup ssoSetup
	err := in.withZitadelAdmin(ctx, func(adminToken string) error {
		call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
		projectID, err := ssoProject(call)
		if err != nil {
			return err
		}
		if err := ssoGroupsAction(call); err != nil {
			return err
		}
		if _, err := in.ensureSecret(ctx, secretSpec{ssoNamespace, ssoSecret, "Opaque", func() (map[string]string, error) {
			id, secret, err := ssoOIDCApp(call, projectID, req)
			if err != nil {
				return nil, err
			}
			cookie, err := randomString(32)
			return map[string]string{"client-id": id, "client-secret": secret, "cookie-secret": cookie}, err
		}}); err != nil {
			return err
		}
		if err := ssoMigrateRenamedRoles(call, projectID); err != nil {
			return err
		}
		if err := ssoGrantAdmin(call, projectID); err != nil {
			return err
		}
		setup.ProjectID = projectID
		return nil
	})
	if err != nil {
		return err
	}
	if setup.TraefikIP, err = in.traefikIP(ctx); err != nil {
		return err
	}
	if in.overrides == nil {
		in.overrides = map[string]func(Request) map[string]any{}
	}
	in.overrides["sso"] = func(r Request) map[string]any { return ssoValuesWith(r, setup) }
	if err := in.waitCRDs(ctx, []string{middlewareCRD}, dependencyWait); err != nil {
		return err
	}
	for _, mw := range ssoMiddlewares() {
		if err := in.applyCR(ctx, mw); err != nil {
			return fmt.Errorf("middleware %s: %w", mw.GetName(), err)
		}
	}
	// Middlewares des anciennes clés : plus aucun accès ne les porte.
	for _, r := range RoleRenames {
		for _, name := range []string{"sso-" + r.Old, "sso-" + r.Old + "-role"} {
			if err := in.cluster.DeleteMiddleware(ctx, ssoNamespace, name); err != nil {
				return fmt.Errorf("middleware %s: %w", name, err)
			}
		}
	}
	return nil
}

// traefikIP attend l'adresse du Service Traefik (cible des hostAliases), dans la limite de dependencyWait.
func (in *Installer) traefikIP(ctx context.Context) (string, error) {
	deadline := time.Now().Add(dependencyWait)
	for {
		ip, err := in.cluster.ServiceIP(ctx, traefikNamespace, traefikService)
		if err == nil && ip != "" {
			return ip, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("sso: service %s/%s has no address", traefikNamespace, traefikService)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		in.sleep(5 * time.Second)
	}
}

// zitadelCaller : appel JSON à Zitadel (Installer.zitadelCall).
type zitadelCaller func(method, path string, body, out any, ok ...int) error

// idList : réponse d'une recherche Zitadel réduite aux identifiants.
type idList struct {
	Result []struct {
		ID string `json:"id"`
	} `json:"result"`
}

func byName(field, name string) map[string]any {
	return map[string]any{"queries": []any{map[string]any{
		field: map[string]any{"name": name, "method": "TEXT_QUERY_METHOD_EQUALS"},
	}}}
}

// ssoProject trouve ou crée le projet devzone (rôles dans le jeton) et ajoute les rôles manquants.
func ssoProject(call zitadelCaller) (string, error) {
	var found idList
	if err := call(http.MethodPost, "/management/v1/projects/_search", byName("nameQuery", SSOProject), &found); err != nil {
		return "", err
	}
	var id string
	if len(found.Result) > 0 {
		id = found.Result[0].ID
	} else {
		var created struct {
			ID string `json:"id"`
		}
		if err := call(http.MethodPost, "/management/v1/projects", map[string]any{"name": SSOProject, "projectRoleAssertion": true}, &created); err != nil {
			return "", err
		}
		id = created.ID
	}
	if id == "" {
		return "", fmt.Errorf("%w: no project id", errZitadelNotReady)
	}
	var roles struct {
		Result []struct {
			Key string `json:"key"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/projects/"+id+"/roles/_search", map[string]any{}, &roles); err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, r := range roles.Result {
		have[r.Key] = true
	}
	var missing []any
	for _, r := range SSORoles {
		if !have[r.Key] {
			missing = append(missing, map[string]any{"key": r.Key, "displayName": r.DisplayName})
			have[r.Key] = true
		}
	}
	for _, r := range RoleRenames {
		if have[r.Old] && !have[r.New] {
			missing = append(missing, map[string]any{"key": r.New, "displayName": r.DisplayName})
			have[r.New] = true
		}
	}
	if len(missing) > 0 {
		if err := call(http.MethodPost, "/management/v1/projects/"+id+"/roles/_bulk", map[string]any{"roles": missing}, nil); err != nil {
			return "", err
		}
	}
	return id, nil
}

// ssoGroupsAction trouve, crée ou met à jour l'action groupsClaim et la branche sur le flux Complement Token.
func ssoGroupsAction(call zitadelCaller) error {
	var found struct {
		Result []struct {
			ID     string `json:"id"`
			Script string `json:"script"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/actions/_search", byName("actionNameQuery", ssoAction), &found); err != nil {
		return err
	}
	action := map[string]any{"name": ssoAction, "script": groupsClaimScript, "timeout": "10s", "allowedToFail": true}
	var id string
	switch {
	case len(found.Result) == 0:
		var created struct {
			ID string `json:"id"`
		}
		if err := call(http.MethodPost, "/management/v1/actions", action, &created); err != nil {
			return err
		}
		id = created.ID
	case found.Result[0].Script != groupsClaimScript:
		id = found.Result[0].ID
		if err := call(http.MethodPut, "/management/v1/actions/"+id, action, nil); err != nil {
			return err
		}
	default:
		id = found.Result[0].ID
	}
	var flow struct {
		Flow struct {
			TriggerActions []struct {
				TriggerType struct {
					ID string `json:"id"`
				} `json:"triggerType"`
				Actions []struct {
					ID string `json:"id"`
				} `json:"actions"`
			} `json:"triggerActions"`
		} `json:"flow"`
	}
	if err := call(http.MethodGet, "/management/v1/flows/"+complementTokenFlow, nil, &flow); err != nil {
		return err
	}
	for _, trigger := range complementTokenTriggers {
		var ids []string
		for _, ta := range flow.Flow.TriggerActions {
			if ta.TriggerType.ID != trigger {
				continue
			}
			for _, a := range ta.Actions {
				ids = append(ids, a.ID)
			}
		}
		if contains(ids, id) {
			continue
		}
		// Pourquoi garder les autres : le déclencheur remplace sa liste d'actions, celles d'autres outils restent.
		if err := call(http.MethodPost, "/management/v1/flows/"+complementTokenFlow+"/trigger/"+trigger,
			map[string]any{"actionIds": append(ids, id)}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ssoOIDCApp trouve ou crée l'application oauth2-proxy ; déjà là (Secret perdu), elle reçoit un nouveau secret.
func ssoOIDCApp(call zitadelCaller, projectID string, req Request) (clientID, clientSecret string, err error) {
	apps := "/management/v1/projects/" + projectID + "/apps"
	var found struct {
		Result []struct {
			ID         string `json:"id"`
			OIDCConfig struct {
				ClientID string `json:"clientId"`
			} `json:"oidcConfig"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, apps+"/_search", byName("nameQuery", ssoApp), &found); err != nil {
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
		err = call(http.MethodPost, apps+"/oidc", map[string]any{
			"name":                     ssoApp,
			"redirectUris":             []string{"https://" + req.Host("auth") + "/oauth2/callback"},
			"postLogoutRedirectUris":   []string{"https://" + req.Domain},
			"responseTypes":            []string{"OIDC_RESPONSE_TYPE_CODE"},
			"grantTypes":               []string{"OIDC_GRANT_TYPE_AUTHORIZATION_CODE", "OIDC_GRANT_TYPE_REFRESH_TOKEN"},
			"appType":                  "OIDC_APP_TYPE_WEB",
			"authMethodType":           "OIDC_AUTH_METHOD_TYPE_BASIC",
			"idTokenUserinfoAssertion": true,
			"idTokenRoleAssertion":     true,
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

// ssoGrantAdmin donne au premier administrateur humain (compte admin de Zitadel) tous les rôles du projet.
func ssoGrantAdmin(call zitadelCaller, projectID string) error {
	search := map[string]any{"queries": []any{map[string]any{
		"userNameQuery": map[string]any{"userName": zitadelAdminUser, "method": "TEXT_QUERY_METHOD_EQUALS"},
	}}}
	var users idList
	if err := call(http.MethodPost, "/management/v1/users/_search", search, &users); err != nil {
		return err
	}
	if len(users.Result) == 0 {
		// Zitadel adopté (installé hors devzone) : son administrateur garde ses propres rôles.
		return nil
	}
	userID := users.Result[0].ID
	want := make([]string, 0, len(SSORoles))
	for _, r := range SSORoles {
		want = append(want, r.Key)
	}
	var grants struct {
		Result []struct {
			ID       string   `json:"id"`
			RoleKeys []string `json:"roleKeys"`
		} `json:"result"`
	}
	grantSearch := map[string]any{"queries": []any{
		map[string]any{"userIdQuery": map[string]any{"userId": userID}},
		map[string]any{"projectIdQuery": map[string]any{"projectId": projectID}},
	}}
	if err := call(http.MethodPost, "/management/v1/users/grants/_search", grantSearch, &grants); err != nil {
		return err
	}
	if len(grants.Result) == 0 {
		return call(http.MethodPost, "/management/v1/users/"+userID+"/grants", map[string]any{"projectId": projectID, "roleKeys": want}, nil)
	}
	have := union(grants.Result[0].RoleKeys, want)
	if len(have) == len(grants.Result[0].RoleKeys) {
		return nil
	}
	// Pourquoi l'union : des rôles donnés à la main depuis Zitadel ne sont jamais retirés.
	return call(http.MethodPut, "/management/v1/users/"+userID+"/grants/"+grants.Result[0].ID, map[string]any{"roleKeys": have}, nil)
}

// grantPage : accès lus par page lors de la migration des rôles renommés.
const grantPage = 100

// ssoMigrateRenamedRoles remplace, dans chaque accès du projet, l'ancienne clé d'un rôle renommé par la nouvelle,
// puis supprime les anciens rôles du projet.
func ssoMigrateRenamedRoles(call zitadelCaller, projectID string) error {
	for offset := 0; ; offset += grantPage {
		var grants struct {
			Result []struct {
				ID       string   `json:"id"`
				UserID   string   `json:"userId"`
				RoleKeys []string `json:"roleKeys"`
			} `json:"result"`
		}
		search := map[string]any{
			"query":   map[string]any{"offset": offset, "limit": grantPage},
			"queries": []any{map[string]any{"projectIdQuery": map[string]any{"projectId": projectID}}},
		}
		if err := call(http.MethodPost, "/management/v1/users/grants/_search", search, &grants); err != nil {
			return err
		}
		for _, g := range grants.Result {
			keys, changed := renamedKeys(g.RoleKeys)
			if !changed || g.UserID == "" {
				continue
			}
			body := map[string]any{"roleKeys": keys}
			if err := call(http.MethodPut, "/management/v1/users/"+g.UserID+"/grants/"+g.ID, body, nil); err != nil {
				return err
			}
		}
		if len(grants.Result) < grantPage {
			break
		}
	}
	var roles struct {
		Result []struct {
			Key string `json:"key"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/projects/"+projectID+"/roles/_search", map[string]any{}, &roles); err != nil {
		return err
	}
	for _, r := range roles.Result {
		for _, rn := range RoleRenames {
			if r.Key == rn.Old {
				if err := call(http.MethodDelete, "/management/v1/projects/"+projectID+"/roles/"+rn.Old, nil, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// renamedKeys : clés d'un accès, anciennes clés remplacées par les nouvelles, triées ; changed s'il y en avait.
func renamedKeys(keys []string) (out []string, changed bool) {
	var kept, add []string
	for _, k := range keys {
		renamed := false
		for _, r := range RoleRenames {
			if k == r.Old {
				add, renamed, changed = append(add, r.New), true, true
			}
		}
		if !renamed {
			kept = append(kept, k)
		}
	}
	return union(kept, add), changed
}

// ssoMiddlewares : sso-login (connexion par oauth2-proxy), puis par rôle sso-<rôle>-role (403 sans le rôle) et
// sso-<rôle>, la chaîne à poser sur une route.
func ssoMiddlewares() []*unstructured.Unstructured {
	auth := "http://oauth2-proxy." + ssoNamespace + ".svc.cluster.local/"
	headers := []any{"X-Auth-Request-User", "X-Auth-Request-Email", "X-Auth-Request-Groups"}
	mw := func(name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"name": name, "namespace": ssoNamespace, "labels": map[string]any{ManagedLabel: "true"}},
			"spec":     spec,
		}}
	}
	out := []*unstructured.Unstructured{mw("sso-login", map[string]any{"forwardAuth": map[string]any{
		"address": auth, "trustForwardHeader": true, "authResponseHeaders": headers,
	}})}
	for _, r := range SSORoles {
		key := r.Key
		out = append(out,
			mw("sso-"+key+"-role", map[string]any{"forwardAuth": map[string]any{
				"address": auth + "oauth2/auth?allowed_groups=" + key, "trustForwardHeader": true, "authResponseHeaders": headers,
			}}),
			mw("sso-"+key, map[string]any{"chain": map[string]any{"middlewares": []any{
				map[string]any{"name": "sso-login"}, map[string]any{"name": "sso-" + key + "-role"},
			}}}),
		)
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// union : a puis les éléments de b absents de a, triés pour une comparaison stable.
func union(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, v := range b {
		if !contains(out, v) {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}
