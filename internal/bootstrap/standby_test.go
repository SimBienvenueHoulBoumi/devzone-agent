package bootstrap

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	for module, path := range map[string][]string{
		"gitlab": {"spec", "source", "helm", "valuesObject", "controllers", "gitlab", "replicas"},
		"nexus":  {"spec", "source", "helm", "valuesObject", "replicas"},
	} {
		c := &standbyCluster{recorder: recorder{asleep: map[string]bool{"devzone-" + module: false}}}
		in := NewInstaller(c)
		m, _ := lookup(module)
		if err := in.Standby(context.Background(), m, true); err != nil {
			t.Fatal(err)
		}
		obj := c.managed[0]
		if n, ok, _ := unstructured.NestedInt64(obj.Object, path...); !ok || n != 0 || !isAsleep(obj) {
			t.Errorf("%s asleep = %v", module, obj.Object)
		}
		if err := in.Standby(context.Background(), m, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.managed[1].Object["spec"]; ok || isAsleep(c.managed[1]) {
			t.Errorf("%s awake = %v, want no field left", module, c.managed[1].Object)
		}
	}
}

// The path must exist in the values of the module: a chart that ignores it would leave the service running.
func TestStandbyPathsMatchTheValuesOfTheModules(t *testing.T) {
	req, err := ParseRequest("modules=traefik,cloudnative-pg,gitlab;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := lookup("gitlab")
	path := standbyReplicas["gitlab"]
	if _, ok, _ := unstructured.NestedMap(ModuleValues(m, req), path[:len(path)-1]...); !ok {
		t.Errorf("no %v in the values of gitlab", path)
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
