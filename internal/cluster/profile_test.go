package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func sizedNode(name, arch, cpu, mem string, labels map[string]string, provider string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: provider},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{Architecture: arch},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
		},
	}
}

func TestProfileDescribesTheCluster(t *testing.T) {
	client := fake.NewClientset(
		sizedNode("minikube", "arm64", "4", "8Gi", map[string]string{"minikube.k8s.io/name": "minikube"}, ""),
		sizedNode("minikube-m02", "amd64", "2", "4Gi", nil, ""),
		&storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: "standard", Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}},
			Provisioner: "k8s.io/minikube-hostpath",
		},
		&networkingv1.IngressClass{ObjectMeta: metav1.ObjectMeta{Name: "traefik"}, Spec: networkingv1.IngressClassSpec{Controller: "traefik.io/ingress-controller"}},
	)
	disc := client.Discovery().(*fakediscovery.FakeDiscovery)
	disc.FakedServerVersion = &version.Info{GitVersion: "v1.34.1"}
	disc.Resources = []*metav1.APIResourceList{
		{GroupVersion: "argoproj.io/v1alpha1"},
		{GroupVersion: "traefik.io/v1alpha1"},
	}

	snap, err := NewCollector(client).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	p := snap.Profile
	if p == nil {
		t.Fatal("Profile = nil")
	}
	if p.Distribution != "minikube" {
		t.Errorf("Distribution = %q", p.Distribution)
	}
	if strings.Join(p.Architectures, ",") != "amd64,arm64" {
		t.Errorf("Architectures = %v", p.Architectures)
	}
	if p.Allocatable.CPUMillicores != 6000 || p.Allocatable.MemoryBytes != 12<<30 {
		t.Errorf("Allocatable = %+v", p.Allocatable)
	}
	if len(p.StorageClasses) != 1 || !p.StorageClasses[0].Default || p.StorageClasses[0].Provisioner != "k8s.io/minikube-hostpath" {
		t.Errorf("StorageClasses = %+v", p.StorageClasses)
	}
	if len(p.IngressClasses) != 1 || p.IngressClasses[0].Controller != "traefik.io/ingress-controller" {
		t.Errorf("IngressClasses = %+v", p.IngressClasses)
	}
	if !p.Tools.ArgoCD || !p.Tools.Traefik || p.Tools.CertManager {
		t.Errorf("Tools = %+v", p.Tools)
	}
}

func TestDistribution(t *testing.T) {
	tests := []struct {
		name    string
		nodes   []corev1.Node
		version string
		want    string
	}{
		{"k3s from the version", nil, "v1.33.4+k3s1", "k3s"},
		{"rke2 from the version", nil, "v1.33.4+rke2r1", "rke2"},
		{"docker desktop from the node name", []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "docker-desktop"}}}, "v1.34.1", "docker-desktop"},
		{"kind from the provider", []corev1.Node{{Spec: corev1.NodeSpec{ProviderID: "kind://docker/kind/kind-control-plane"}}}, "v1.34.1", "kind"},
		{"eks from the provider", []corev1.Node{{Spec: corev1.NodeSpec{ProviderID: "aws:///eu-west-3a/i-0abc"}}}, "v1.34.1-eks-1", "eks"},
		{"gke from the provider", []corev1.Node{{Spec: corev1.NodeSpec{ProviderID: "gce://p/z/n"}}}, "v1.34.1-gke.1", "gke"},
		{"aks from the provider", []corev1.Node{{Spec: corev1.NodeSpec{ProviderID: "azure:///subscriptions/x"}}}, "v1.34.1", "aks"},
		{"unknown otherwise", []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}}, "v1.34.1", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := distribution(tt.nodes, tt.version); got != tt.want {
				t.Errorf("distribution = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProfileIsCachedThenRefreshed(t *testing.T) {
	client := fake.NewClientset(sizedNode("n1", "amd64", "1", "1Gi", nil, ""))
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.34.1"}
	c := NewCollector(client)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	ctx := context.Background()

	first, _ := c.Snapshot(ctx)
	if _, err := client.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cached, _ := c.Snapshot(ctx)
	if cached.Profile != first.Profile {
		t.Error("profile re-read before profileFreshness")
	}
	now = now.Add(profileFreshness)
	fresh, _ := c.Snapshot(ctx)
	if len(fresh.Profile.StorageClasses) != 1 {
		t.Errorf("profile not refreshed after profileFreshness: %+v", fresh.Profile.StorageClasses)
	}
}

func TestClipBoundsNames(t *testing.T) {
	if got := clip(strings.Repeat("a", 300)); len(got) != maxProfileName {
		t.Errorf("len(clip) = %d", len(got))
	}
}
