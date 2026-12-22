package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestCollectorInventory(t *testing.T) {
	client := fixture(t)
	c := NewCollector(client).WithLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	c.metricsRaw = func(_ context.Context, path string) ([]byte, error) {
		switch path {
		case "/apis/metrics.k8s.io/v1beta1/nodes":
			return []byte(`{"items":[{"metadata":{"name":"n1"},"usage":{"cpu":"250m","memory":"1Gi"}}]}`), nil
		case "/apis/metrics.k8s.io/v1beta1/pods":
			return []byte(`{"items":[{"metadata":{"name":"web-1","namespace":"default"},"containers":[{"name":"app","usage":{"cpu":"100m","memory":"128Mi"}},{"name":"sidecar","usage":{"cpu":"50m","memory":"64Mi"}}]},{"metadata":{"name":"no-usage","namespace":"default"},"containers":[]}]}`), nil
		default:
			return nil, errors.New("unexpected path")
		}
	}

	inv, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if want := []string{"default", "prod"}; !equalStrings(inv.Namespaces, want) {
		t.Errorf("namespaces = %v, want %v", inv.Namespaces, want)
	}
	if len(inv.Deployments) != 2 {
		t.Fatalf("deployments = %d, want 2", len(inv.Deployments))
	}
	if d := inv.Deployments[0]; d.Namespace != "default" || d.Name != "web" || d.Replicas != 2 || d.ReadyReplicas != 1 {
		t.Errorf("web deployment = %+v", d)
	}
	if d := inv.Deployments[1]; d.Namespace != "prod" || d.Name != "api" || d.Replicas != 1 || d.ReadyReplicas != 1 {
		t.Errorf("api deployment = %+v", d)
	}

	if len(inv.Pods) != 2 {
		t.Fatalf("pods = %d, want 2", len(inv.Pods))
	}
	pod := inv.Pods[0]
	if pod.Namespace != "default" || pod.Name != "web-1" || pod.Phase != "Running" {
		t.Errorf("web-1 pod = %+v", pod)
	}
	if pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot ||
		pod.SecurityContext.RunAsUser == nil || *pod.SecurityContext.RunAsUser != 1000 {
		t.Errorf("pod securityContext = %+v", pod.SecurityContext)
	}
	if len(pod.Containers) != 3 {
		t.Fatalf("containers = %d, want 3 (init and regular)", len(pod.Containers))
	}
	app := pod.Containers[0]
	if app.Name != "app" || app.Image != "harbor.devzone.internal/app/web:1.2.3" ||
		app.SecurityContext.RunAsNonRoot == nil || *app.SecurityContext.RunAsNonRoot ||
		app.SecurityContext.RunAsUser == nil || *app.SecurityContext.RunAsUser != 0 ||
		app.Resources.Limits.CPU != "500m" || app.Resources.Limits.Memory != "256Mi" {
		t.Errorf("app container = %+v", app)
	}
	initCtr := pod.Containers[1]
	if initCtr.Name != "init" || initCtr.Image != "harbor.devzone.internal/app/init:1.0.0" ||
		initCtr.SecurityContext.RunAsNonRoot == nil || !*initCtr.SecurityContext.RunAsNonRoot ||
		initCtr.Resources.Limits.CPU != "100m" || initCtr.Resources.Limits.Memory != "128Mi" {
		t.Errorf("init container = %+v", initCtr)
	}
	side := pod.Containers[2]
	if side.SecurityContext.RunAsNonRoot != nil || side.SecurityContext.RunAsUser != nil ||
		side.Resources.Limits.CPU != "" || side.Resources.Limits.Memory != "" {
		t.Errorf("sidecar container = %+v", side)
	}

	if len(inv.Ingresses) != 3 {
		t.Fatalf("ingresses = %d, want 3", len(inv.Ingresses))
	}
	if ing := inv.Ingresses[0]; ing.Name != "legacy" || len(ing.TLSHosts) != 0 || ing.TLSHosts == nil {
		t.Errorf("legacy ingress = %+v", ing)
	}
	if ing := inv.Ingresses[1]; ing.Name != "web" || !equalStrings(ing.TLSHosts, []string{"web.devzone.internal"}) {
		t.Errorf("web ingress = %+v", ing)
	}
	if ing := inv.Ingresses[2]; ing.Name != "edge" || !equalStrings(ing.TLSHosts, []string{""}) {
		t.Errorf("edge ingress = %+v", ing)
	}

	// Metrics are sorted by scope, name, subject; CPU in cores, memory in bytes.
	if len(inv.Metrics) != 4 {
		t.Fatalf("metrics = %v, want 4", inv.Metrics)
	}
	wants := []struct {
		name, scope, subject, unit string
		value                      float64
	}{
		{"cpu", "node", "n1", "cores", 0.25},
		{"memory", "node", "n1", "bytes", 1073741824},
		{"cpu", "pod", "default/web-1", "cores", 0.15},
		{"memory", "pod", "default/web-1", "bytes", 201326592},
	}
	for i, want := range wants {
		got := inv.Metrics[i]
		if got.Name != want.name || got.Scope != want.scope || got.Subject != want.subject || got.Unit != want.unit {
			t.Errorf("metric %d = %+v, want %+v", i, got, want)
		}
		diff := got.Value - want.value
		if diff < 0 {
			diff = -diff
		}
		if diff > 0.0001 {
			t.Errorf("metric %d value %v, want %v", i, got.Value, want.value)
		}
	}

	if len(inv.Events) != 2 {
		t.Fatalf("events = %v, want 2", inv.Events)
	}
	if ev := inv.Events[0]; ev.Subject != "default/web-1" || ev.Source != "kubelet" || ev.Kind != "Warning" ||
		ev.Severity != "warning" || ev.Message != "Back-off pulling image" || !ev.Time.Equal(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("warning event = %+v", ev)
	}
	if ev := inv.Events[1]; ev.Subject != "prod/api-1" || ev.Severity != "info" || ev.Kind != "Normal" || ev.Message != "Scheduled" {
		t.Errorf("normal event = %+v", ev)
	}

	// Inventory JSON carries every contract key, even when empty.
	raw, err := json.Marshal(inv)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"namespaces":`, `"deployments":`, `"pods":`, `"ingresses":`, `"metrics":`, `"events":`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("key %s missing from JSON: %s", key, raw)
		}
	}
}
