package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ssoZitadel is a fake Zitadel API for the sso module: state set by the test, every call recorded with its body.
type ssoZitadel struct {
	calls []string
	// project, app, action: already present in Zitadel.
	project, app, action bool
	// actionScript: script of the existing action; triggers: actions already on trigger 4 and 5.
	actionScript string
	triggers     []string
	// roles: role keys of the project; grant: roles already granted to admin ("" = no grant).
	roles []string
	grant []string
}

func (z *ssoZitadel) api(_ context.Context, _, _, method, path string, in, out any) (int, error) {
	body, _ := json.Marshal(in)
	z.calls = append(z.calls, method+" "+path+" "+string(body))
	set := func(v string) { _ = json.Unmarshal([]byte(v), out) }
	list := func(ok bool, item string) {
		if ok {
			set(`{"result":[` + item + `]}`)
		} else {
			set(`{}`)
		}
	}
	switch path {
	case "/management/v1/projects/_search":
		list(z.project, `{"id":"p1"}`)
	case "/management/v1/projects":
		set(`{"id":"p1"}`)
	case "/management/v1/projects/p1/roles/_search":
		var items []string
		for _, r := range z.roles {
			items = append(items, `{"key":"`+r+`"}`)
		}
		list(len(items) > 0, strings.Join(items, ","))
	case "/management/v1/actions/_search":
		script, _ := json.Marshal(z.actionScript)
		list(z.action, `{"id":"act1","script":`+string(script)+`}`)
	case "/management/v1/actions":
		set(`{"id":"act1"}`)
	case "/management/v1/flows/2":
		var ids []string
		for _, id := range z.triggers {
			ids = append(ids, `{"id":"`+id+`"}`)
		}
		a := strings.Join(ids, ",")
		set(`{"flow":{"triggerActions":[{"triggerType":{"id":"4"},"actions":[` + a + `]},{"triggerType":{"id":"5"},"actions":[` + a + `]}]}}`)
	case "/management/v1/projects/p1/apps/_search":
		list(z.app, `{"id":"a1","oidcConfig":{"clientId":"cid"}}`)
	case "/management/v1/projects/p1/apps/oidc":
		set(`{"clientId":"cid","clientSecret":"csec"}`)
	case "/management/v1/projects/p1/apps/a1/oidc_config/_generate_client_secret":
		set(`{"clientSecret":"csec2"}`)
	case "/management/v1/users/_search":
		set(`{"result":[{"id":"u1"}]}`)
	case "/management/v1/users/grants/_search":
		if z.grant == nil {
			set(`{}`)
		} else {
			keys, _ := json.Marshal(z.grant)
			set(`{"result":[{"id":"g1","userId":"u1","roleKeys":` + string(keys) + `}]}`)
		}
	}
	return 200, nil
}

// called returns the calls whose method and path start with prefix.
func (z *ssoZitadel) called(prefix string) []string {
	var out []string
	for _, c := range z.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func ssoRecorder() *recorder {
	return &recorder{
		// Argo CD is left alone: these tests look at the sso module only (see argocd_access_test.go).
		helm:       map[string]bool{ArgoNamespace: true},
		secrets:    map[string]map[string]string{"zitadel/iam-admin-pat": {"pat": "admin-pat"}},
		serviceIPs: map[string]string{"traefik/devzone-traefik": "10.96.0.50"},
	}
}

func ssoRequest(t *testing.T) Request {
	t.Helper()
	req, err := ParseRequest("modules=traefik,cert-manager,cloudnative-pg,zitadel,sso;domain=example.org;issuer=selfsigned")
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSSOModuleNeedsTheSelfSignedIssuer(t *testing.T) {
	if _, err := ParseRequest("modules=traefik,cert-manager,cloudnative-pg,zitadel,sso;domain=example.org"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest: oauth2-proxy mounts the CA of its certificate", err)
	}
	if _, err := ParseRequest("modules=traefik,cert-manager,sso;domain=example.org;issuer=selfsigned"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest: sso requires zitadel", err)
	}
}

func TestSSOPrepareConfiguresZitadelOnAFreshInstance(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	z := &ssoZitadel{}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if c := z.called("POST /management/v1/projects "); len(c) != 1 || !strings.Contains(c[0], `"projectRoleAssertion":true`) {
		t.Errorf("project creation = %v", c)
	}
	if c := z.called("POST /management/v1/projects/p1/roles/_bulk"); len(c) != 1 || !strings.Contains(c[0], `"portal"`) || !strings.Contains(c[0], `"superadmin"`) {
		t.Errorf("roles = %v", c)
	}
	if c := z.called("POST /management/v1/actions "); len(c) != 1 || !strings.Contains(c[0], "setClaim('groups'") {
		t.Errorf("action creation = %v", c)
	}
	for _, trig := range []string{"4", "5"} {
		if c := z.called("POST /management/v1/flows/2/trigger/" + trig); len(c) != 1 || !strings.Contains(c[0], `"actionIds":["act1"]`) {
			t.Errorf("trigger %s = %v", trig, c)
		}
	}
	if c := z.called("POST /management/v1/projects/p1/apps/oidc"); len(c) != 1 || !strings.Contains(c[0], "https://auth.example.org/oauth2/callback") {
		t.Errorf("oidc app = %v", c)
	}
	if c := z.called("POST /management/v1/users/u1/grants"); len(c) != 1 || !strings.Contains(c[0], `"roleKeys":["portal","superadmin"]`) {
		t.Errorf("admin grant = %v", c)
	}
	s := rec.secrets["sso/oauth2-proxy"]
	if s["client-id"] != "cid" || s["client-secret"] != "csec" || len(s["cookie-secret"]) != 32 {
		t.Errorf("oauth2-proxy secret = %v (the cookie secret must be 32 bytes)", s)
	}
	for _, want := range []string{"Middleware/sso-login", "Middleware/sso-portal-role", "Middleware/sso-portal", "Middleware/sso-superadmin"} {
		if !contains(rec.applied, want) {
			t.Errorf("%s not applied: %v", want, rec.applied)
		}
	}
}

func TestSSOPrepareKeepsWhatZitadelAlreadyHas(t *testing.T) {
	rec := ssoRecorder()
	rec.secrets["sso/oauth2-proxy"] = map[string]string{"client-id": "cid", "client-secret": "kept", "cookie-secret": "kept"}
	in := NewInstaller(rec)
	simulateClock(in)
	z := &ssoZitadel{
		project: true, app: true, action: true, actionScript: groupsClaimScript, triggers: []string{"other", "act1"},
		roles: []string{"portal", "superadmin"}, grant: []string{"portal", "superadmin", "nexus"},
	}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, prefix := range []string{
		"POST /management/v1/projects ", "POST /management/v1/projects/p1/roles/_bulk", "POST /management/v1/actions ",
		"PUT /management/v1/actions/", "POST /management/v1/flows/2/trigger/", "POST /management/v1/projects/p1/apps/",
		"POST /management/v1/users/u1/grants", "PUT /management/v1/users/u1/grants/",
	} {
		if c := z.called(prefix); len(c) > 0 {
			t.Errorf("unexpected write %v: everything was already configured", c)
		}
	}
	if rec.secrets["sso/oauth2-proxy"]["client-secret"] != "kept" {
		t.Error("the stored client secret was replaced: signed-in sessions would break")
	}
}

func TestSSOPrepareRepairsADriftedAction(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	z := &ssoZitadel{project: true, app: true, action: true, actionScript: "old", triggers: []string{"other"},
		roles: []string{"portal"}, grant: []string{"nexus"}}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if c := z.called("PUT /management/v1/actions/act1"); len(c) != 1 {
		t.Errorf("action update = %v", z.calls)
	}
	if c := z.called("POST /management/v1/flows/2/trigger/4"); len(c) != 1 || !strings.Contains(c[0], `"actionIds":["other","act1"]`) {
		t.Errorf("trigger 4 must keep the other action: %v", c)
	}
	if c := z.called("POST /management/v1/projects/p1/roles/_bulk"); len(c) != 1 || strings.Contains(c[0], `"portal"`) {
		t.Errorf("only the missing role is added: %v", c)
	}
	if c := z.called("POST /management/v1/projects/p1/apps/a1/oidc_config/_generate_client_secret"); len(c) != 1 {
		t.Errorf("a lost Secret gets a new client secret: %v", z.calls)
	}
	if c := z.called("PUT /management/v1/users/u1/grants/g1"); len(c) != 1 || !strings.Contains(c[0], `"roleKeys":["nexus","portal","superadmin"]`) {
		t.Errorf("grant must keep the roles given by hand: %v", c)
	}
}

// Pourquoi : une base Zitadel restaurée porte encore les anciennes clés ; elles deviennent les nouvelles, puis les
// anciens rôles et leurs middlewares disparaissent.
func TestSSOPrepareReplacesTheFormerRoleKeys(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	z := &ssoZitadel{project: true, app: true, action: true, actionScript: groupsClaimScript, triggers: []string{"act1"},
		roles: []string{"portail", "argocd-lecture", "superadmin"}, grant: []string{"argocd-lecture", "nexus", "portail"}}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	c := z.called("POST /management/v1/projects/p1/roles/_bulk")
	if len(c) != 1 || !strings.Contains(c[0], `"key":"portal"`) || !strings.Contains(c[0], `"key":"argocd-read"`) {
		t.Fatalf("new role keys = %v", c)
	}
	c = z.called("PUT /management/v1/users/u1/grants/g1")
	if len(c) == 0 || !strings.Contains(c[0], `"roleKeys":["argocd-read","nexus","portal"]`) {
		t.Fatalf("migrated grant = %v", c)
	}
	for _, key := range []string{"portail", "argocd-lecture"} {
		if c := z.called("DELETE /management/v1/projects/p1/roles/" + key); len(c) != 1 {
			t.Errorf("role %s not deleted: %v", key, z.calls)
		}
	}
	if c := z.called("DELETE /management/v1/projects/p1/roles/superadmin"); len(c) != 0 {
		t.Errorf("a current role was deleted: %v", c)
	}
	for _, name := range []string{"sso/sso-portail", "sso/sso-portail-role", "sso/sso-argocd-lecture-role"} {
		if !contains(rec.deletedMiddlewares, name) {
			t.Errorf("middleware %s not deleted: %v", name, rec.deletedMiddlewares)
		}
	}
}

func TestSSOMiddlewaresAcceptTheirOwnRoleOnly(t *testing.T) {
	for _, mw := range ssoMiddlewares() {
		addr, ok, _ := unstructured.NestedString(mw.Object, "spec", "forwardAuth", "address")
		if ok && strings.Contains(addr, ",") {
			t.Errorf("%s = %q", mw.GetName(), addr)
		}
	}
}

func TestSSOValuesTrustZitadelThroughTraefikAndTheSharedCA(t *testing.T) {
	req := ssoRequest(t)
	v := ssoValuesWith(req, ssoSetup{ProjectID: "p1", TraefikIP: "10.96.0.50"})
	args := v["extraArgs"].(map[string]any)
	for key, want := range map[string]string{
		"oidc-issuer-url": "https://zitadel.example.org",
		"redirect-url":    "https://auth.example.org/oauth2/callback",
		"cookie-domain":   ".example.org",
		"scope":           "openid profile email urn:zitadel:iam:org:project:id:p1:aud",
	} {
		if args[key] != want {
			t.Errorf("%s = %v, want %s", key, args[key], want)
		}
	}
	if v["config"].(map[string]any)["existingSecret"] != "oauth2-proxy" {
		t.Error("credentials must come from the Secret, never from the Application values")
	}
	aliases := v["hostAliases"].([]any)
	if len(aliases) != 1 || aliases[0].(map[string]any)["ip"] != "10.96.0.50" {
		t.Errorf("hostAliases = %v", aliases)
	}
	tls, _, _ := unstructured.NestedSlice(v, "ingress", "tls")
	if len(tls) != 1 || tls[0].(map[string]any)["secretName"] != ssoTLSSecret {
		t.Errorf("ingress tls = %v: the mounted CA comes from this certificate", tls)
	}
}

func TestSSOPrepareLeavesAnAdoptedZitadelAdminAlone(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	z := &noAdminZitadel{ssoZitadel: ssoZitadel{project: true}}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, c := range z.called("POST /management/v1/users/grants/_search") {
		if strings.Contains(c, "userIdQuery") {
			t.Errorf("grants read for a missing admin: %v", c)
		}
	}
	if in.Warnings()["sso"] == "" {
		t.Error("missing administrator not reported")
	}
}

// Pourquoi : Zitadel range le premier compte sous son identifiant complet ; cherché sous « admin », il restait sans
// aucun droit sur une plateforme neuve. Un compte admin@ailleurs ne doit pas être pris pour lui.
func TestTheFirstAdministratorIsFoundByItsFullLoginName(t *testing.T) {
	in := NewInstaller(ssoRecorder())
	simulateClock(in)
	z := &fullNameZitadel{ssoZitadel: ssoZitadel{project: true}}
	in.zitadel = z.api
	if err := in.Run(context.Background(), ssoRequest(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(z.called("POST /management/v1/users/u1/grants")) != 1 || in.Warnings()["sso"] != "" {
		t.Errorf("administrator without access: calls = %v, warnings = %v", z.calls, in.Warnings())
	}
	for _, c := range z.called("POST /management/v1/users/_search") {
		if strings.Contains(c, "STARTS_WITH") || strings.Contains(c, "CONTAINS") {
			t.Errorf("administrator searched loosely: %s", c)
		}
	}
}

// fullNameZitadel : ne connaît le compte que par son identifiant complet.
type fullNameZitadel struct{ ssoZitadel }

func (z *fullNameZitadel) api(ctx context.Context, host, token, method, path string, in, out any) (int, error) {
	if body, _ := json.Marshal(in); path == "/management/v1/users/_search" && !strings.Contains(string(body), `"admin@devzone.`+host+`"`) {
		z.calls = append(z.calls, method+" "+path+" "+string(body))
		return 200, nil
	}
	return z.ssoZitadel.api(ctx, host, token, method, path, in, out)
}

// noAdminZitadel : Zitadel installed outside devzone, without an account named admin.
type noAdminZitadel struct{ ssoZitadel }

func (z *noAdminZitadel) api(ctx context.Context, host, token, method, path string, in, out any) (int, error) {
	if path == "/management/v1/users/_search" {
		z.calls = append(z.calls, method+" "+path)
		return 200, nil
	}
	return z.ssoZitadel.api(ctx, host, token, method, path, in, out)
}

func TestIngressTLSPrefersTheAdoptedClusterIssuer(t *testing.T) {
	ann, tls := ingressTLS(Request{Domain: "example.org", ClusterIssuer: "devzone-local-ca"}, "nexus.example.org", "nexus-tls")
	if ann["cert-manager.io/cluster-issuer"] != "devzone-local-ca" || len(tls) != 1 {
		t.Errorf("annotations %v tls %v", ann, tls)
	}
	if ann, tls := ingressTLS(Request{Domain: "example.org"}, "nexus.example.org", "nexus-tls"); len(ann) != 0 || len(tls) != 0 {
		t.Errorf("no issuer: annotations %v tls %v", ann, tls)
	}
}
