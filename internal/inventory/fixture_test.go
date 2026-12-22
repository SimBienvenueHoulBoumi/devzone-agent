package inventory

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func testBoolPtr(v bool) *bool    { return &v }
func testInt32Ptr(v int32) *int32 { return &v }
func testInt64Ptr(v int64) *int64 { return &v }

// fixture builds a synthetic cluster: Kubernetes objects and a simulated metrics API.
func fixture(t *testing.T) *fake.Clientset {
	t.Helper()
	t1 := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	return fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "prod"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"},
			Spec:       appsv1.DeploymentSpec{Replicas: testInt32Ptr(2)},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api"},
			Spec:       appsv1.DeploymentSpec{},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-1"},
			Spec: corev1.PodSpec{
				SecurityContext: &corev1.PodSecurityContext{
					RunAsNonRoot: testBoolPtr(true),
					RunAsUser:    testInt64Ptr(1000),
				},
				InitContainers: []corev1.Container{{
					Name:  "init",
					Image: "harbor.devzone.internal/app/init:1.0.0",
					SecurityContext: &corev1.SecurityContext{
						RunAsNonRoot: testBoolPtr(true),
						RunAsUser:    testInt64Ptr(1000),
					},
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					}},
				}},
				Containers: []corev1.Container{
					{
						Name:  "app",
						Image: "harbor.devzone.internal/app/web:1.2.3",
						SecurityContext: &corev1.SecurityContext{
							RunAsNonRoot: testBoolPtr(false),
							RunAsUser:    testInt64Ptr(0),
						},
						Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						}},
					},
					{Name: "sidecar", Image: "harbor.devzone.internal/app/proxy:2.0.0"},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api-1"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "harbor.devzone.internal/app/api:3.0.0"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		},
		&networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"},
			Spec:       networkingv1.IngressSpec{TLS: []networkingv1.IngressTLS{{Hosts: []string{"web.devzone.internal"}}}},
		},
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "legacy"}},
		&networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "edge"},
			Spec:       networkingv1.IngressSpec{TLS: []networkingv1.IngressTLS{{}}},
		},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: "default", Name: "ev-1"},
			InvolvedObject: corev1.ObjectReference{Namespace: "default", Name: "web-1"},
			Source:         corev1.EventSource{Component: "kubelet"},
			Type:           corev1.EventTypeWarning,
			Message:        "Back-off pulling image",
			LastTimestamp:  metav1.NewTime(t1),
		},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: "prod", Name: "ev-2"},
			InvolvedObject: corev1.ObjectReference{Namespace: "prod", Name: "api-1"},
			Source:         corev1.EventSource{Component: "scheduler"},
			Type:           corev1.EventTypeNormal,
			Message:        "Scheduled",
			EventTime:      metav1.NewMicroTime(t2),
		},
	)
}
