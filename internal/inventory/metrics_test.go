package inventory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCollectorDegradesWhenMetricsUnavailable(t *testing.T) {
	client := fixture(t)
	c := NewCollector(client)
	c.metricsRaw = func(context.Context, string) ([]byte, error) {
		return nil, errors.New("metrics-server absent")
	}
	inv, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(inv.Metrics) != 0 || inv.Metrics == nil {
		t.Errorf("metrics = %v, want []", inv.Metrics)
	}
	if len(inv.Pods) != 2 {
		t.Errorf("partial inventory: %d pods", len(inv.Pods))
	}
}

func TestCollectorWithoutMetricsClient(t *testing.T) {
	client := fixture(t)
	c := NewCollector(client)
	// The fake clientset has no metrics RESTClient: the inventory must remain usable.
	inv, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(inv.Namespaces) != 2 {
		t.Errorf("namespaces = %v", inv.Namespaces)
	}
}

func TestMapEventFallbacksAndClamp(t *testing.T) {
	long := strings.Repeat("a", maxEventMessageLen+50)
	when := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	ev := corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "default", Name: "ev"},
		InvolvedObject: corev1.ObjectReference{Name: "pod-without-ns"},
		Type:           "Other",
		Message:        long,
		FirstTimestamp: metav1.NewTime(when),
	}
	got := mapEvent(ev)
	if got.Source != "kubernetes" || got.Subject != "default/pod-without-ns" || got.Severity != "info" || !got.Time.Equal(when) {
		t.Errorf("event fallback = %+v", got)
	}
	if len(got.Message) != maxEventMessageLen {
		t.Errorf("message truncated to %d bytes, want %d", len(got.Message), maxEventMessageLen)
	}
	// Truncation without splitting a multi-byte character.
	if got := clamp(strings.Repeat("é", 10), 5); got != "éé" {
		t.Errorf("UTF-8 clamp = %q", got)
	}
}

func TestMetricQuantityHelpers(t *testing.T) {
	if v, ok := parseUsage(map[string]string{"cpu": "100m"}, "cpu"); !ok || v != 0.1 {
		t.Errorf("parseUsage cpu = %v, %v", v, ok)
	}
	if _, ok := parseUsage(map[string]string{"cpu": "not-a-quantity"}, "cpu"); ok {
		t.Error("invalid quantity accepted")
	}
	if _, ok := parseUsage(map[string]string{"cpu": "-1"}, "cpu"); ok {
		t.Error("negative value accepted")
	}
	if _, ok := parseUsage(map[string]string{}, "memory"); ok {
		t.Error("missing key accepted")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
