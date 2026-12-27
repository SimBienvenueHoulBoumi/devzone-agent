package selfupdate

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func deployment(image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "devzone-agent", Namespace: "devzone-agent"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "sidecar", Image: "busybox:1"},
			{Name: "agent", Image: image},
		}}}},
	}
}

func agentImage(t *testing.T, u *Updater) string {
	t.Helper()
	d, err := u.client.AppsV1().Deployments("devzone-agent").Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return d.Spec.Template.Spec.Containers[1].Image
}

func TestUpgradeKeepsTheRepository(t *testing.T) {
	for _, tc := range []struct{ from, want string }{
		{"ghcr.io/org/devzone-agent/agent:v0.28.0", "ghcr.io/org/devzone-agent/agent:v0.30.0"},
		{"registry.local:5000/devzone-agent/agent:v0.28.0", "registry.local:5000/devzone-agent/agent:v0.30.0"},
		{"registry.local:5000/agent@sha256:abc", "registry.local:5000/agent:v0.30.0"},
	} {
		u := New(fake.NewSimpleClientset(deployment(tc.from)), "devzone-agent", "devzone-agent", "agent")
		if err := u.Upgrade(context.Background(), "v0.30.0"); err != nil {
			t.Fatalf("%s: %v", tc.from, err)
		}
		if got := agentImage(t, u); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.from, got, tc.want)
		}
	}
}

func TestUpgradeToTheSameVersionChangesNothing(t *testing.T) {
	client := fake.NewSimpleClientset(deployment("ghcr.io/org/agent:v0.30.0"))
	u := New(client, "devzone-agent", "devzone-agent", "agent")
	if err := u.Upgrade(context.Background(), "v0.30.0"); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" {
			t.Fatal("unexpected patch")
		}
	}
}

func TestUpgradeRefusesBadInput(t *testing.T) {
	u := New(fake.NewSimpleClientset(deployment("ghcr.io/org/agent:v0.28.0")), "devzone-agent", "devzone-agent", "agent")
	for _, v := range []string{"", "latest", "v1.2", "v1.2.3-rc1", "1.2.3", "v1.2.3;x"} {
		if err := u.Upgrade(context.Background(), v); !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("%q: got %v", v, err)
		}
	}
	missing := New(fake.NewSimpleClientset(), "devzone-agent", "devzone-agent", "agent")
	if err := missing.Upgrade(context.Background(), "v0.30.0"); err == nil {
		t.Error("missing deployment accepted")
	}
	noContainer := New(fake.NewSimpleClientset(deployment("x:v1.0.0")), "devzone-agent", "devzone-agent", "other")
	if err := noContainer.Upgrade(context.Background(), "v0.30.0"); err == nil {
		t.Error("missing container accepted")
	}
}

func TestParseVersion(t *testing.T) {
	if v, err := ParseVersion("version=v0.30.0"); err != nil || v != "v0.30.0" {
		t.Fatalf("got %q %v", v, err)
	}
	for _, p := range []string{"", "version=", "version=latest", "module=x", "version=v1.2.3;x=y"} {
		if _, err := ParseVersion(p); !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("%q accepted", p)
		}
	}
}
