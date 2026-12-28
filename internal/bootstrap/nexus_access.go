package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// nexusAPI : appel JSON à l'API REST de Nexus sous le compte root ; version est celle annoncée par la réponse.
type nexusAPI func(ctx context.Context, password, method, path string, in, out any) (version string, err error)

// newNexusHTTP appelle Nexus à l'adresse que donne base ; un échec de connexion appelle broken (voir newZitadelHTTPVia).
func newNexusHTTP(base func(context.Context) (string, error), broken func()) nexusAPI {
	client := &http.Client{Timeout: 15 * time.Second}
	return func(ctx context.Context, password, method, path string, in, out any) (string, error) {
		url, err := base(ctx)
		if err != nil {
			return "", err
		}
		payload, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, method, url+"/service/rest/v1"+path, bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.SetBasicAuth("admin", password)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			broken()
			return "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode/100 != 2 {
			// Le corps peut reprendre la demande (mot de passe d'un compte créé) : il n'est pas rapporté.
			return "", fmt.Errorf("%s %s: status %d", method, path, resp.StatusCode)
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return "", fmt.Errorf("%s %s: %w", method, path, err)
			}
		}
		return strings.TrimPrefix(resp.Header.Get("Server"), "Nexus/"), nil
	}
}

// nexusUser : compte local de Nexus.
type nexusUser struct {
	UserID       string   `json:"userId"`
	FirstName    string   `json:"firstName"`
	LastName     string   `json:"lastName"`
	EmailAddress string   `json:"emailAddress"`
	Source       string   `json:"source"`
	Status       string   `json:"status"`
	Roles        []string `json:"roles"`
	Password     string   `json:"password,omitempty"`
}

// zitadelUserID : seuls les comptes nommés par un identifiant Zitadel sont gérés ; jamais admin ni un compte de CI.
var zitadelUserID = regexp.MustCompile(`^[0-9]{10,}$`)

const rutRealm = "rutauth-realm"

// syncNexusAccess tient les comptes Nexus à jour, puis active la connexion par l'en-tête du SSO.
// Pourquoi des comptes : Nexus CE n'a pas d'OIDC, et n'accepte par cet en-tête qu'un compte qui existe chez lui.
func (in *Installer) syncNexusAccess(ctx context.Context, grants []projectGrant) error {
	root, found, err := in.cluster.GetSecret(ctx, nexusNamespace, "nexus-root")
	if err != nil {
		return err
	}
	if !found {
		return errors.New("secret nexus/nexus-root absent")
	}
	call := func(method, path string, body, out any) (string, error) {
		return in.nexus(ctx, root["password"], method, path, body, out)
	}
	var users []nexusUser
	version, err := call(http.MethodGet, "/security/users?source=default", nil, &users)
	if err != nil {
		return err
	}
	for _, a := range planNexusUsers(grants, users) {
		method, path := http.MethodPut, "/security/users/"+a.UserID
		if a.Password != "" {
			method, path = http.MethodPost, "/security/users"
		}
		if _, err := call(method, path, a, nil); err != nil {
			return err
		}
	}
	return in.enableNexusHeader(ctx, version, call)
}

// enableNexusHeader fait accepter l'en-tête du SSO, seulement sur une version corrigée et une fois que la route de
// l'interface l'efface (la route de l'API est posée avec son middleware, avant l'Application).
func (in *Installer) enableNexusHeader(ctx context.Context, version string, call func(string, string, any, any) (string, error)) error {
	var realms []string
	if _, err := call(http.MethodGet, "/security/realms/active", nil, &realms); err != nil {
		return err
	}
	var capabilities []struct {
		Type string `json:"type"`
	}
	if _, err := call(http.MethodGet, "/capabilities", nil, &capabilities); err != nil {
		return err
	}
	enabled := false
	for _, c := range capabilities {
		enabled = enabled || c.Type == "rutauth"
	}
	if enabled && contains(realms, rutRealm) {
		return nil
	}
	if !nexusVersionSafe(version) {
		return fmt.Errorf("version %q: single sign-on needs 3.98.0 or later (CVE-2026-113374)", version)
	}
	middlewares, err := in.cluster.IngressMiddlewares(ctx, nexusNamespace, nexusService)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(middlewares, nexusNamespace+"-"+nexusStrip+"@kubernetescrd,") {
		return errors.New("route not behind the single sign-on yet")
	}
	if !enabled {
		if _, err := call(http.MethodPost, "/capabilities", map[string]any{
			"type": "rutauth", "enabled": true, "properties": map[string]any{"httpHeader": nexusIdentityHeader},
		}, nil); err != nil {
			return err
		}
	}
	// Pourquoi relire : créer la capacité active déjà le realm dans certaines versions.
	if _, err := call(http.MethodGet, "/security/realms/active", nil, &realms); err != nil || contains(realms, rutRealm) {
		return err
	}
	_, err = call(http.MethodPut, "/security/realms/active", append(realms, rutRealm), nil)
	return err
}

// nexusVersionSafe : 3.98.0 ou plus récent (« 3.98.3-01 (COMMUNITY) ») ; une version illisible est refusée.
func nexusVersionSafe(version string) bool {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 3 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major > 3 || major == 3 && minor >= 98)
}

// planNexusUsers compare les accès de la plateforme et les comptes de Nexus ; renvoie les comptes à créer (avec un
// mot de passe jamais utilisé, exigé par l'API) ou à modifier. Un accès retiré désactive le compte sans le supprimer.
func planNexusUsers(grants []projectGrant, existing []nexusUser) []nexusUser {
	have := map[string]nexusUser{}
	for _, u := range existing {
		have[u.UserID] = u
	}
	wanted := map[string]bool{}
	var out []nexusUser
	for _, g := range grants {
		role := nexusRoleOf(g)
		if role == "" || !zitadelUserID.MatchString(g.UserID) || wanted[g.UserID] {
			continue
		}
		wanted[g.UserID] = true
		u, ok := have[g.UserID]
		if ok && u.Status == "active" && len(u.Roles) == 1 && u.Roles[0] == role {
			continue
		}
		if !ok {
			password, err := strongPassword()
			if err != nil {
				continue
			}
			u = nexusUser{
				UserID: g.UserID, Source: "default", Password: password,
				FirstName: firstNonEmpty(g.FirstName, firstNonEmpty(g.UserName, g.UserID)), LastName: firstNonEmpty(g.LastName, "Zitadel"),
				EmailAddress: firstNonEmpty(g.Email, g.UserID+"@devzone.invalid"),
			}
		}
		u.Status, u.Roles = "active", []string{role}
		out = append(out, u)
	}
	for _, u := range existing {
		if !wanted[u.UserID] && zitadelUserID.MatchString(u.UserID) && u.Status == "active" {
			u.Status = "disabled"
			out = append(out, u)
		}
	}
	return out
}

// nexusRoleOf : rôle Nexus que donne un accès de la plateforme ; vide, aucun.
func nexusRoleOf(g projectGrant) string {
	if !g.active() {
		return ""
	}
	for _, r := range nexusRoles {
		if contains(g.RoleKeys, r.Key) {
			return r.nexus
		}
	}
	return ""
}
