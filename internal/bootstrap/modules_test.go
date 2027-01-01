package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestParseRequestDomainIssuerAndDependencies(t *testing.T) {
	req, err := ParseRequest("modules=zitadel,cloudnative-pg,traefik,cert-manager;domain=devzone.example.org;issuer=selfsigned")
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	got := names(req.Modules)
	if strings.Join(got, ",") != "traefik,cert-manager,cloudnative-pg,zitadel" {
		t.Errorf("modules not in catalog order: %v", got)
	}
	if req.Domain != "devzone.example.org" || req.Issuer != IssuerSelfSigned || req.Host("zitadel") != "zitadel.devzone.example.org" {
		t.Errorf("request = %+v", req)
	}
	if _, err := ParseRequest("modules=traefik,harbor"); err != nil {
		t.Errorf("legacy params refused: %v", err)
	}

	for _, params := range []string{
		"modules=zitadel,traefik;domain=example.org",                  // cloudnative-pg missing
		"modules=nexus,traefik",                                       // domain missing
		"modules=traefik;domain=localhost",                            // single label
		"modules=traefik;domain=Example.org",                          // uppercase
		"modules=traefik;domain=exa_mple.org",                         // invalid character
		"modules=traefik;domain=" + strings.Repeat("a", 250) + ".org", // too long
		"modules=traefik;issuer=selfsigned",                           // cert-manager missing
		"modules=traefik,cert-manager;issuer=letsencrypt",             // issuer outside the list
		"modules=traefik;repo=https://evil",                           // unknown key
		"modules=traefik;domain=example.org;domain=evil.org",          // repeated key
	} {
		if _, err := ParseRequest(params); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("ParseRequest(%q): err = %v, want ErrInvalidRequest", params, err)
		}
	}
}

func TestEnsureSecretNeverOverwrites(t *testing.T) {
	rec := &recorder{secrets: map[string]map[string]string{"nexus/nexus-root": {"password": "kept"}}}
	in := NewInstaller(rec)
	calls := 0
	data, err := in.ensureSecret(context.Background(), secretSpec{"nexus", "nexus-root", "Opaque", func() (map[string]string, error) {
		calls++
		return map[string]string{"password": "new"}, nil
	}})
	if err != nil || data["password"] != "kept" || calls != 0 || len(rec.created) != 0 {
		t.Errorf("existing secret: data=%v err=%v calls=%d created=%v", data, err, calls, rec.created)
	}
}

func TestRandomSecretsAreLongAndDistinct(t *testing.T) {
	a, _ := randomString(32)
	b, _ := randomString(32)
	if len(a) != 32 || a == b {
		t.Errorf("randomString: %q %q", a, b)
	}
	p, _ := strongPassword()
	if len(p) < 24 || !strings.ContainsAny(p, "-") {
		t.Errorf("strongPassword = %q", p)
	}
}

func TestRunPreparesZitadelWithGeneratedSecrets(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	req, err := ParseRequest("modules=traefik,cloudnative-pg,zitadel;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, key := range []string{"zitadel/zitadel-db-app", "zitadel/zitadel-db-superuser", "zitadel/zitadel-masterkey", "zitadel/zitadel-admin", "zitadel/zitadel-config"} {
		if rec.secrets[key] == nil {
			t.Errorf("secret %s not generated", key)
		}
	}
	if k := rec.secrets["zitadel/zitadel-masterkey"]["masterkey"]; len(k) != 32 {
		t.Errorf("masterkey length = %d", len(k))
	}
	var cfg struct {
		Database struct {
			Postgres struct {
				User struct{ Password string }
			}
		}
		DefaultInstance struct {
			LoginPolicy struct {
				AllowRegister *bool `json:"AllowRegister" yaml:"AllowRegister"`
			}
		}
		FirstInstance struct {
			Org struct {
				Human struct {
					Password string
					Email    struct{ Address string }
				}
			}
		}
	}
	if err := yaml.Unmarshal([]byte(rec.secrets["zitadel/zitadel-config"]["config.yaml"]), &cfg); err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	if cfg.Database.Postgres.User.Password != rec.secrets["zitadel/zitadel-db-app"]["password"] ||
		cfg.FirstInstance.Org.Human.Password != rec.secrets["zitadel/zitadel-admin"]["password"] ||
		cfg.FirstInstance.Org.Human.Email.Address != "admin@example.org" {
		t.Errorf("config.yaml not consistent with the generated secrets: %+v", cfg)
	}
	if open := cfg.DefaultInstance.LoginPolicy.AllowRegister; open == nil || *open {
		t.Error("sign-up left open on a new platform")
	}
	db, app := -1, -1
	for i, a := range rec.applied {
		switch a {
		case "Cluster/zitadel-db":
			db = i
		case "Application/devzone-zitadel":
			app = i
		}
	}
	if db == -1 || app == -1 || db > app {
		t.Errorf("database not applied before the Application: %v", rec.applied)
	}

	// A second run keeps every secret.
	before := rec.secrets["zitadel/zitadel-admin"]["password"]
	created := len(rec.created)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if rec.secrets["zitadel/zitadel-admin"]["password"] != before || len(rec.created) != created {
		t.Error("a second run regenerated secrets")
	}
}

func TestApplicationValuesFollowTheRequest(t *testing.T) {
	m, _ := lookup("nexus")
	req := Request{Domain: "example.org", Issuer: IssuerSelfSigned}
	app := Application(m, req)
	hosts, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "source", "helm", "valuesObject", "ingress", "hosts")
	if len(hosts) != 1 || hosts[0] != "nexus.example.org" {
		t.Errorf("hosts = %v", hosts)
	}
	issuer, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "valuesObject", "ingress", "annotations", "cert-manager.io/cluster-issuer")
	if issuer != SelfSignedIssuer {
		t.Errorf("issuer annotation = %q", issuer)
	}
	secret, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "valuesObject", "rootPassword", "secret")
	if secret != "nexus-root" {
		t.Errorf("root password secret = %q", secret)
	}
	limit, _, _ := unstructured.NestedInt64(app.Object, "spec", "syncPolicy", "retry", "limit")
	if limit != 10 {
		t.Errorf("retry limit = %d", limit)
	}
	plain := Application(m, Request{Domain: "example.org"})
	tls, _, _ := unstructured.NestedSlice(plain.Object, "spec", "source", "helm", "valuesObject", "ingress", "tls")
	if len(tls) != 0 {
		t.Errorf("tls without issuer = %v", tls)
	}
}

func TestRunAppliesTheSelfSignedIssuerAfterCertManager(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	req, _ := ParseRequest("modules=cert-manager;issuer=selfsigned")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Racine autosignée, CA devzone-ca puis émetteur des modules, signé par cette CA.
	got := strings.Join(rec.applied[len(rec.applied)-3:], ",")
	want := "ClusterIssuer/devzone-selfsigned-root,Certificate/devzone-ca,ClusterIssuer/" + SelfSignedIssuer
	if got != want {
		t.Errorf("last applied = %s", got)
	}
}

func TestRunPreparesMonitoringWithAGeneratedGrafanaAdmin(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	req, err := ParseRequest("modules=traefik,monitoring;domain=example.org")
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	admin := rec.secrets["monitoring/grafana-admin"]
	if admin["admin-user"] != grafanaAdminUser || len(admin["admin-password"]) < 24 {
		t.Errorf("grafana admin = %v", admin)
	}
	if last := rec.applied[len(rec.applied)-1]; last != "Application/devzone-monitoring" {
		t.Errorf("last applied = %q", last)
	}
	if _, err := ParseRequest("modules=monitoring;domain=example.org"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("monitoring without traefik: err = %v", err)
	}
}

func TestMonitoringValuesPublishGrafanaWithTheGeneratedAdmin(t *testing.T) {
	m, _ := lookup("monitoring")
	app := Application(m, Request{Domain: "example.org", Issuer: IssuerSelfSigned})
	values := func(path ...string) []string {
		return append([]string{"spec", "source", "helm", "valuesObject"}, path...)
	}
	hosts, _, _ := unstructured.NestedStringSlice(app.Object, values("grafana", "ingress", "hosts")...)
	if len(hosts) != 1 || hosts[0] != "grafana.example.org" {
		t.Errorf("grafana hosts = %v", hosts)
	}
	secret, _, _ := unstructured.NestedString(app.Object, values("grafana", "admin", "existingSecret")...)
	if secret != "grafana-admin" {
		t.Errorf("grafana admin secret = %q", secret)
	}
	for _, component := range []string{"kubeEtcd", "kubeScheduler", "kubeControllerManager", "kubeProxy"} {
		if on, _, _ := unstructured.NestedBool(app.Object, values(component, "enabled")...); on {
			t.Errorf("%s enabled", component)
		}
	}
	if tls, _, _ := unstructured.NestedSlice(app.Object, values("grafana", "ingress", "tls")...); len(tls) != 1 {
		t.Errorf("grafana tls with the self-signed issuer = %v", tls)
	}
}

// fakeZitadel : API Zitadel simulée qui retient les chemins appelés.
type fakeZitadel struct {
	calls    []string
	notReady int
	existing bool
}

func (f *fakeZitadel) api(_ context.Context, host, token, method, path string, _, out any) (int, error) {
	f.calls = append(f.calls, method+" "+path+" "+host+" "+token)
	if f.notReady > 0 {
		f.notReady--
		return 0, errors.New("connection refused")
	}
	set := func(v string) {
		_ = json.Unmarshal([]byte(v), out)
	}
	switch path {
	case "/management/v1/users/_search":
		if f.existing {
			set(`{"result":[{"id":"u7"}]}`)
		} else {
			set(`{}`)
		}
	case "/management/v1/users/machine":
		set(`{"userId":"u9"}`)
	case "/admin/v1/members":
		if f.existing {
			return 409, nil
		}
	case "/management/v1/users/u9/pats", "/management/v1/users/u7/pats":
		set(`{"token":"operator-pat"}`)
	case "/management/v1/projects/_search":
		if f.existing {
			set(`{"result":[{"id":"p1"}]}`)
		} else {
			set(`{}`)
		}
	case "/management/v1/projects":
		set(`{"id":"p1"}`)
	case "/management/v1/projects/p1/apps/_search":
		if f.existing {
			set(`{"result":[{"id":"a1","oidcConfig":{"clientId":"cid"}}]}`)
		} else {
			set(`{}`)
		}
	case "/management/v1/projects/p1/apps/oidc":
		set(`{"clientId":"cid","clientSecret":"csec"}`)
	case "/management/v1/projects/p1/apps/a1/oidc_config/_generate_client_secret":
		set(`{"clientSecret":"csec2"}`)
	}
	return 200, nil
}

func TestOperatorPrepareCreatesTheReadOnlyAccountOnce(t *testing.T) {
	rec := &recorder{secrets: map[string]map[string]string{"zitadel/iam-admin-pat": {"pat": "admin-pat"}}}
	in := NewInstaller(rec)
	simulateClock(in)
	fake := &fakeZitadel{notReady: 2}
	in.zitadel = fake.api
	req, err := ParseRequest("modules=traefik,cloudnative-pg,zitadel,devzone-org-operator;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := operatorPrepare(context.Background(), in, req); err != nil {
		t.Fatal(err)
	}
	if got := rec.secrets["devzone-system/devzone-org-operator-zitadel"]["pat"]; got != "operator-pat" {
		t.Errorf("operator secret = %q", got)
	}
	want := []string{
		"POST /management/v1/users/_search zitadel.example.org admin-pat",
		"POST /management/v1/users/machine zitadel.example.org admin-pat",
		"POST /admin/v1/members zitadel.example.org admin-pat",
		"POST /management/v1/users/u9/pats zitadel.example.org admin-pat",
	}
	if got := fake.calls[2:]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls = %v", got)
	}

	// Second passage : le Secret existe, aucun nouvel appel ni nouveau jeton.
	before := len(fake.calls)
	if err := operatorPrepare(context.Background(), in, req); err != nil || len(fake.calls) != before {
		t.Errorf("second run: err=%v calls=%v", err, fake.calls[before:])
	}
	if _, err := ParseRequest("modules=traefik,devzone-org-operator;domain=example.org"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("operator without zitadel: %v", err)
	}
}

func TestOperatorPrepareReusesAnExistingAccount(t *testing.T) {
	rec := &recorder{secrets: map[string]map[string]string{"zitadel/iam-admin-pat": {"pat": "admin-pat"}}}
	in := NewInstaller(rec)
	fake := &fakeZitadel{existing: true}
	in.zitadel = fake.api
	if err := operatorPrepare(context.Background(), in, Request{Domain: "example.org"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range fake.calls {
		if strings.Contains(c, "/users/machine") {
			t.Errorf("account created again: %v", fake.calls)
		}
	}
}

func TestOperatorApplicationUsesTheGitKustomizeSource(t *testing.T) {
	m, _ := lookup("devzone-org-operator")
	app := Application(m, Request{Domain: "example.org"})
	source, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	if source["path"] != "config/default" || source["targetRevision"] != pinned("devzone-org-operator") || source["chart"] != nil {
		t.Errorf("source = %v", source)
	}
	images, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "source", "kustomize", "images")
	if len(images) != 1 || images[0] != "devzone-org-operator="+operatorImage+":"+pinned("devzone-org-operator") {
		t.Errorf("images = %v", images)
	}
	patches, _, _ := unstructured.NestedSlice(app.Object, "spec", "source", "kustomize", "patches")
	patch := patches[0].(map[string]any)["patch"].(string)
	if !strings.Contains(patch, "--zitadel-host=zitadel.example.org") || !strings.Contains(patch, Request{}.zitadelURL()) {
		t.Errorf("patch = %s", patch)
	}
}

func TestRunPreparesGitlabWithItsDatabaseAndRootAccount(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	req, err := ParseRequest("modules=traefik,cloudnative-pg,gitlab;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	root := rec.secrets["gitlab/gitlab-root"]
	if root["username"] != "root" || len(root["password"]) < 24 {
		t.Errorf("root account = %v", root)
	}
	config := rec.secrets["gitlab/gitlab-omnibus"]["config"]
	for _, want := range []string{
		"external_url 'https://gitlab.example.org'",
		"gitlab_rails['db_host'] = 'gitlab-db-rw.gitlab.svc.cluster.local'",
		"gitlab_rails['db_password'] = '" + rec.secrets["gitlab/gitlab-db-app"]["password"] + "'",
		"postgresql['enable'] = false",
		"registry['enable'] = false",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("gitlab.rb lacks %q:\n%s", want, config)
		}
	}
	db, app := -1, -1
	for i, a := range rec.applied {
		switch a {
		case "Cluster/gitlab-db":
			db = i
		case "Application/devzone-gitlab":
			app = i
		}
	}
	if db == -1 || app == -1 || db > app {
		t.Errorf("database not applied before the Application: %v", rec.applied)
	}
	if _, err := ParseRequest("modules=traefik,gitlab;domain=example.org"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("gitlab without cloudnative-pg: %v", err)
	}
	if _, err := ParseRequest("modules=traefik,cloudnative-pg,gitlab"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("gitlab without a domain: %v", err)
	}
}

func TestGitlabValuesServeOmnibusUnderItsHost(t *testing.T) {
	m, _ := lookup("gitlab")
	app := Application(m, Request{Domain: "example.org", Issuer: IssuerSelfSigned})
	source, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	if source["chart"] != "app-template" || source["repoURL"] != "https://bjw-s-labs.github.io/helm-charts" {
		t.Errorf("source = %v", source)
	}
	values, _, _ := unstructured.NestedMap(app.Object, "spec", "source", "helm", "valuesObject")
	image, _, _ := unstructured.NestedMap(values, "controllers", "gitlab", "containers", "gitlab", "image")
	if image["repository"] != appImage("gitlab") || image["tag"] != appVersion("gitlab") {
		t.Errorf("image = %v", image)
	}
	hosts, _, _ := unstructured.NestedSlice(values, "ingress", "gitlab", "hosts")
	tls, _, _ := unstructured.NestedSlice(values, "ingress", "gitlab", "tls")
	if len(hosts) != 1 || hosts[0].(map[string]any)["host"] != "gitlab.example.org" || len(tls) != 1 {
		t.Errorf("ingress hosts=%v tls=%v", hosts, tls)
	}
	env, _, _ := unstructured.NestedMap(values, "controllers", "gitlab", "containers", "gitlab", "env")
	if _, ok := env["GITLAB_ROOT_PASSWORD"]; !ok {
		t.Errorf("env = %v", env)
	}
}

func gitlabOIDCRecorder() *recorder {
	return &recorder{
		secrets:    map[string]map[string]string{"zitadel/iam-admin-pat": {"pat": "admin-pat"}},
		serviceIPs: map[string]string{"traefik/devzone-traefik": "10.96.0.50"},
	}
}

func TestGitlabSignsInWithZitadelBehindTheSelfSignedCA(t *testing.T) {
	rec := gitlabOIDCRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	fake := &fakeZitadel{}
	in.zitadel = fake.api
	req, err := ParseRequest("modules=traefik,cert-manager,cloudnative-pg,zitadel,gitlab;domain=example.org;issuer=selfsigned")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := rec.secrets["gitlab/gitlab-oidc"]; got["clientId"] != "cid" || got["clientSecret"] != "csec" {
		t.Errorf("oidc secret = %v", got)
	}
	config := rec.secrets["gitlab/gitlab-omnibus"]["config"]
	for _, want := range []string{
		"issuer: 'https://zitadel.example.org'",
		"identifier: 'cid', secret: 'csec',",
		"redirect_uri: 'https://gitlab.example.org/users/auth/openid_connect/callback'",
		"gitlab_rails['omniauth_block_auto_created_users'] = true",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("gitlab.rb lacks %q", want)
		}
	}
	var created bool
	for _, c := range fake.calls {
		created = created || strings.HasPrefix(c, "POST /management/v1/projects/p1/apps/oidc zitadel.example.org admin-pat")
	}
	if !created {
		t.Errorf("oidc app not created: %v", fake.calls)
	}
	app := in.gitlabApplicationForTest(t, req)
	aliases, _, _ := unstructured.NestedSlice(app, "controllers", "gitlab", "pod", "hostAliases")
	if len(aliases) != 1 || aliases[0].(map[string]any)["ip"] != "10.96.0.50" {
		t.Errorf("hostAliases = %v", aliases)
	}
	if _, ok, _ := unstructured.NestedMap(app, "persistence", "devzone-ca"); !ok {
		t.Error("devzone-ca not mounted")
	}
}

func TestGitlabRegeneratesTheClientSecretOfAnExistingApp(t *testing.T) {
	rec := gitlabOIDCRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	in.zitadel = (&fakeZitadel{existing: true}).api
	req, _ := ParseRequest("modules=traefik,cert-manager,cloudnative-pg,zitadel,gitlab;domain=example.org;issuer=selfsigned")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := rec.secrets["gitlab/gitlab-oidc"]; got["clientId"] != "cid" || got["clientSecret"] != "csec2" {
		t.Errorf("oidc secret = %v", got)
	}
}

func TestGitlabWithoutIssuerKeepsTheLocalSignIn(t *testing.T) {
	rec := gitlabOIDCRecorder()
	in := NewInstaller(rec)
	simulateClock(in)
	fake := &fakeZitadel{}
	in.zitadel = fake.api
	req, _ := ParseRequest("modules=traefik,cloudnative-pg,zitadel,gitlab;domain=example.org")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rec.secrets["gitlab/gitlab-oidc"] != nil || strings.Contains(rec.secrets["gitlab/gitlab-omnibus"]["config"], "omniauth") {
		t.Error("oidc configured without the self-signed CA")
	}
	if len(fake.calls) != 0 {
		t.Errorf("zitadel called: %v", fake.calls)
	}
}

// gitlabApplicationForTest : valeurs de l'Application gitlab telles que Run les applique (préparation comprise).
func (in *Installer) gitlabApplicationForTest(t *testing.T, req Request) map[string]any {
	t.Helper()
	m, _ := lookup("gitlab")
	if f, ok := in.overrides["gitlab"]; ok {
		m.values = f
	}
	values, _, _ := unstructured.NestedMap(Application(m, req).Object, "spec", "source", "helm", "valuesObject")
	return values
}

// Pourquoi : sur le cluster de l'utilisateur, les classes de priorité existent, chaque namespace de module a ses
// valeurs par défaut avant son Application, et Kyverno reçoit les politiques de priorité en dernier.
func TestRunAppliesPrioritiesAndDefaultsOnTheUserCluster(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	req, _ := ParseRequest("modules=kyverno,harbor")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	applied := strings.Join(rec.applied, ",")
	for _, want := range []string{"PriorityClass/" + PriorityPlatform, "PriorityClass/" + PriorityServices} {
		if !strings.Contains(applied, want) {
			t.Errorf("%s not applied: %s", want, applied)
		}
	}
	if !strings.Contains(applied, "LimitRange/"+DefaultsLimitRange+",Application/devzone-kyverno") {
		t.Errorf("defaults not applied right before the module: %s", applied)
	}
	got := strings.Join(rec.applied[len(rec.applied)-2:], ",")
	if got != "MutatingPolicy/priority-"+PriorityPlatform+",MutatingPolicy/priority-"+PriorityServices {
		t.Errorf("last applied = %s", got)
	}
}

// Pourquoi : la classe donnée par Kyverno suit le rôle du module (socle ou service).
func TestPriorityPolicySplitsPlatformAndServices(t *testing.T) {
	p := priorityPolicy(PriorityServices, 10000, []string{"harbor"})
	values, _, _ := unstructured.NestedSlice(p.Object, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")
	expr := values[0].(map[string]any)["values"].([]any)
	if len(expr) != 1 || expr[0] != "harbor" {
		t.Errorf("namespaces = %v", expr)
	}
	m, _ := lookup("kyverno")
	h, _ := lookup("harbor")
	if !m.Platform || h.Platform {
		t.Errorf("kyverno platform = %v, harbor platform = %v", m.Platform, h.Platform)
	}
}

func TestTraefikCreatesTheIngressClassOfTheModules(t *testing.T) {
	m, ok := lookup("traefik")
	if !ok {
		t.Fatal("no traefik module")
	}
	name, _, _ := unstructured.NestedString(m.Values, "ingressClass", "name")
	if name != IngressClass || IngressClass != "traefik" {
		t.Errorf("IngressClass created by traefik = %q, modules use %q", name, "traefik")
	}
}

func TestDatabaseModulesDeclareThePinnedPostgreSQLImage(t *testing.T) {
	for _, name := range []string{"zitadel", "gitlab"} {
		m, ok := lookup(name)
		if !ok || !slices.Contains(m.Operands(), PinnedImage("postgresql")) {
			t.Errorf("%s operands = %v", name, m.Operands())
		}
	}
	if !strings.HasPrefix(PinnedImage("postgresql"), "ghcr.io/cloudnative-pg/postgresql:") {
		t.Errorf("postgresql = %q", PinnedImage("postgresql"))
	}
}

func TestTheSignInReservesItsMemory(t *testing.T) {
	values := zitadelValues(Request{Domain: "example.org"})
	for name, holder := range map[string]map[string]any{"zitadel": values, "login": values["login"].(map[string]any)} {
		if got, _, _ := unstructured.NestedString(holder, "resources", "requests", "memory"); got == "" {
			t.Errorf("%s reserves no memory", name)
		}
	}
}
