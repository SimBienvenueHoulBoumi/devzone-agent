package cluster

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func node(name string, status corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: status},
		}},
	}
}

func TestSnapshot(t *testing.T) {
	client := fake.NewClientset(node("n1", corev1.ConditionTrue), node("n2", corev1.ConditionFalse))
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.31.2"}

	snap, err := NewCollector(client).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot : %v", err)
	}
	if snap.KubeVersion != "v1.31.2" {
		t.Errorf("KubeVersion = %q", snap.KubeVersion)
	}
	want := []Node{{Name: "n1", Ready: true}, {Name: "n2", Ready: false}}
	if len(snap.Nodes) != len(want) {
		t.Fatalf("Nodes = %+v, attendu %+v", snap.Nodes, want)
	}
	for i := range want {
		if snap.Nodes[i] != want[i] {
			t.Errorf("Nodes[%d] = %+v, attendu %+v", i, snap.Nodes[i], want[i])
		}
	}
}

func TestSnapshotNoNodesIsEmptyNotNil(t *testing.T) {
	client := fake.NewClientset()
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.31.2"}

	snap, err := NewCollector(client).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot : %v", err)
	}
	if snap.Nodes == nil || len(snap.Nodes) != 0 {
		t.Errorf("Nodes = %#v, attendu une liste vide non nil", snap.Nodes)
	}
}
