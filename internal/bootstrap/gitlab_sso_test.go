package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// roleZitadel : Zitadel simulé avec un projet, ses rôles et ses accès ; down simule une panne.
type roleZitadel struct {
	fakeZitadel
	down   bool
	roles  []string
	grants []projectGrant
	// projet dédié de GitLab (p2) : rôle exigé, rôles et accès.
	checked      bool
	gitlabRoles  []string
	gitlabGrants []projectGrant
	total        string
}

func (z *roleZitadel) api(ctx context.Context, host, token, method, path string, body, out any) (int, error) {
	if z.down {
		return 0, errors.New("connection refused")
	}
	raw, _ := json.Marshal(body)
	reply := func(v any) (int, error) {
		b, _ := json.Marshal(v)
		return 200, json.Unmarshal(b, out)
	}
	roles, grants := &z.roles, &z.grants
	if strings.Contains(path, "/projects/p2") || strings.Contains(string(raw), `"projectId":"p2"`) {
		roles, grants = &z.gitlabRoles, &z.gitlabGrants
	}
	switch {
	case path == "/management/v1/projects/_search" && strings.Contains(string(raw), `"gitlab"`):
		return reply(map[string]any{"result": []any{map[string]any{"id": "p2", "projectRoleCheck": z.checked}}})
	case strings.HasPrefix(path, "/management/v1/projects/p2/apps"):
		path = strings.Replace(path, "/p2/", "/p1/", 1)
	case method == "PUT" && path == "/management/v1/projects/p2":
		z.checked = true
		return 200, nil
	case method == "POST" && strings.HasPrefix(path, "/management/v1/users/") && strings.HasSuffix(path, "/grants"):
		user := strings.Split(path, "/")[4]
		*grants = append(*grants, projectGrant{ID: "n" + user, UserID: user, RoleKeys: []string{"gitlab-user"}})
		return 200, nil
	case method == "DELETE" && strings.Contains(path, "/grants/"):
		var kept []projectGrant
		for _, g := range z.gitlabGrants {
			if !strings.HasSuffix(path, "/grants/"+g.ID) {
				kept = append(kept, g)
			}
		}
		z.gitlabGrants = kept
		return 200, nil
	case strings.HasSuffix(path, "/roles/_search"):
		var list []map[string]string
		for _, r := range *roles {
			list = append(list, map[string]string{"key": r})
		}
		return reply(map[string]any{"result": list})
	case strings.HasSuffix(path, "/roles/_bulk"):
		var in struct {
			Roles []struct{ Key string } `json:"roles"`
		}
		_ = json.Unmarshal(raw, &in)
		for _, r := range in.Roles {
			*roles = append(*roles, r.Key)
		}
		return 200, nil
	case path == "/management/v1/users/grants/_search":
		return reply(map[string]any{"result": *grants, "details": map[string]any{"totalResult": z.total}})
	case method == "PUT" && strings.Contains(path, "/grants/"):
		var in struct {
			RoleKeys []string `json:"roleKeys"`
		}
		_ = json.Unmarshal(raw, &in)
		for i := range z.grants {
			if strings.HasSuffix(path, "/grants/"+z.grants[i].ID) {
				z.grants[i].RoleKeys = in.RoleKeys
			}
		}
		return 200, nil
	}
	return z.fakeZitadel.api(ctx, host, token, method, path, body, out)
}

// simulateClock : les attentes avancent une horloge simulée, sans durer.
func simulateClock(in *Installer) {
	clock := time.Unix(0, 0)
	in.now = func() time.Time { return clock }
	in.sleep = func(d time.Duration) { clock = clock.Add(d) }
}

// adoptedGitlab : cluster installé par infra-ansible, puis GitLab demandé par une instruction signée.
func adoptedGitlab(t *testing.T) (*recorder, *roleZitadel, *Installer, Request) {
	t.Helper()
	rec := &recorder{
		helm:       map[string]bool{"traefik": true, "cert-manager": true, "cnpg-system": true, "zitadel": true},
		secrets:    map[string]map[string]string{"zitadel/iam-admin-pat": {"pat": "admin-pat"}},
		serviceIPs: map[string]string{"traefik/traefik": "10.96.0.50"},
		configMaps: map[string]map[string]string{adoptionKey: adopted},
	}
	z := &roleZitadel{fakeZitadel: fakeZitadel{existing: true}, roles: []string{"portal", superadminRole}, grants: []projectGrant{
		{ID: "g1", UserID: "u1", RoleKeys: []string{"portal", superadminRole}},
		{ID: "g2", UserID: "u2", RoleKeys: []string{"portal"}},
	}}
	in := NewInstaller(rec)
	in.zitadel = z.api
	simulateClock(in)
	req, err := ParseRequest("modules=traefik,cloudnative-pg,gitlab;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	return rec, z, in, req
}

func (in *Installer) gitlabValuesForTest(t *testing.T, req Request) map[string]any {
	t.Helper()
	resolved, err := in.resolveAdoption(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return in.gitlabApplicationForTest(t, resolved)
}

func TestGitlabUsesTheAdoptedZitadelBehindItsRole(t *testing.T) {
	rec, z, in, req := adoptedGitlab(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	config := rec.secrets["gitlab/gitlab-omnibus"]["config"]
	for _, want := range []string{
		"omniauth_block_auto_created_users'] = false", "omniauth_auto_sign_in_with_provider'] = 'openid_connect'",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("gitlab.rb lacks %q", want)
		}
	}
	values := in.gitlabValuesForTest(t, req)
	mw, _, _ := unstructured.NestedString(values, "ingress", "callback", "annotations", "traefik.ingress.kubernetes.io/router.middlewares")
	if mw != "traefik-sso-gitlab-user@kubernetescrd" {
		t.Errorf("callback middleware = %q", mw)
	}
	main, _, _ := unstructured.NestedMap(values, "ingress", "gitlab", "annotations")
	if _, ok := main["traefik.ingress.kubernetes.io/router.middlewares"]; ok {
		t.Error("the whole of GitLab is behind the SSO: git and the API would break")
	}
	if !strings.Contains(strings.Join(rec.applied, ","), "Middleware/sso-gitlab-user-role,Middleware/sso-gitlab-user") {
		t.Errorf("applied = %v", rec.applied)
	}
	if !contains(z.grants[0].RoleKeys, "gitlab-user") || contains(z.grants[1].RoleKeys, "gitlab-user") {
		t.Errorf("grants = %+v, want the role for the superadmin only", z.grants)
	}
	if len(in.Warnings()) != 0 {
		t.Errorf("warnings = %v", in.Warnings())
	}
}

// Pourquoi : un superadmin qui retire son propre accès ne doit pas le retrouver à l'installation suivante.
func TestGitlabRoleRemovedByTheAdministratorStaysRemoved(t *testing.T) {
	_, z, in, req := adoptedGitlab(t)
	z.roles = append(z.roles, "gitlab-user")
	z.grants[1].RoleKeys = []string{"gitlab-user", "portal"}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if contains(z.grants[0].RoleKeys, "gitlab-user") {
		t.Errorf("role given back: %+v", z.grants[0])
	}
}

func gitlabUsers(z *roleZitadel) string {
	var out []string
	for _, g := range z.gitlabGrants {
		out = append(out, g.UserID)
	}
	return strings.Join(union(nil, out), ",")
}

// Pourquoi dans Zitadel : l'adresse de retour de GitLab s'écrit de plusieurs façons, une règle de route se contourne.
func TestZitadelRefusesGitlabWithoutTheRole(t *testing.T) {
	_, z, in, req := adoptedGitlab(t)
	z.gitlabGrants = []projectGrant{{ID: "old", UserID: "u9", RoleKeys: []string{"gitlab-user"}}}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !z.checked || gitlabUsers(z) != "u1" {
		t.Fatalf("role check = %v, users = %s", z.checked, gitlabUsers(z))
	}
	// Rôle donné à u2 et retiré à u1 dans la console, puis accès suspendu.
	z.grants[0].RoleKeys, z.grants[1].RoleKeys = []string{superadminRole}, []string{"gitlab-user"}
	if err := in.SyncAccess(context.Background()); err != nil || gitlabUsers(z) != "u2" {
		t.Errorf("after the change: %s, %v", gitlabUsers(z), err)
	}
	z.grants[1].State = "USER_GRANT_STATE_INACTIVE"
	if err := in.SyncAccess(context.Background()); err != nil || gitlabUsers(z) != "" {
		t.Errorf("suspended access kept: %s, %v", gitlabUsers(z), err)
	}
}

func TestDoubtfulAnswerRemovesNoAccess(t *testing.T) {
	_, z, in, req := adoptedGitlab(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	z.grants, z.total = nil, "2"
	if err := in.SyncAccess(context.Background()); err == nil || gitlabUsers(z) != "u1" {
		t.Errorf("incomplete list: users = %s, err = %v", gitlabUsers(z), err)
	}
	z.down = true
	if err := in.SyncAccess(context.Background()); err == nil || gitlabUsers(z) != "u1" {
		t.Errorf("outage: users = %s, err = %v", gitlabUsers(z), err)
	}
}

func TestGitlabInstallsWithoutSSOWhenZitadelIsDownThenRetries(t *testing.T) {
	rec, z, in, req := adoptedGitlab(t)
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Zitadel down blocked the install: %v", err)
	}
	if !strings.Contains(strings.Join(rec.applied, ","), "Application/devzone-gitlab") || in.Warnings()["gitlab"] == "" {
		t.Fatalf("applied = %v, warnings = %v", rec.applied, in.Warnings())
	}
	before := rec.secrets["gitlab/gitlab-omnibus"]["config"]
	if strings.Contains(before, "omniauth") {
		t.Error("sign-in configured without Zitadel")
	}
	z.down = false
	in.phase = PhaseDone
	in.retryWarned(context.Background(), req, in.runs)
	after := rec.secrets["gitlab/gitlab-omnibus"]
	if len(in.Warnings()) != 0 || !strings.HasPrefix(after["config"], gitlabEconomy(before, false)) ||
		!strings.Contains(after["config"], "openid_connect") || !strings.Contains(after["config"], gitlabEconomyStart) {
		t.Errorf("warnings = %v, config = %q", in.Warnings(), after["config"])
	}
	if after["config.previous"] != before {
		t.Error("former configuration not kept")
	}
}

func TestRetryStopsWhenAnotherInstallStarted(t *testing.T) {
	rec, z, in, req := adoptedGitlab(t)
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	in.phase, in.runs = PhaseDone, 2
	n := len(rec.applied)
	in.retryWarned(context.Background(), req, 1)
	if len(rec.applied) != n {
		t.Errorf("stale retry applied %v", rec.applied[n:])
	}
}

func TestLinkedGitlabIsLeftUntouchedWhenZitadelIsDown(t *testing.T) {
	rec, z, in, req := adoptedGitlab(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	config, n := rec.secrets["gitlab/gitlab-omnibus"]["config"], len(rec.applied)
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(strings.Join(rec.applied[n:], ","), "Application/devzone-gitlab") || rec.secrets["gitlab/gitlab-omnibus"]["config"] != config {
		t.Error("a working GitLab was changed during the outage")
	}
	if in.Warnings()["gitlab"] == "" {
		t.Error("outage not reported")
	}
}

func TestReplaceGitlabSignInKeepsTheOtherSettings(t *testing.T) {
	req := Request{Domain: "example.org"}
	old := gitlabOmnibusConfig(req, "dbpass", &gitlabOIDC{ClientID: "a", ClientSecret: "b"}) + "custom['setting'] = 1\n"
	got := replaceGitlabSignIn(old, gitlabSignInBlock(req, &gitlabOIDC{ClientID: "c", ClientSecret: "d", Gated: true}))
	if !strings.Contains(got, "dbpass") || !strings.HasSuffix(got, "custom['setting'] = 1\n") ||
		strings.Contains(got, "identifier: 'a'") || strings.Count(got, "omniauth_enabled") != 1 {
		t.Errorf("config = %s", got)
	}
}

// TestDumpGitlabValues écrit les valeurs pour un rendu avec le vrai chart (DEVZONE_DUMP=<fichier>).
func TestDumpGitlabValues(t *testing.T) {
	path := os.Getenv("DEVZONE_DUMP")
	if path == "" {
		t.Skip("DEVZONE_DUMP not set")
	}
	raw, _ := json.Marshal(gitlabValuesWith(Request{Domain: "example.org", ClusterIssuer: "ca", SSONamespace: "traefik"},
		&gitlabOIDC{ClientID: "a", ClientSecret: "b", TraefikIP: "10.0.0.1", Gated: true}))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
