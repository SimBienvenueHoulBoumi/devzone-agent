package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

func init() { readyPoll = time.Millisecond }

func find(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	t.Fatalf("%s %s not rendered", kind, name)
	return nil
}

func container(t *testing.T, d *unstructured.Unstructured) map[string]any {
	t.Helper()
	cs, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	if len(cs) != 1 {
		t.Fatalf("%s: %d containers", d.GetName(), len(cs))
	}
	return cs[0].(map[string]any)
}

func env(c map[string]any, name string) string {
	for _, e := range c["env"].([]any) {
		m := e.(map[string]any)
		if m["name"] == name {
			v, _ := m["value"].(string)
			return v
		}
	}
	return ""
}

func TestObjectsRenderTheConsoleFromThePinnedImages(t *testing.T) {
	objs, err := Objects(Defaults("acme.example"))
	if err != nil {
		t.Fatal(err)
	}
	if objs[0].GetKind() != "Namespace" || objs[0].GetName() != Namespace {
		t.Fatalf("first object = %s %s, want the namespace", objs[0].GetKind(), objs[0].GetName())
	}
	if got := objs[0].GetLabels()["pod-security.kubernetes.io/enforce"]; got != "restricted" {
		t.Errorf("namespace pod security = %q", got)
	}
	s := container(t, find(t, objs, "Deployment", "sentinel"))
	if want := "ghcr.io/simbienvenuehoulboumi/devzone-sentinel:" + bootstrap.ConsoleVersion("sentinel"); s["image"] != want {
		t.Errorf("sentinel image = %v, want %s", s["image"], want)
	}
	if got := env(s, "PLATFORM_URL"); got != "https://acme.example" {
		t.Errorf("PLATFORM_URL = %q", got)
	}
	if got := env(s, "ZITADEL_HOST"); got != "zitadel.acme.example" {
		t.Errorf("ZITADEL_HOST = %q", got)
	}
	w := container(t, find(t, objs, "Deployment", "sentinel-web"))
	if want := "ghcr.io/simbienvenuehoulboumi/devzone-sentinel-web:" + bootstrap.ConsoleVersion("sentinel-web"); w["image"] != want {
		t.Errorf("web image = %v, want %s", w["image"], want)
	}
	if got := env(w, "SENTINEL_API_URL"); got != "http://sentinel.devzone-sentinel.svc.cluster.local:8080" {
		t.Errorf("SENTINEL_API_URL = %q", got)
	}
	for _, name := range []string{"sentinel-settings", "sentinel-clusters"} {
		if cm := find(t, objs, "ConfigMap", name); cm.Object["data"] != nil {
			t.Errorf("%s carries data: applying it would compete with the console", name)
		}
	}
	find(t, objs, "ClusterRole", "sentinel-lecture")
	role := find(t, objs, "Role", "sentinel-configuration")
	// Mise à jour à la demande : lecture des versions disponibles et de ses deux déploiements, rien d'autre.
	rules, _ := role.Object["rules"].([]any)
	var deployRules int
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		if fmt.Sprint(rule["resources"]) != "[deployments]" {
			continue
		}
		deployRules++
		if fmt.Sprint(rule["resourceNames"]) != "[sentinel sentinel-web]" || fmt.Sprint(rule["verbs"]) != "[get patch]" {
			t.Errorf("deployment rule too wide: %v", rule)
		}
	}
	if deployRules != 1 {
		t.Errorf("deployment rules = %d, want 1", deployRules)
	}
}

func TestValidateRefusesValuesThatWouldEscapeTheTemplate(t *testing.T) {
	for name, mutate := range map[string]func(*Options){
		"domain with a newline": func(o *Options) { o.Domain = "acme.example\n  evil: true" },
		"single-label domain":   func(o *Options) { o.Domain = "localhost" },
		"image with a space":    func(o *Options) { o.SentinelImage = "ghcr.io/x/y:v1 evil" },
		"image with a template": func(o *Options) { o.WebImage = "{{ .Domain }}" },
		"namespace with a dot":  func(o *Options) { o.Namespace = "a.b" },
		"issuer with a newline": func(o *Options) { o.Issuer = "x\n  evil: true" },
	} {
		t.Run(name, func(t *testing.T) {
			o := Defaults("acme.example")
			mutate(&o)
			if _, err := Objects(o); !errors.Is(err, ErrInvalidOptions) {
				t.Fatalf("err = %v, want ErrInvalidOptions", err)
			}
		})
	}
}

func TestRequestAsksForTheBaseModulesWithTheSelfSignedIssuer(t *testing.T) {
	req, err := Defaults("acme.example").Request()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range req.Modules {
		names = append(names, m.Name)
	}
	if strings.Join(names, ",") != "traefik,cert-manager,cloudnative-pg,zitadel,sso" {
		t.Errorf("modules = %v", names)
	}
	if req.Domain != "acme.example" || req.Issuer != bootstrap.IssuerSelfSigned {
		t.Errorf("domain %q issuer %q", req.Domain, req.Issuer)
	}
}

// fakeCluster enregistre les écritures ; existing : secrets déjà présents ; readyAfter : lectures avant prêt.
type fakeCluster struct {
	log      []string
	existing map[string]bool
	// secrets : données des secrets lus (autorité de cert-manager).
	secrets    map[string]map[string]string
	applied    map[string]*unstructured.Unstructured
	created    map[string]map[string]any
	readyAfter int
	reads      int
}

func (f *fakeCluster) Apply(_ context.Context, o *unstructured.Unstructured) error {
	f.log = append(f.log, "apply "+o.GetKind()+"/"+o.GetName())
	if f.applied == nil {
		f.applied = map[string]*unstructured.Unstructured{}
	}
	f.applied[o.GetKind()+"/"+o.GetName()] = o
	return nil
}

func (f *fakeCluster) GetSecret(_ context.Context, _, name string) (map[string]string, bool, error) {
	if d, ok := f.secrets[name]; ok {
		return d, true, nil
	}
	return nil, f.existing[name], nil
}

func (f *fakeCluster) CreateSecret(_ context.Context, o *unstructured.Unstructured) error {
	f.log = append(f.log, "create Secret/"+o.GetName())
	if f.created == nil {
		f.created = map[string]map[string]any{}
	}
	f.created[o.GetName()], _, _ = unstructured.NestedMap(o.Object, "stringData")
	return nil
}

func (f *fakeCluster) DeploymentReady(context.Context, string, string) (bool, error) {
	f.reads++
	return f.reads > f.readyAfter, nil
}

func index(log []string, entry string) int {
	for i, e := range log {
		if e == entry {
			return i
		}
	}
	return -1
}

func TestInstallCreatesTheGeneratedSecretsOnlyWhenAbsentAndBeforeTheDeployments(t *testing.T) {
	f := &fakeCluster{existing: map[string]bool{EventsTokenSecret: true}, readyAfter: 2, secrets: selfSignedCA()}
	if err := Install(context.Background(), f, Defaults("acme.example"), time.Second); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "create Secret/"+EventsTokenSecret) >= 0 {
		t.Error("the existing probe token was recreated: probes would lose their token")
	}
	key, ok := f.created[SigningKeySecret]["privateKey"].(string)
	if !ok || len(key) != 43 {
		t.Errorf("signing key seed = %q, want 32 bytes in unpadded base64url", key)
	}
	ns, secret, deploy := index(f.log, "apply Namespace/"+Namespace), index(f.log, "create Secret/"+SigningKeySecret), index(f.log, "apply Deployment/sentinel")
	if ns != 0 || secret < ns || deploy < secret {
		t.Errorf("order: namespace %d, signing key %d, deployment %d", ns, secret, deploy)
	}
}

func TestInstallFailsWhenTheConsoleIsNotReadyInTime(t *testing.T) {
	f := &fakeCluster{readyAfter: 1 << 30, secrets: selfSignedCA()}
	err := Install(context.Background(), f, Defaults("acme.example"), 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("err = %v, want a readiness timeout", err)
	}
}

type fakeModules struct{ states [][]bootstrap.ModuleStatus }

func (f *fakeModules) Modules(context.Context) ([]bootstrap.ModuleStatus, error) {
	s := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return s, nil
}

func TestWaitModulesWaitsForEveryModuleExceptTheExternalOnes(t *testing.T) {
	f := &fakeModules{states: [][]bootstrap.ModuleStatus{
		{{Name: "traefik", Sync: "Synced", Health: "Progressing"}},
		{{Name: "traefik", Sync: "Synced", Health: "Healthy"}},
	}}
	if err := WaitModules(context.Background(), f, []string{"traefik", "zitadel"}, []string{"zitadel"}, time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestWaitModulesNamesTheModulesStillPending(t *testing.T) {
	f := &fakeModules{states: [][]bootstrap.ModuleStatus{{{Name: "traefik", Sync: "Synced", Health: "Healthy"}}}}
	err := WaitModules(context.Background(), f, []string{"traefik", "zitadel"}, nil, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "zitadel") || strings.Contains(err.Error(), "traefik") {
		t.Fatalf("err = %v, want zitadel pending only", err)
	}
}

func TestObjectsExposeTheConsoleBehindTheSSOExceptAgentsProbesAndHealth(t *testing.T) {
	objs, err := Objects(Defaults("acme.example"))
	if err != nil {
		t.Fatal(err)
	}
	ui := find(t, objs, "Ingress", "sentinel")
	if got := ui.GetAnnotations()["traefik.ingress.kubernetes.io/router.middlewares"]; got != "devzone-sentinel-strip-identity@kubernetescrd,sso-sso-portal@kubernetescrd" {
		t.Errorf("console middlewares = %q: identity must be stripped, then set by the SSO only", got)
	}
	if got := ui.GetAnnotations()["cert-manager.io/cluster-issuer"]; got != bootstrap.SelfSignedIssuer {
		t.Errorf("issuer = %q", got)
	}
	health := find(t, objs, "Ingress", "sentinel-healthz")
	if got := health.GetAnnotations()["traefik.ingress.kubernetes.io/router.middlewares"]; strings.Contains(got, "sso") {
		t.Errorf("/healthz behind the SSO: %q", got)
	}
	for name, match := range map[string]string{
		"sentinel-events": "Host(`acme.example`) && Path(`/api/events`) && Method(`POST`)",
		"sentinel-agents": "Host(`acme.example`) && PathPrefix(`/api/agents`)",
	} {
		routes, _, _ := unstructured.NestedSlice(find(t, objs, "IngressRoute", name).Object, "spec", "routes")
		r := routes[0].(map[string]any)
		if r["match"] != match {
			t.Errorf("%s match = %v", name, r["match"])
		}
		if mws := r["middlewares"].([]any); len(mws) != 1 || mws[0].(map[string]any)["name"] != "strip-identity" {
			t.Errorf("%s middlewares = %v: identity headers must be stripped", name, mws)
		}
	}
	strip := find(t, objs, "Middleware", "strip-identity")
	headers, _, _ := unstructured.NestedStringMap(strip.Object, "spec", "headers", "customRequestHeaders")
	for _, h := range []string{"X-Auth-Request-User", "X-Auth-Request-Email", "X-Auth-Request-Groups"} {
		if v, ok := headers[h]; !ok || v != "" {
			t.Errorf("%s not stripped", h)
		}
	}
}

func TestAdoptionUsesTheExistingIssuerAndSSO(t *testing.T) {
	o := Defaults("devzone.internal")
	o.Issuer, o.SSONamespace = "devzone-local-ca", "traefik"
	req, err := o.Request()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range req.Modules {
		if m.Name == "sso" {
			t.Error("the sso module is installed although an SSO is adopted")
		}
	}
	if req.Issuer != "" || req.ClusterIssuer != "devzone-local-ca" || req.TLSIssuer() != "devzone-local-ca" {
		t.Errorf("issuer %q cluster issuer %q: the self-signed authority must not be created", req.Issuer, req.ClusterIssuer)
	}
	objs, err := Objects(o)
	if err != nil {
		t.Fatal(err)
	}
	ui := find(t, objs, "Ingress", "sentinel")
	if got := ui.GetAnnotations()["traefik.ingress.kubernetes.io/router.middlewares"]; got != "devzone-sentinel-strip-identity@kubernetescrd,traefik-sso-portal@kubernetescrd" {
		t.Errorf("middlewares = %q", got)
	}
	if got := ui.GetAnnotations()["cert-manager.io/cluster-issuer"]; got != "devzone-local-ca" {
		t.Errorf("issuer = %q", got)
	}
}

func TestConsoleReachesZitadelByItsService(t *testing.T) {
	o := Defaults("acme.example")
	objs, err := Objects(o)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(find(t, objs, "Deployment", "sentinel").Object), "http://devzone-zitadel.zitadel.svc.cluster.local:8080") {
		t.Error("ZITADEL_URL does not target the Service of the devzone release")
	}
	o.ZitadelService = "zitadel"
	objs, _ = Objects(o)
	if !strings.Contains(fmt.Sprint(find(t, objs, "Deployment", "sentinel").Object), "http://zitadel.zitadel.svc.cluster.local:8080") {
		t.Error("ZITADEL_URL ignores the adopted Service")
	}
	o.ZitadelService = "evil.svc"
	if _, err := Objects(o); err == nil {
		t.Error("invalid service accepted")
	}
}

func selfSignedCA() map[string]map[string]string {
	return map[string]map[string]string{bootstrap.SelfSignedCASecret: {"ca.crt": "CA PEM", "tls.crt": "CA PEM"}}
}

func TestInstallGivesTheConsoleTheSelfSignedAuthority(t *testing.T) {
	f := &fakeCluster{secrets: selfSignedCA()}
	if err := Install(context.Background(), f, Defaults("acme.example"), time.Second); err != nil {
		t.Fatal(err)
	}
	cm := f.applied["ConfigMap/"+CAConfigMap]
	if cm == nil || cm.GetNamespace() != Namespace {
		t.Fatalf("ConfigMap %s not applied: %v", CAConfigMap, f.log)
	}
	if v, _, _ := unstructured.NestedString(cm.Object, "data", "devzone-ca.crt"); v != "CA PEM" {
		t.Errorf("CA = %q", v)
	}
	if index(f.log, "apply ConfigMap/"+CAConfigMap) > index(f.log, "apply Deployment/sentinel") {
		t.Error("CA applied after the console deployment")
	}
	objs, _ := Objects(Defaults("acme.example"))
	found := false
	for _, o := range objs {
		if o.GetKind() == "Deployment" && o.GetName() == "sentinel" {
			raw, _ := json.Marshal(o.Object)
			found = strings.Contains(string(raw), `"PLATFORM_CA_FILE","value":"/etc/devzone-ca/devzone-ca.crt"`)
		}
	}
	if !found {
		t.Error("sentinel lacks PLATFORM_CA_FILE")
	}
}

func TestInstallLeavesTheAuthorityOfAnAdoptedIssuer(t *testing.T) {
	f := &fakeCluster{}
	o := Defaults("acme.example")
	o.Issuer = "corp-ca"
	if err := Install(context.Background(), f, o, time.Second); err != nil {
		t.Fatal(err)
	}
	if f.applied["ConfigMap/"+CAConfigMap] != nil {
		t.Error("devzone-ca overwritten for an adopted issuer")
	}
}

func TestTheConsoleRegistersItsOwnClusterOnlyWhenAsked(t *testing.T) {
	env := func(o Options) string {
		objs, err := Objects(o)
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range objs {
			if obj.GetKind() == "Deployment" && obj.GetName() == "sentinel" {
				b, _ := json.Marshal(obj.Object)
				return string(b)
			}
		}
		t.Fatal("no sentinel Deployment")
		return ""
	}
	o := Defaults("devzone.internal")
	if strings.Contains(env(o), "UPDATE_CHECK_URL") {
		t.Error("the search for new versions is disabled by default")
	}
	o.NoUpdateCheck = true
	if got := env(o); !strings.Contains(got, `"UPDATE_CHECK_URL","value":"off"`) {
		t.Errorf("--no-update-check ignored: %s", got)
	}
	if strings.Contains(env(o), "LOCAL_CLUSTER_NAME") {
		t.Error("local registration enabled without --local-cluster")
	}
	o.LocalCluster, o.LocalEnvironment = "devzone", "dev"
	if got := env(o); !strings.Contains(got, `"LOCAL_CLUSTER_NAME","value":"devzone"`) || !strings.Contains(got, "sentinel-local-registration") {
		t.Errorf("local registration not configured: %s", got)
	}
	for _, bad := range [][2]string{{"Devzone", "dev"}, {"devzone", "staging"}, {"a b", "dev"}} {
		o.LocalCluster, o.LocalEnvironment = bad[0], bad[1]
		if err := o.Validate(); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestExtraModulesAreInstalledWithTheBase(t *testing.T) {
	o := Defaults("devzone.internal")
	o.Extra = []string{"gitlab", "nexus", "traefik"}
	got := strings.Join(o.Modules(), ",")
	if got != "traefik,cert-manager,cloudnative-pg,zitadel,sso,gitlab,nexus" {
		t.Errorf("modules = %s", got)
	}
	req, err := o.Request()
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Modules) != 7 {
		t.Errorf("request modules = %v", req.Modules)
	}
	o.Extra = []string{"not-a-module"}
	if _, err := o.Request(); err == nil {
		t.Error("unknown module accepted")
	}
}
