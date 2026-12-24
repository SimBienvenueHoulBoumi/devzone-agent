package bootstrap

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func pod(name string, phase corev1.PodPhase, ready bool) corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 9090}}}}},
		Status:     corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

func TestReadyPodSkipsPodsThatCannotServe(t *testing.T) {
	got, err := readyPod([]corev1.Pod{pod("pending", corev1.PodPending, false), pod("starting", corev1.PodRunning, false), pod("ok", corev1.PodRunning, true)})
	if err != nil || got.Name != "ok" {
		t.Fatalf("pod = %v, %v", got, err)
	}
	if _, err := readyPod([]corev1.Pod{pod("starting", corev1.PodRunning, false)}); err == nil {
		t.Error("a pod that is not ready was chosen")
	}
}

func TestTargetPortFollowsTheServiceToTheContainer(t *testing.T) {
	p := pod("ok", corev1.PodRunning, true)
	svc := func(target intstr.IntOrString) *corev1.Service {
		return &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080, TargetPort: target}}}}
	}
	for name, tc := range map[string]struct {
		svc  *corev1.Service
		want int
	}{
		"numeric": {svc(intstr.FromInt32(8081)), 8081},
		"named":   {svc(intstr.FromString("http")), 9090},
		"unset":   {svc(intstr.IntOrString{}), 8080},
	} {
		if got, err := targetPort(tc.svc, &p, 8080); err != nil || got != tc.want {
			t.Errorf("%s: port = %d, %v; want %d", name, got, err, tc.want)
		}
	}
	if _, err := targetPort(svc(intstr.FromString("missing")), &p, 8080); err == nil {
		t.Error("unknown named port accepted")
	}
	if _, err := targetPort(svc(intstr.FromInt32(1)), &p, 9999); err == nil {
		t.Error("absent service port accepted")
	}
}
