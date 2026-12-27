package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

var healthNow = time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)

func oomPod(ns, name, container string, at time.Time) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: container,
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(at)}},
		}}}}
}

func evictedPod(ns, name string, at time.Time, msg string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted", Message: msg,
			Conditions: []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(at)}}}}
}

func TestHealthReportsPressureOOMKillsAndEvictions(t *testing.T) {
	n := node("n1", corev1.ConditionTrue)
	n.Status.Conditions = append(n.Status.Conditions,
		corev1.NodeCondition{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue},
		corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse})
	pods := []corev1.Pod{
		*oomPod("gitlab", "web-1", "webservice", healthNow.Add(-10*time.Minute)),
		*oomPod("old", "app-1", "app", healthNow.Add(-2*time.Hour)), // before lookback: dropped
		*evictedPod("nexus", "nexus-0", healthNow.Add(-5*time.Minute), "The node was low on resource: memory."),
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ok", Name: "fine"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}
	h := health([]corev1.Node{*n}, pods, healthNow, healthDefaults)
	if len(h.Pressure) != 1 || h.Pressure[0] != (NodePressure{Node: "n1", Condition: "MemoryPressure"}) {
		t.Errorf("pressure = %+v", h.Pressure)
	}
	if len(h.OOMKills) != 1 || h.OOMKills[0].Pod != "web-1" || h.OOMKills[0].Container != "webservice" {
		t.Errorf("oomKills = %+v", h.OOMKills)
	}
	if len(h.Evictions) != 1 || h.Evictions[0].Pod != "nexus-0" || !strings.Contains(h.Evictions[0].Message, "memory") {
		t.Errorf("evictions = %+v", h.Evictions)
	}
}

func TestHealthIsBoundedAndKeepsTheLatest(t *testing.T) {
	s := healthDefaults
	s.MaxItems, s.MaxMessage = 2, 5
	var pods []corev1.Pod
	for i := range 4 {
		pods = append(pods, *evictedPod("ns", "p"+string(rune('a'+i)), healthNow.Add(-time.Duration(i)*time.Minute), "a long message"))
	}
	h := health(nil, pods, healthNow, s)
	if len(h.Evictions) != 2 || h.Evictions[0].Pod != "pa" || h.Evictions[1].Pod != "pb" {
		t.Errorf("evictions = %+v", h.Evictions)
	}
	if h.Evictions[0].Message != "a lon" {
		t.Errorf("message = %q", h.Evictions[0].Message)
	}
	if h.Pressure == nil || h.OOMKills == nil {
		t.Error("empty lists must be sent as [] not null")
	}
}

func TestSnapshotCarriesHealth(t *testing.T) {
	client := fake.NewClientset(node("n1", corev1.ConditionTrue), oomPod("gitlab", "web-1", "webservice", time.Now().Add(-time.Minute)))
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.33.1"}
	snap, err := NewCollector(client).Snapshot(context.Background())
	if err != nil || snap.Health == nil || len(snap.Health.OOMKills) != 1 {
		t.Fatalf("snapshot = %+v, %v", snap.Health, err)
	}
}

func TestHealthSettingsAreChecked(t *testing.T) {
	if healthDefaults.Lookback <= 0 || healthDefaults.MaxItems < 1 {
		t.Fatalf("defaults = %+v", healthDefaults)
	}
	for _, bad := range []string{"lookback: soon\nmaxItems: 1\nmaxMessage: 1\n", "lookback: 1h\nmaxItems: 0\nmaxMessage: 1\n",
		"lookback: 1h\nmaxItems: 1\nmaxMessage: 1\nunknown: 1\n"} {
		if _, err := parseHealthSettings([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
