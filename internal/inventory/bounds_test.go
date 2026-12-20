package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBoundInventoryCapsCollectionsAndContainers(t *testing.T) {
	inv := Inventory{
		Namespaces:  make([]string, maxNamespaces+5),
		Deployments: make([]Deployment, maxDeployments+5),
		Pods:        make([]Pod, maxPods+5),
		Ingresses:   make([]Ingress, maxIngresses+5),
		Metrics:     make([]Metric, maxMetrics+5),
		Events:      make([]EventRecord, maxEvents+5),
	}
	inv.Pods[0].Containers = make([]Container, maxContainers)
	inv.Pods[1].Containers = nil
	inv.Pods[2].Containers = []Container{{Name: "extra"}}
	inv.Ingresses[0].TLSHosts = make([]string, maxTLSHosts+2)

	boundInventory(&inv)

	if len(inv.Namespaces) != maxNamespaces || len(inv.Deployments) != maxDeployments ||
		len(inv.Pods) != maxPods || len(inv.Ingresses) != maxIngresses ||
		len(inv.Metrics) != maxMetrics || len(inv.Events) != maxEvents {
		t.Fatalf("collections not capped: ns=%d dep=%d pods=%d ing=%d metrics=%d events=%d",
			len(inv.Namespaces), len(inv.Deployments), len(inv.Pods), len(inv.Ingresses), len(inv.Metrics), len(inv.Events))
	}
	if len(inv.Pods[0].Containers) != maxContainers {
		t.Errorf("first pod containers = %d, want %d", len(inv.Pods[0].Containers), maxContainers)
	}
	if inv.Pods[1].Containers == nil || len(inv.Pods[1].Containers) != 0 {
		t.Errorf("second pod containers = %#v, want non-nil empty slice", inv.Pods[1].Containers)
	}
	if len(inv.Pods[2].Containers) != 0 {
		t.Errorf("third pod containers = %d, want 0 once budget is spent", len(inv.Pods[2].Containers))
	}
	if len(inv.Ingresses[0].TLSHosts) != maxTLSHosts {
		t.Errorf("TLS hosts = %d, want %d", len(inv.Ingresses[0].TLSHosts), maxTLSHosts)
	}
}

func TestMappingClampsFieldsAndDropsNegativeUID(t *testing.T) {
	uid := int64(-1)
	ctr := mapContainer(corev1.Container{
		Name:  strings.Repeat("n", maxFieldLen+10),
		Image: strings.Repeat("i", maxImageLen+10),
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: &uid,
		},
	})
	if len(ctr.Name) != maxFieldLen || len(ctr.Image) != maxImageLen {
		t.Errorf("container fields not clamped: name=%d image=%d", len(ctr.Name), len(ctr.Image))
	}
	if ctr.SecurityContext.RunAsUser != nil {
		t.Errorf("negative UID kept: %v", *ctr.SecurityContext.RunAsUser)
	}

	ev := corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{Namespace: strings.Repeat("s", maxEventFieldLen+5)},
		InvolvedObject:      corev1.ObjectReference{Name: strings.Repeat("p", maxEventFieldLen+5)},
		Source:              corev1.EventSource{Component: strings.Repeat("c", maxEventFieldLen+5)},
		ReportingController: strings.Repeat("r", maxEventFieldLen+5),
		Type:                strings.Repeat("t", maxEventKindLen+5),
		Message:             strings.Repeat("m", maxEventMessageLen+5),
	}
	rec := mapEvent(ev)
	if len(rec.Source) != maxEventFieldLen || len(rec.Kind) != maxEventKindLen ||
		len(rec.Subject) != maxEventFieldLen || len(rec.Message) != maxEventMessageLen {
		t.Errorf("event fields not clamped: %+v", rec)
	}
}

func TestCollectorOutputIsStable(t *testing.T) {
	client := fixture(t)
	collect := func() []byte {
		c := NewCollector(client)
		inv, err := c.Inventory(context.Background())
		if err != nil {
			t.Fatalf("Inventory: %v", err)
		}
		raw, err := json.Marshal(inv)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return raw
	}
	first := collect()
	second := collect()
	if !bytes.Equal(first, second) {
		t.Fatalf("output is not stable:\nfirst:  %s\nsecond: %s", first, second)
	}
}
