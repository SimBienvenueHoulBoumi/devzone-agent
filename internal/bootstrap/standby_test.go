package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParseStandby(t *testing.T) {
	m, asleep, err := ParseStandby("module=gitlab;state=asleep")
	if err != nil || m.Name != "gitlab" || !asleep {
		t.Fatalf("%v %v %v", m.Name, asleep, err)
	}
	if m, asleep, err = ParseStandby("module=nexus;state=awake"); err != nil || m.Name != "nexus" || asleep {
		t.Fatalf("%v %v %v", m.Name, asleep, err)
	}
	for _, bad := range []string{"", "module=gitlab", "module=gitlab;state=off", "state=asleep", "module=nope;state=asleep",
		"module=zitadel;state=asleep", "module=traefik;state=asleep", "module=gitlab;state=asleep;x=1"} {
		if _, _, err := ParseStandby(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// standbyCluster records what the standby manager applies.
type standbyCluster struct {
	recorder
	managed []*unstructured.Unstructured
}

func (c *standbyCluster) ApplyAs(ctx context.Context, manager string, obj *unstructured.Unstructured) error {
	if manager == StandbyFieldManager {
		c.managed = append(c.managed, obj)
	}
	return c.Apply(ctx, obj)
}

func TestStandbyStopsTheServiceThenGivesTheFieldsBack(t *testing.T) {
	for module, workload := range map[string]string{"gitlab": "gitlab/devzone-gitlab", "nexus": "nexus/devzone-nexus-nexus3"} {
		c := &standbyCluster{recorder: recorder{asleep: map[string]bool{"devzone-" + module: false}}}
		in := NewInstaller(c)
		m, _ := lookup(module)
		if err := in.Standby(context.Background(), m, true); err != nil {
			t.Fatal(err)
		}
		obj := c.managed[0]
		ignored, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ignoreDifferences")
		if len(ignored) != 1 || !isAsleep(obj) {
			t.Fatalf("%s asleep = %v", module, obj.Object)
		}
		d := ignored[0].(map[string]any)
		if got := fmt.Sprint(d["namespace"], "/", d["name"], d["jsonPointers"]); got != workload+"[/spec/replicas]" {
			t.Errorf("%s ignores %s", module, got)
		}
		if !slices.Equal(c.scaled, []string{workload + "=0"}) || !slices.Equal(c.syncOptions, []string{"devzone-" + module + " " + respectIgnored}) {
			t.Errorf("%s: scaled %v, options %v", module, c.scaled, c.syncOptions)
		}

		if err := in.Standby(context.Background(), m, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.managed[1].Object["spec"]; ok || isAsleep(c.managed[1]) {
			t.Errorf("%s awake = %v, want no field left", module, c.managed[1].Object)
		}
		// Started before the fields are given back, and again after: the periodic pass may have stopped it in between.
		if want := []string{workload + "=0", workload + "=1", workload + "=1"}; !slices.Equal(c.scaled, want) {
			t.Errorf("%s: scaled %v, want %v", module, c.scaled, want)
		}
	}
}

// A sync that had already begun starts the service again: the next pass stops it, and leaves the others alone.
func TestKeepAsleepStopsOnlyTheSleepingServices(t *testing.T) {
	c := &standbyCluster{recorder: recorder{asleep: map[string]bool{"devzone-gitlab": true, "devzone-nexus": false}}}
	if err := NewInstaller(c).keepAsleep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.scaled, []string{"gitlab/devzone-gitlab=0"}) {
		t.Errorf("scaled = %v", c.scaled)
	}
}

// Without this option, any later sync of a sleeping module would start it again.
func TestEveryApplicationKeepsIgnoredFields(t *testing.T) {
	m, _ := lookup("traefik")
	options, _, _ := unstructured.NestedStringSlice(Application(m, Request{}).Object, "spec", "syncPolicy", "syncOptions")
	if !slices.Contains(options, respectIgnored) {
		t.Errorf("syncOptions = %v", options)
	}
}

func TestStandbyRefusals(t *testing.T) {
	c := &standbyCluster{}
	in := NewInstaller(c)
	m, _ := lookup("nexus")
	if err := in.Standby(context.Background(), m, true); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("absent module: %v", err)
	}
	c.asleep = map[string]bool{"devzone-nexus": false}
	in.phase = PhaseApplying
	if err := in.Standby(context.Background(), m, true); !errors.Is(err, ErrBusy) {
		t.Errorf("during an install: %v", err)
	}
	if len(c.managed) != 0 {
		t.Errorf("applied = %d", len(c.managed))
	}
}

// Its API does not answer while it sleeps: calling it would only log an error every minute.
func TestSleepingNexusIsNotCalled(t *testing.T) {
	rec, _, n, in, req := adoptedNexus(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	rec.asleep = map[string]bool{"devzone-nexus": true}
	in.nexus = func(context.Context, string, string, string, any, any) (string, error) {
		t.Error("Nexus called while asleep")
		return "", errors.New("503")
	}
	if err := in.SyncAccess(context.Background()); err != nil {
		t.Errorf("SyncAccess: %v", err)
	}
	rec.asleep["devzone-nexus"] = false
	called := false
	in.nexus = func(ctx context.Context, password, method, path string, body, out any) (string, error) {
		called = true
		return n.api(ctx, password, method, path, body, out)
	}
	_ = in.SyncAccess(context.Background())
	if !called {
		t.Error("Nexus still ignored once awake")
	}
}

// What the standby reads and writes in the cluster.
func TestKubeStandbyCalls(t *testing.T) {
	ctx := context.Background()
	m, _ := lookup("gitlab")
	app := standbyApplication(m, true, false)
	app.SetLabels(map[string]string{ModuleLabel: "gitlab"})
	_ = unstructured.SetNestedStringSlice(app.Object, []string{"CreateNamespace=true"}, "spec", "syncPolicy", "syncOptions")
	sts := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"name": "devzone-gitlab", "namespace": "gitlab"},
		"spec":     map[string]any{"replicas": int64(1)},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		appResource: "ApplicationList", statefulSetResource: "StatefulSetList",
	}, app, sts)
	k := &Kube{dyn: dyn}

	if asleep, found, err := k.ApplicationAsleep(ctx, "devzone-gitlab"); err != nil || !asleep || !found {
		t.Errorf("asleep = %v, found = %v, err = %v", asleep, found, err)
	}
	if asleep, found, err := k.ApplicationAsleep(ctx, "devzone-nexus"); err != nil || asleep || found {
		t.Errorf("absent: asleep = %v, found = %v, err = %v", asleep, found, err)
	}

	// The console learns it from the heartbeat.
	modules := NewReporter(fake.NewClientset(), dyn, "devzone-agent", nil).Status(ctx).Modules
	if len(modules) != 1 || !modules[0].Asleep || !modules[0].CanSleep {
		t.Errorf("reported modules = %+v", modules)
	}

	for range 2 { // the second call changes nothing
		if err := k.EnsureSyncOption(ctx, "devzone-gitlab", respectIgnored); err != nil {
			t.Fatal(err)
		}
	}
	got, err := dyn.Resource(appResource).Namespace(ArgoNamespace).Get(ctx, "devzone-gitlab", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if options, _, _ := unstructured.NestedStringSlice(got.Object, "spec", "syncPolicy", "syncOptions"); !slices.Equal(options, []string{"CreateNamespace=true", respectIgnored}) {
		t.Errorf("syncOptions = %v", options)
	}

	for _, want := range []int64{0, 1} {
		if err := k.ScaleStatefulSet(ctx, "gitlab", "devzone-gitlab", want); err != nil {
			t.Fatal(err)
		}
		got, err := dyn.Resource(statefulSetResource).Namespace("gitlab").Get(ctx, "devzone-gitlab", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if n, _, _ := unstructured.NestedInt64(got.Object, "spec", "replicas"); n != want {
			t.Errorf("replicas = %d, want %d", n, want)
		}
	}
	if err := k.ScaleStatefulSet(ctx, "nexus", nexusService, 0); err != nil {
		t.Errorf("absent workload: %v", err)
	}
}
