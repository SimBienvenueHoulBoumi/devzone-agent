package bootstrap

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// servicePod is a pod of the kafka namespace; owner is the kind of its controller, empty for a bare pod.
func servicePod(name, owner string, ready bool) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kafka"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if owner != "" {
		yes := true
		p.OwnerReferences = []metav1.OwnerReference{{Kind: owner, Name: "owner", Controller: &yes}}
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	return p
}

// Argo CD calls a service healthy as soon as its objects exist; the agent waits for its pods.
func TestReporterWaitsForThePodsOfAService(t *testing.T) {
	stopping := servicePod("old", "StatefulSet", false)
	stopping.DeletionTimestamp, stopping.Finalizers = &metav1.Time{Time: time.Now()}, []string{"test/keep"}
	for name, tc := range map[string]struct {
		health, operation string
		pods              []runtime.Object
		want              string
		changing          bool
	}{
		"no pod yet":                    {"Healthy", "Succeeded", nil, "Progressing", true},
		"downloading its image":         {"Healthy", "Succeeded", []runtime.Object{servicePod("a", "StatefulSet", false)}, "Progressing", true},
		"only the job that prepares it": {"Healthy", "Succeeded", []runtime.Object{servicePod("a", "Job", true)}, "Progressing", true},
		"running":                       {"Healthy", "Succeeded", []runtime.Object{servicePod("a", "StatefulSet", true)}, "Healthy", false},
		"running, next to a bare pod, a job and a stopping pod": {"Healthy", "Succeeded", []runtime.Object{
			servicePod("a", "StatefulSet", true), servicePod("b", "", false), servicePod("c", "Job", false), stopping}, "Healthy", false},
		"not created yet":         {"Missing", "Running", nil, "Progressing", true},
		"deployment failed":       {"Missing", "Failed", nil, "Missing", false},
		"degraded stays degraded": {"Degraded", "Succeeded", nil, "Degraded", false},
	} {
		t.Run(name, func(t *testing.T) {
			app := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
				"metadata": map[string]any{"name": "devzone-kafka", "namespace": ArgoNamespace, "labels": map[string]any{ModuleLabel: "kafka"}},
				"status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": tc.health},
					"operationState": map[string]any{"phase": tc.operation}},
			}}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{appResource: "ApplicationList"}, app)
			st := NewReporter(fake.NewClientset(tc.pods...), dyn, "devzone-agent", NewInstaller(&recorder{})).Status(context.Background())
			if len(st.Modules) != 1 || st.Modules[0].Health != tc.want {
				t.Fatalf("modules = %+v, want health %q", st.Modules, tc.want)
			}
			if st.Changing() != tc.changing {
				t.Errorf("Changing() = %v, want %v", st.Changing(), tc.changing)
			}
		})
	}
}

func TestChangingFollowsTheWorkInProgress(t *testing.T) {
	for name, tc := range map[string]struct {
		status *Status
		want   bool
	}{
		"no base":         {nil, false},
		"at rest":         {&Status{Phase: PhaseDone, Modules: []ModuleStatus{{Name: "kafka", Health: "Healthy"}}}, false},
		"installing":      {&Status{Phase: PhaseApplying}, true},
		"removing":        {&Status{Phase: PhaseDone, Modules: []ModuleStatus{{Name: "kafka", Removing: true}}}, true},
		"updating":        {&Status{Phase: PhaseDone, Modules: []ModuleStatus{{Name: "kafka", Update: &UpdateStatus{Step: StepApplying}}}}, true},
		"update failed":   {&Status{Phase: PhaseDone, Modules: []ModuleStatus{{Name: "kafka", Update: &UpdateStatus{Step: StepFailed}}}}, false},
		"platform module": {&Status{Phase: PhaseDone, Modules: []ModuleStatus{{Name: "traefik", Health: "Progressing"}}}, false},
	} {
		if got := tc.status.Changing(); got != tc.want {
			t.Errorf("%s: Changing() = %v, want %v", name, got, tc.want)
		}
	}
}
