package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// serviceRole : rôle du projet devzone qui ouvre un service installé après le SSO.
type serviceRole struct{ Key, DisplayName string }

// superadminRole : rôle dont les porteurs reçoivent d'office les rôles des nouveaux services.
const superadminRole = "superadmin"

// gitlabRole : ouvre GitLab ; donné et retiré depuis la page Membres de la console.
var gitlabRole = serviceRole{"gitlab-user", "GitLab"}

// has indique si la demande contient le module.
func (r Request) has(module string) bool {
	for _, m := range r.Modules {
		if m.Name == module {
			return true
		}
	}
	return false
}

// hasSSO : un SSO (celui de devzone ou un SSO adopté) peut vérifier les rôles devant un service.
func (r Request) hasSSO() bool { return r.SSONamespace != "" || r.has("sso") }

// ssoNS : namespace des middlewares sso-<rôle>.
func (r Request) ssoNS() string {
	if r.SSONamespace != "" {
		return r.SSONamespace
	}
	return ssoNamespace
}

// roleMiddlewareRef : middleware sso-<rôle>, tel que l'annotation d'un Ingress le désigne.
func (r Request) roleMiddlewareRef(role serviceRole) string {
	return r.ssoNS() + "-sso-" + role.Key + "@kubernetescrd"
}

// ensureServiceRoles crée les rôles dans le projet Zitadel de la plateforme, puis leurs middlewares.
// Pourquoi les middlewares en dernier : tant qu'ils manquent, Traefik refuse la route ; l'accès n'est jamais
// ouvert sans contrôle du rôle.
func (in *Installer) ensureServiceRoles(ctx context.Context, req Request, roles ...serviceRole) error {
	err := in.withZitadelAdmin(ctx, func(adminToken string) error {
		call := in.zitadelCall(ctx, req.Host("zitadel"), adminToken)
		projectID, err := ssoProject(call)
		if err != nil {
			return err
		}
		// Un superadmin qui a retiré son accès ne doit pas le retrouver à chaque passage d'entretien.
		if in.upkeep {
			return addMissingRoles(call, projectID, roles)
		}
		return grantServiceRoles(call, projectID, roles)
	})
	if err != nil {
		return err
	}
	if err := in.waitCRDs(ctx, []string{middlewareCRD}, dependencyWait); err != nil {
		return err
	}
	for _, role := range roles {
		// Nexus a son propre middleware (l'un ou l'autre rôle) : ne pas reprendre le sso-nexus d'un SSO adopté.
		if strings.HasPrefix(role.Key, nexusNamespace) {
			continue
		}
		for _, mw := range roleMiddlewares(req.ssoNS(), role.Key) {
			if err := in.applyCR(ctx, mw); err != nil {
				return fmt.Errorf("middleware %s: %w", mw.GetName(), err)
			}
		}
	}
	return nil
}

// projectGrant : accès d'un utilisateur au projet.
type projectGrant struct {
	ID       string   `json:"id"`
	UserID   string   `json:"userId"`
	RoleKeys []string `json:"roleKeys"`
	State    string   `json:"state"`
	// Identité du porteur, pour les services qui gardent leurs propres comptes.
	UserName  string `json:"userName"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	Email     string `json:"email"`
}

// active : l'accès n'est pas suspendu dans Zitadel.
func (g projectGrant) active() bool { return g.State != "USER_GRANT_STATE_INACTIVE" }

// grantServiceRoles crée les rôles manquants et donne aux superadmins un rôle que personne ne porte encore.
// Pourquoi seulement dans ce cas : un superadmin qui a retiré son propre accès à un service ne le retrouve pas à
// l'installation suivante, et une installation interrompue entre les deux étapes se termine.
func grantServiceRoles(call zitadelCaller, projectID string, roles []serviceRole) error {
	if err := addMissingRoles(call, projectID, roles); err != nil {
		return err
	}
	grants, err := projectGrants(call, projectID)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, g := range grants {
		for _, k := range g.RoleKeys {
			held[k] = true
		}
	}
	var add []string
	for _, r := range roles {
		if !held[r.Key] {
			add = append(add, r.Key)
		}
	}
	if len(add) == 0 {
		return nil
	}
	for _, g := range grants {
		if !contains(g.RoleKeys, superadminRole) || g.UserID == "" {
			continue
		}
		body := map[string]any{"roleKeys": union(g.RoleKeys, add)}
		if err := call(http.MethodPut, "/management/v1/users/"+g.UserID+"/grants/"+g.ID, body, nil); err != nil {
			return err
		}
	}
	return nil
}

// addMissingRoles crée dans le projet les rôles qui n'y sont pas.
func addMissingRoles(call zitadelCaller, projectID string, roles []serviceRole) error {
	var found struct {
		Result []struct {
			Key string `json:"key"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/projects/"+projectID+"/roles/_search", map[string]any{}, &found); err != nil {
		return err
	}
	have := map[string]bool{}
	for _, r := range found.Result {
		have[r.Key] = true
	}
	var missing []any
	for _, r := range roles {
		if !have[r.Key] {
			missing = append(missing, map[string]any{"key": r.Key, "displayName": r.DisplayName})
		}
	}
	if len(missing) > 0 {
		if err := call(http.MethodPost, "/management/v1/projects/"+projectID+"/roles/_bulk", map[string]any{"roles": missing}, nil); err != nil {
			return err
		}
	}
	return nil
}

// projectGrants lit tous les accès du projet, page par page.
func projectGrants(call zitadelCaller, projectID string) ([]projectGrant, error) {
	page := settings.SSOGrantPage
	var all []projectGrant
	for offset := 0; ; offset += page {
		var got struct {
			Details struct {
				Total string `json:"totalResult"`
			} `json:"details"`
			Result []projectGrant `json:"result"`
		}
		if err := call(http.MethodPost, "/management/v1/users/grants/_search", map[string]any{
			"query":   map[string]any{"offset": offset, "limit": page},
			"queries": []any{map[string]any{"projectIdQuery": map[string]any{"projectId": projectID}}},
		}, &got); err != nil {
			return nil, err
		}
		all = append(all, got.Result...)
		if len(got.Result) < page {
			// Pourquoi : une liste incomplète ferait retirer des accès valides.
			if total, err := strconv.Atoi(got.Details.Total); err == nil && total > len(all) {
				return nil, fmt.Errorf("%w: %d accesses listed out of %d", errZitadelNotReady, len(all), total)
			}
			return all, nil
		}
	}
}

// ssoAuthURL : oauth2-proxy du namespace du SSO, appelé par les middlewares.
func ssoAuthURL(namespace string) string {
	return "http://oauth2-proxy." + namespace + ".svc.cluster.local/"
}

// ssoMiddleware : middleware Traefik du SSO.
func ssoMiddleware(namespace, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{ManagedLabel: "true"}},
		"spec":     spec,
	}}
}

// roleMiddlewares : sso-<rôle>-role (403 sans le rôle) et sso-<rôle> (connecté puis porteur du rôle).
func roleMiddlewares(namespace, key string) []*unstructured.Unstructured {
	return accessMiddlewares(namespace, "sso-"+key, key)
}

// accessMiddlewares : <name>-role (403 sans l'un des rôles, séparés par des virgules) et <name> (connecté puis rôle).
func accessMiddlewares(namespace, name, roles string) []*unstructured.Unstructured {
	return accessMiddlewaresVia(namespace, namespace, name, roles)
}

// accessMiddlewaresVia : les mêmes dans un autre namespace que celui d'oauth2-proxy (proxy). Le middleware sso-login
// doit exister dans namespace.
func accessMiddlewaresVia(proxy, namespace, name, roles string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		ssoMiddleware(namespace, name+"-role", map[string]any{"forwardAuth": map[string]any{
			"address": ssoAuthURL(proxy) + "oauth2/auth?allowed_groups=" + roles, "trustForwardHeader": true, "authResponseHeaders": ssoHeaders(),
		}}),
		ssoMiddleware(namespace, name, map[string]any{"chain": map[string]any{"middlewares": []any{
			map[string]any{"name": "sso-login"}, map[string]any{"name": name + "-role"},
		}}}),
	}
}

// portalLink annonce un service à la console : nom, description et rôles qui l'ouvrent (aucun : tout utilisateur).
func portalLink(annotations map[string]any, name, description string, roles ...string) {
	annotations["gethomepage.dev/enabled"] = "true"
	annotations["gethomepage.dev/name"] = name
	annotations["gethomepage.dev/description"] = description
	annotations["gethomepage.dev/group"] = "Plateforme"
	if len(roles) > 0 {
		annotations["devzone.dev/roles"] = strings.Join(roles, ",")
	}
}

func ssoHeaders() []any {
	return []any{"X-Auth-Request-User", "X-Auth-Request-Email", "X-Auth-Request-Groups"}
}

// errKeepInstalled : la préparation a échoué mais le module, déjà installé, fonctionne : il est laissé tel quel.
var errKeepInstalled = errors.New("left as installed")

// warn signale un module installé sans tout ce qui était prévu ; rapporté à la console avec son état.
func (in *Installer) warn(module, message string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.warnings == nil {
		in.warnings = map[string]string{}
	}
	in.warnings[module] = message
}

// Warnings renvoie les avertissements de la dernière installation, par module.
func (in *Installer) Warnings() map[string]string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make(map[string]string, len(in.warnings))
	for k, v := range in.warnings {
		out[k] = v
	}
	return out
}

func (in *Installer) clearWarning(module string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	delete(in.warnings, module)
}

// override remplace, pour cette installation, les valeurs d'un module par celles de sa préparation.
func (in *Installer) override(module string, f func(Request) map[string]any) {
	if in.overrides == nil {
		in.overrides = map[string]func(Request) map[string]any{}
	}
	in.overrides[module] = f
}
