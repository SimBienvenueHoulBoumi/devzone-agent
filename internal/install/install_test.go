package install

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeCluster records what the install does, in order.
type fakeCluster struct {
	steps     []string
	secrets   map[string][]byte
	configs   map[string]string
	readyIn   int
	failApply string
	// objects : objets lus par Get, par kind/nom.
	objects map[string]*unstructured.Unstructured
	// applied : objets appliqués, dans l'ordre.
	applied []*unstructured.Unstructured
}

func newFake() *fakeCluster {
	return &fakeCluster{secrets: map[string][]byte{}, configs: map[string]string{}}
}

func (f *fakeCluster) Apply(_ context.Context, o *unstructured.Unstructured) error {
	if o.GetName() == f.failApply {
		return errors.New("boom")
	}
	f.steps = append(f.steps, "apply "+o.GetKind()+"/"+o.GetName())
	f.applied = append(f.applied, o)
	return nil
}

func (f *fakeCluster) Delete(_ context.Context, o *unstructured.Unstructured) error {
	f.steps = append(f.steps, "delete "+o.GetKind()+"/"+o.GetName())
	return nil
}

func (f *fakeCluster) UpsertSecretKey(_ context.Context, ns, name, key string, value []byte) error {
	f.steps = append(f.steps, "secret "+ns+"/"+name)
	f.secrets[key] = value
	return nil
}

func (f *fakeCluster) UpsertConfigMapKey(_ context.Context, ns, name, key, value string) error {
	f.steps = append(f.steps, "configmap "+ns+"/"+name)
	f.configs[key] = value
	return nil
}

func (f *fakeCluster) DeploymentReady(context.Context, string, string) (bool, error) {
	if f.readyIn > 0 {
		f.readyIn--
		return false, nil
	}
	return true, nil
}

func (f *fakeCluster) Get(_ context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	cur, ok := f.objects[o.GetKind()+"/"+o.GetName()]
	if ok && o.GetKind() == "Deployment" && f.readyIn > 0 {
		f.readyIn--
		stale := cur.DeepCopy()
		_ = unstructured.SetNestedField(stale.Object, int64(0), "status", "updatedReplicas")
		return stale, true, nil
	}
	return cur, ok, nil
}

func noSleep(t *testing.T) {
	t.Helper()
	saved := sleep
	sleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { sleep = saved })
}

func opts() Options {
	return Options{Context: "lab", Platform: "https://devzone.example", Version: "v1.2.3", Token: "secret-token"}
}

func TestRenderPinsTheImageAndThePlatform(t *testing.T) {
	objs, err := Render("v1.2.3", "https://devzone.example")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var found bool
	for _, o := range objs {
		if o.GetKind() != "Deployment" {
			continue
		}
		found = true
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		ctr := containers[0].(map[string]any)
		if ctr["image"] != ImageRepo+":v1.2.3" {
			t.Errorf("image = %v", ctr["image"])
		}
		var platform any
		for _, e := range ctr["env"].([]any) {
			if v := e.(map[string]any); v["name"] == "PLATFORM_URL" {
				platform = v["value"]
			}
		}
		if platform != "https://devzone.example" {
			t.Errorf("PLATFORM_URL = %v", platform)
		}
	}
	if !found {
		t.Fatal("no Deployment in the manifest")
	}
	if _, err := Render("latest", "https://devzone.example"); err == nil {
		t.Error("Render accepted a non-release version")
	}
	if _, err := Render("v1.2.3", "http://devzone.example"); err == nil {
		t.Error("Render accepted a non-https platform")
	}
}

func TestRunOrdersTheStepsAndKeepsTheTokenOutOfTheOutput(t *testing.T) {
	noSleep(t)
	f := newFake()
	f.readyIn = 2
	var out bytes.Buffer
	o := opts()
	o.CA = []byte("PEM")
	o.Wait = time.Minute
	if err := Run(context.Background(), o, f, &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.steps[0] != "apply Namespace/devzone-agent" || f.steps[1] != "secret devzone-agent/devzone-agent" || f.steps[2] != "configmap devzone-agent/devzone-ca" {
		t.Errorf("steps = %v", f.steps)
	}
	if last := f.steps[len(f.steps)-1]; last != "apply Deployment/devzone-agent" {
		t.Errorf("last step = %q, want the Deployment", last)
	}
	if string(f.secrets[TokenKey]) != "secret-token" || f.configs[CAKey] != "PEM" {
		t.Errorf("secret/configmap = %q %q", f.secrets[TokenKey], f.configs[CAKey])
	}
	text := out.String()
	if strings.Contains(text, "secret-token") {
		t.Error("the token leaked into the output")
	}
	for _, want := range []string{"context lab", "manifest applied", "agent started"} {
		if !strings.Contains(text, want) {
			t.Errorf("output misses %q:\n%s", want, text)
		}
	}
}

func TestRunWithoutCAOrWaitAndWithTheOptIn(t *testing.T) {
	f := newFake()
	o := opts()
	o.AllowBootstrap = true
	var out bytes.Buffer
	if err := Run(context.Background(), o, f, &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, s := range f.steps {
		if strings.HasPrefix(s, "configmap") {
			t.Errorf("configmap written without a CA: %v", f.steps)
		}
	}
	if !strings.Contains(strings.Join(f.steps, ","), "apply ServiceAccount/devzone-installer") {
		t.Errorf("opt-in not applied: %v", f.steps)
	}
	if strings.Contains(out.String(), "waiting") {
		t.Errorf("waited with Wait = 0:\n%s", out.String())
	}
}

func TestRunReportsTheFailingObjectAndATimeout(t *testing.T) {
	f := newFake()
	f.failApply = "devzone-agent"
	if err := Run(context.Background(), opts(), f, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "namespace devzone-agent") {
		t.Errorf("err = %v", err)
	}

	noSleep(t)
	f = newFake()
	f.readyIn = 1 << 30
	o := opts()
	o.Wait = time.Nanosecond
	if err := Run(context.Background(), o, f, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Errorf("timeout err = %v", err)
	}
}

func TestAllowAndRevokeTouchOnlyTheOptIn(t *testing.T) {
	f := newFake()
	if err := Allow(context.Background(), "lab", f, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := Revoke(context.Background(), "lab", f, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.steps {
		if strings.Contains(s, "Deployment") || strings.Contains(s, "Namespace") {
			t.Errorf("opt-in touched the agent: %v", f.steps)
		}
	}
	if !strings.Contains(strings.Join(f.steps, ","), "delete ClusterRoleBinding/devzone-installer") {
		t.Errorf("steps = %v", f.steps)
	}
}

func TestReadToken(t *testing.T) {
	if tok, err := ReadToken("-", strings.NewReader("  abc\n")); err != nil || tok != "abc" {
		t.Errorf("stdin token = %q, %v", tok, err)
	}
	if _, err := ReadToken("-", strings.NewReader("\n")); err == nil {
		t.Error("empty stdin accepted")
	}
	if _, err := ReadToken("", nil); err == nil {
		t.Error("missing token accepted")
	}
}

// deployedAgent : déploiement d'un agent v0.1.0 relié à platform, déjà déployé.
func deployedAgent(t *testing.T, platform string) *unstructured.Unstructured {
	t.Helper()
	objs, err := Render("v0.1.0", platform)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			o.SetGeneration(2)
			_ = unstructured.SetNestedMap(o.Object, map[string]any{
				"observedGeneration": int64(2), "replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": int64(1),
			}, "status")
			return o
		}
	}
	t.Fatal("no deployment")
	return nil
}

func TestUpgradeKeepsTheRegistrationAndThePlatform(t *testing.T) {
	noSleep(t)
	f := newFake()
	f.readyIn = 2
	f.objects = map[string]*unstructured.Unstructured{"Deployment/devzone-agent": deployedAgent(t, "https://devzone.example.org")}
	var out strings.Builder
	if err := Upgrade(context.Background(), UpgradeOptions{Context: "lab", Version: "v0.2.0", Wait: time.Minute}, f, &out); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	for _, s := range f.steps {
		if strings.HasPrefix(s, "secret ") || strings.HasPrefix(s, "configmap ") {
			t.Errorf("registration or CA touched: %s", s)
		}
		if strings.Contains(s, "devzone-installer") || strings.Contains(s, "devzone-agent-bootstrap") {
			t.Errorf("bootstrap opt-in applied although it was not given: %s", s)
		}
	}
	if !contains(f.steps, "apply Deployment/devzone-agent") {
		t.Errorf("steps = %v", f.steps)
	}
	if !strings.Contains(out.String(), "v0.1.0 -> v0.2.0 (platform https://devzone.example.org)") || !strings.Contains(out.String(), "agent upgraded") {
		t.Errorf("output = %q", out.String())
	}
	if f.readyIn != 0 {
		t.Error("upgrade did not wait for the roll-out")
	}
}

func TestUpgradeKeepsAGivenBootstrapOptIn(t *testing.T) {
	f := newFake()
	binding := &unstructured.Unstructured{}
	f.objects = map[string]*unstructured.Unstructured{
		"Deployment/devzone-agent":            deployedAgent(t, "https://devzone.example.org"),
		"RoleBinding/devzone-agent-bootstrap": binding,
	}
	if err := Upgrade(context.Background(), UpgradeOptions{Context: "lab", Version: "v0.2.0"}, f, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !contains(f.steps, "apply RoleBinding/devzone-agent-bootstrap") {
		t.Errorf("opt-in not kept: %v", f.steps)
	}
}

func TestUpgradeRefusesWithoutAnInstalledAgent(t *testing.T) {
	f := newFake()
	err := Upgrade(context.Background(), UpgradeOptions{Context: "lab", Version: "v0.2.0"}, f, io.Discard)
	if err == nil || len(f.steps) != 0 {
		t.Errorf("err %v steps %v", err, f.steps)
	}
}

// Whoever refused to read GitHub at installation is not asked again by an upgrade.
func TestUpgradeKeepsTheUpdateCheckOff(t *testing.T) {
	objs, err := Render("v0.2.0", "https://devzone.example.org")
	if err != nil {
		t.Fatal(err)
	}
	for i, off := range []bool{false, true} {
		if off {
			if err := skipUpdateCheck(objs); err != nil {
				t.Fatal(err)
			}
		}
		for _, o := range objs {
			if o.GetKind() == "Deployment" {
				if _, _, _, got, err := installedAgent(o.Object); err != nil || got != off {
					t.Errorf("%d: off = %v, %v", i, got, err)
				}
			}
		}
	}
}

func contains(steps []string, s string) bool { return slices.Contains(steps, s) }

func TestInstallFromTheRegistryAndUpgradeKeepsIt(t *testing.T) {
	objs, err := RenderFrom("v0.2.0", "https://devzone.example.org", "registry.corp/devzone")
	if err != nil {
		t.Fatal(err)
	}
	var dep *unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			dep = o
		}
	}
	platform, version, registry, _, err := installedAgent(dep.Object)
	if err != nil || platform != "https://devzone.example.org" || version != "v0.2.0" || registry != "registry.corp/devzone" {
		t.Errorf("installed: %q %q %q %v", platform, version, registry, err)
	}
	ctrs, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
	if img := ctrs[0].(map[string]any)["image"]; img != "registry.corp/devzone/ghcr.io/simbienvenuehoulboumi/devzone-agent/agent:v0.2.0" {
		t.Errorf("image = %v", img)
	}
	if _, err := RenderFrom("v0.2.0", "https://devzone.example.org", "https://evil"); err == nil {
		t.Error("invalid registry accepted")
	}
	dep.SetGeneration(1)
	_ = unstructured.SetNestedMap(dep.Object, map[string]any{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": int64(1)}, "status")
	f := newFake()
	f.objects = map[string]*unstructured.Unstructured{"Deployment/devzone-agent": dep}
	var out strings.Builder
	if err := Upgrade(context.Background(), UpgradeOptions{Context: "lab", Version: "v0.3.0"}, f, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "v0.2.0 -> v0.3.0") {
		t.Errorf("output = %q", out.String())
	}
}

func TestReinstallRestartsTheAgentOnlyWithOtherValues(t *testing.T) {
	digest := func(token string, ca []byte) string {
		f := newFake()
		opts := Options{Context: "lab", Platform: "https://devzone.example", Version: "v1.0.0", Token: token, CA: ca}
		if err := Run(context.Background(), opts, f, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, o := range f.applied {
			if o.GetKind() == "Deployment" {
				v, _, _ := unstructured.NestedString(o.Object, "spec", "template", "metadata", "annotations", DigestAnnotation)
				return v
			}
		}
		t.Fatal("no Deployment applied")
		return ""
	}
	first := digest("tok-1", nil)
	if first == "" || digest("tok-1", nil) != first {
		t.Errorf("identical reinstall changes the digest")
	}
	if digest("tok-2", nil) == first || digest("tok-1", []byte("CA")) == first {
		t.Error("another token or CA does not restart the agent")
	}
	if strings.Contains(first, "tok") {
		t.Error("digest leaks the token")
	}
}
