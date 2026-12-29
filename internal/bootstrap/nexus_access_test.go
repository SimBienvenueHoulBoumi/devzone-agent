package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeNexus : API de Nexus simulée, avec ses comptes et ses realms.
type fakeNexus struct {
	version    string
	users      []nexusUser
	realms     []string
	capability bool
	down       bool
	writes     []string
	anonymous  bool
	defaultKey bool
	encrypted  int
}

func (n *fakeNexus) api(_ context.Context, password, method, path string, in, out any) (string, error) {
	if n.down {
		return "", errors.New("connection refused")
	}
	if password != "root-pw" {
		return "", errors.New("status 401")
	}
	if method != http.MethodGet {
		n.writes = append(n.writes, method+" "+path)
	}
	raw, _ := json.Marshal(in)
	switch {
	case method == http.MethodGet && strings.HasPrefix(path, "/security/users"):
		b, _ := json.Marshal(n.users)
		_ = json.Unmarshal(b, out)
	case strings.HasPrefix(path, "/security/users"):
		var u nexusUser
		_ = json.Unmarshal(raw, &u)
		for i := range n.users {
			if n.users[i].UserID == u.UserID {
				n.users[i] = u
				return n.version, nil
			}
		}
		n.users = append(n.users, u)
	case path == "/security/realms/active" && method == http.MethodGet:
		b, _ := json.Marshal(n.realms)
		_ = json.Unmarshal(b, out)
	case path == "/security/realms/active":
		_ = json.Unmarshal(raw, &n.realms)
	case path == "/capabilities" && method == http.MethodGet && n.capability:
		_ = json.Unmarshal([]byte(`[{"type":"rutauth"}]`), out)
	case path == "/capabilities" && method == http.MethodPost:
		n.capability = true
	case path == "/security/anonymous" && method == http.MethodGet:
		b, _ := json.Marshal(map[string]any{"enabled": n.anonymous, "userId": "anonymous", "realmName": "NexusAuthorizingRealm"})
		_ = json.Unmarshal(b, out)
	case path == "/security/anonymous":
		var a struct {
			Enabled bool   `json:"enabled"`
			UserID  string `json:"userId"`
		}
		_ = json.Unmarshal(raw, &a)
		n.anonymous = a.Enabled || a.UserID != "anonymous"
	case path == "/status/check":
		b, _ := json.Marshal(map[string]any{nexusDefaultKeyCheck: map[string]any{"healthy": !n.defaultKey}, "Scripting": map[string]any{"healthy": true}})
		_ = json.Unmarshal(b, out)
	case path == "/secrets/encryption/re-encrypt":
		var a map[string]string
		_ = json.Unmarshal(raw, &a)
		if a["secretKeyId"] == nexusKeyID {
			n.encrypted++
		}
	}
	return n.version, nil
}

func (n *fakeNexus) user(id string) nexusUser {
	for _, u := range n.users {
		if u.UserID == id {
			return u
		}
	}
	return nexusUser{}
}

const adminID, readerID = "405900000000000001", "405900000000000002"

func adoptedNexus(t *testing.T) (*recorder, *roleZitadel, *fakeNexus, *Installer, Request) {
	t.Helper()
	rec, z, in, _ := adoptedGitlab(t)
	rec.secrets["nexus/nexus-root"] = map[string]string{"password": "root-pw"}
	z.roles = append(z.roles, "nexus")
	z.grants = []projectGrant{
		{ID: "g1", UserID: adminID, RoleKeys: []string{superadminRole, "nexus"}, FirstName: "Ada", LastName: "L", Email: "ada@example.org"},
		{ID: "g2", UserID: readerID, RoleKeys: []string{"nexus-read"}, UserName: "bob"},
	}
	n := &fakeNexus{version: "3.98.3-01 (COMMUNITY)", realms: []string{"NexusAuthenticatingRealm"},
		users: []nexusUser{{UserID: "admin", Status: "active", Roles: []string{"nx-admin"}}, {UserID: "gitlab-ci", Status: "active", Roles: []string{"ci"}}}}
	in.nexus = n.api
	req, err := ParseRequest("modules=traefik,nexus;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rec, z, n, in, req
}

const behindSSO = "nexus-strip-identity@kubernetescrd,traefik-sso-nexus-access@kubernetescrd"

func (in *Installer) nexusAnnotations(t *testing.T, req Request) map[string]any {
	t.Helper()
	resolved, err := in.resolveAdoption(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := lookup("nexus")
	if f, ok := in.overrides["nexus"]; ok {
		m.values = f
	}
	a, _, _ := unstructured.NestedMap(Application(m, resolved).Object, "spec", "source", "helm", "valuesObject", "ingress", "annotations")
	return a
}

func TestNexusTrustsTheHeaderOnlyOnceItsRoutesRemoveIt(t *testing.T) {
	rec, _, n, in, req := adoptedNexus(t)
	if got := in.nexusAnnotations(t, req)["traefik.ingress.kubernetes.io/router.middlewares"]; got != behindSSO {
		t.Fatalf("middlewares = %v", got)
	}
	applied := strings.Join(rec.applied, ",")
	strip, api := strings.Index(applied, "Middleware/strip-identity"), strings.Index(applied, "Ingress/nexus-api")
	if strip < 0 || api < strip || strings.Index(applied, "Application/devzone-nexus") < api || strings.Contains(applied, "Middleware/sso-nexus,") {
		t.Errorf("applied = %s", applied)
	}
	// Argo CD n'a pas encore posé la nouvelle route : l'en-tête n'est pas cru.
	if err := in.SyncAccess(context.Background()); err == nil || n.capability || contains(n.realms, rutRealm) {
		t.Fatalf("header trusted before its routes: %v %v", n.realms, err)
	}
	rec.ingress = map[string]string{"nexus/devzone-nexus-nexus3": behindSSO}
	if err := in.SyncAccess(context.Background()); err != nil || !n.capability || !contains(n.realms, rutRealm) || n.realms[0] != "NexusAuthenticatingRealm" {
		t.Fatalf("realms = %v, err = %v", n.realms, err)
	}
	n.writes = nil
	if err := in.SyncAccess(context.Background()); err != nil || len(n.writes) != 0 {
		t.Errorf("second pass wrote %v, %v", n.writes, err)
	}
}

func TestNexusRefusesAVulnerableVersion(t *testing.T) {
	rec, _, n, in, _ := adoptedNexus(t)
	rec.ingress = map[string]string{"nexus/devzone-nexus-nexus3": behindSSO}
	n.version = "3.97.1-01 (COMMUNITY)"
	if err := in.SyncAccess(context.Background()); err == nil || n.capability {
		t.Errorf("err = %v, capability = %v", err, n.capability)
	}
	for v, want := range map[string]bool{"3.98.0-01": true, "3.100.0-01 (PRO)": true, "4.0.0": true, "3.77.2-02": false, "": false, "x.y.z": false} {
		if nexusVersionSafe(v) != want {
			t.Errorf("%q safe = %v", v, !want)
		}
	}
}

func TestNexusAccountsFollowTheConsole(t *testing.T) {
	rec, z, n, in, _ := adoptedNexus(t)
	rec.ingress = map[string]string{"nexus/devzone-nexus-nexus3": behindSSO}
	sync := func() {
		t.Helper()
		if err := in.SyncAccess(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	if a, r := n.user(adminID), n.user(readerID); a.Roles[0] != "nx-admin" || a.FirstName != "Ada" || r.Roles[0] != "nx-anonymous" || r.FirstName != "bob" || a.Password == "" {
		t.Fatalf("users = %+v", n.users)
	}
	z.grants[0].RoleKeys, z.grants[1].RoleKeys = []string{superadminRole}, []string{"nexus"}
	sync()
	if n.user(adminID).Status != "disabled" || n.user(readerID).Roles[0] != "nx-admin" {
		t.Errorf("users = %+v", n.users)
	}
	if n.user("admin").Status != "active" || n.user("gitlab-ci").Status != "active" {
		t.Error("local accounts changed")
	}
	z.grants[0].RoleKeys = []string{"nexus-read"}
	sync()
	if u := n.user(adminID); u.Status != "active" || u.Roles[0] != "nx-anonymous" {
		t.Errorf("access given back: %+v", u)
	}
	z.grants, z.total, n.writes = nil, "2", nil
	if err := in.SyncAccess(context.Background()); err == nil || len(n.writes) != 0 {
		t.Errorf("incomplete list: err = %v, writes = %v", err, n.writes)
	}
	z.total, n.down = "", true
	if err := in.SyncAccess(context.Background()); err == nil || !strings.Contains(err.Error(), "nexus") {
		t.Errorf("nexus down: %v", err)
	}
}

func TestNexusInstallsWithoutSSOWhenZitadelIsDown(t *testing.T) {
	rec, z, in, _ := adoptedGitlab(t)
	z.down = true
	req, _ := ParseRequest("modules=traefik,nexus;domain=example.org")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := in.nexusAnnotations(t, req)["traefik.ingress.kubernetes.io/router.middlewares"]; ok || in.Warnings()["nexus"] == "" {
		t.Errorf("warnings = %v", in.Warnings())
	}
	if !strings.Contains(strings.Join(rec.applied, ","), "Application/devzone-nexus") {
		t.Error("nexus not installed")
	}
}

// Pourquoi : une erreur de l'API peut reprendre la demande, donc le mot de passe d'un compte.
func TestNexusErrorsNeverCarryTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("secret-pw refused"))
	}))
	defer srv.Close()
	call := newNexusHTTP(func(context.Context) (string, error) { return srv.URL, nil }, func() {})
	_, err := call(context.Background(), "x", http.MethodPost, "/security/users", nexusUser{Password: "secret-pw"}, nil)
	if err == nil || strings.Contains(err.Error(), "secret-pw") {
		t.Errorf("err = %v", err)
	}
}

// Vu sur la plateforme de référence : une limite de 1 Gio imposée par le namespace arrêtait Nexus.
func TestNexusHasItsOwnMemoryLimit(t *testing.T) {
	for _, sso := range []bool{false, true} {
		resources, _ := nexusValuesWith(Request{Domain: "devzone.internal"}, sso)["resources"].(map[string]any)
		limits, _ := resources["limits"].(map[string]any)
		if limits["memory"] != "3Gi" {
			t.Errorf("sso %v: resources = %v", sso, resources)
		}
	}
}

// Vu sur la plateforme de référence : les pages de Nexus appellent /service/rest/v1, où un administrateur était anonyme.
func TestTheNexusPagesKeepTheIdentityOnTheAPI(t *testing.T) {
	req := Request{Domain: "example.org", SSONamespace: "traefik"}
	objs := map[string]*unstructured.Unstructured{}
	for _, o := range nexusBrowserRoute(req, "nexus,nexus-read") {
		if o.GetNamespace() != nexusNamespace {
			t.Errorf("%s in %s: an IngressRoute only reaches its own namespace", o.GetName(), o.GetNamespace())
		}
		objs[o.GetKind()+"/"+o.GetName()] = o
	}
	for _, name := range []string{"sso-login", nexusAccess + "-role"} {
		address, _, _ := unstructured.NestedString(objs["Middleware/"+name].Object, "spec", "forwardAuth", "address")
		if !strings.HasPrefix(address, "http://oauth2-proxy.traefik.svc.cluster.local/") {
			t.Errorf("%s: address = %q", name, address)
		}
	}
	routes, _, _ := unstructured.NestedSlice(objs["IngressRoute/nexus-browser"].Object, "spec", "routes")
	route := routes[0].(map[string]any)
	first, _ := route["middlewares"].([]any)[0].(map[string]any)
	if first["name"] != nexusStrip {
		t.Errorf("the identity header of the client is not removed first: %v", route["middlewares"])
	}
	cookie := regexp.MustCompile(nexusSessionCookie)
	for value, want := range map[string]bool{
		"_oauth2_proxy=x": true, "a=b; _oauth2_proxy_0=x; _oauth2_proxy_1=y": true,
		"": false, "NXSESSIONID=x": false, "_oauth2_proxy_csrf=x": false, "x_oauth2_proxy=x": false,
	} {
		if cookie.MatchString(value) != want {
			t.Errorf("cookie %q: want %v", value, want)
		}
	}
}

func TestNexusIsHardenedWithAndWithoutSSO(t *testing.T) {
	rec, _, n, in, _ := adoptedNexus(t)
	delete(rec.configMaps, ArgoNamespace+"/"+accessConfigMap) // sans SSO, aucun rôle à appliquer
	n.anonymous, n.defaultKey = true, true
	// La tâche de Nexus peut être interrompue : elle est redemandée tant que la clé par défaut est signalée.
	for want := 1; want <= 2; want++ {
		if err := in.SyncAccess(context.Background()); err != nil || n.anonymous || n.encrypted != want {
			t.Fatalf("pass %d: err = %v, anonymous = %v, encrypted = %d", want, err, n.anonymous, n.encrypted)
		}
	}
	n.defaultKey, n.writes = false, nil
	if err := in.SyncAccess(context.Background()); err != nil || len(n.writes) != 0 {
		t.Errorf("nothing left to do, but wrote %v, %v", n.writes, err)
	}
	delete(rec.secrets, "nexus/"+nexusKeySecret)
	n.down = true
	if err := in.SyncAccess(context.Background()); err != nil {
		t.Errorf("nexus not installed: %v", err)
	}
}

// Une clé remplacée rendrait illisibles les mots de passe déjà chiffrés par Nexus.
func TestNexusKeepsItsEncryptionKey(t *testing.T) {
	rec, _, _, in, req := adoptedNexus(t)
	first := rec.secrets["nexus/"+nexusKeySecret][nexusKeyFile]
	var file struct {
		Active string
		Keys   []struct{ ID, Key string }
	}
	if err := json.Unmarshal([]byte(first), &file); err != nil || file.Active != nexusKeyID || len(file.Keys) != 1 || file.Keys[0].ID != nexusKeyID || len(file.Keys[0].Key) < 32 {
		t.Fatalf("invalid key file (%v)", err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if rec.secrets["nexus/"+nexusKeySecret][nexusKeyFile] != first {
		t.Error("the encryption key was replaced by a second installation")
	}
}

func TestNexusRefusesScripts(t *testing.T) {
	values := nexusValues(Request{Domain: "example.org"})
	properties, _ := json.Marshal(values["properties"])
	config, _ := values["config"].(map[string]any)
	if config["enabled"] != false || !strings.Contains(string(properties), "nexus.scripts.allowCreation=false") || !strings.Contains(string(properties), "nexus.scripts.allowExecution=false") {
		t.Errorf("config = %v, properties = %s", config, properties)
	}
}
