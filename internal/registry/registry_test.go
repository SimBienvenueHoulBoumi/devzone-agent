package registry

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func node(name string, images ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"minikube.k8s.io/name": "devzone"}}}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.49.2"}}
	n.Status.NodeInfo.Architecture = "arm64"
	if len(images) > 0 {
		n.Status.Images = []corev1.ContainerImage{{Names: images}}
	}
	return n
}

// readyPods : le pod du registre devient prêt dès qu'il est listé (pas de kubelet dans le faux client).
func readyPods(cs *fake.Clientset) {
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "zot-1", Namespace: Namespace, Labels: labels()}}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: Name, Ready: true}}
		return true, &corev1.PodList{Items: []corev1.Pod{p}}, nil
	})
}

func TestStartRefusesWhenTheImageIsNotOnTheNode(t *testing.T) {
	cs := fake.NewSimpleClientset(node("devzone"))
	_, err := start(context.Background(), cs, Options{}, &bytes.Buffer{}, func(time.Duration) {})
	if !errors.Is(err, ErrImageMissing) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"devzonectl bundle export-image", "--platform linux/arm64", "minikube -p devzone image load zot.tar"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("instructions lack %q: %v", want, err)
		}
	}
	if _, err := cs.AppsV1().Deployments(Namespace).Get(context.Background(), Name, metav1.GetOptions{}); err == nil {
		t.Error("deployed without the image")
	}
}

func TestStartDeploysTheRegistryOnTheNode(t *testing.T) {
	// Le nœud déclare l'image sous sa forme courte : comparée sous sa forme complète.
	cs := fake.NewSimpleClientset(node("devzone", strings.TrimPrefix(Image(), "docker.io/")))
	readyPods(cs)
	out := &bytes.Buffer{}
	res, err := start(context.Background(), cs, Options{}, out, func(time.Duration) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Address != "192.168.49.2:"+strconv.Itoa(Defaults.Port) || res.Port != Defaults.Port || res.Node != "devzone" {
		t.Errorf("result = %+v", res)
	}
	dep, err := cs.AppsV1().Deployments(Namespace).Get(context.Background(), Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Image != Image() || c.ImagePullPolicy != corev1.PullNever || c.Ports[0].HostPort != int32(Defaults.Port) {
		t.Errorf("container = %+v", c)
	}
	if dep.Spec.Template.Spec.NodeSelector["kubernetes.io/hostname"] != "devzone" {
		t.Errorf("node selector = %v", dep.Spec.Template.Spec.NodeSelector)
	}
	s, err := cs.CoreV1().Secrets(Namespace).Get(context.Background(), TLSSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ca, _, err := parseCA(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	if !certValid(s.Data[tlsCert], ca, "192.168.49.2", Defaults.CertRenew) || !certValid(s.Data[tlsCert], ca, "127.0.0.1", Defaults.CertRenew) {
		t.Error("certificate does not cover the node and the local forward")
	}
	if !bytes.Equal(res.CA, s.Data[caCert]) {
		t.Error("returned CA differs from the stored one")
	}

	// Une nouvelle exécution garde la CA (déjà distribuée aux nœuds) et refait le certificat si l'adresse change.
	n, _ := cs.CoreV1().Nodes().Get(context.Background(), "devzone", metav1.GetOptions{})
	n.Status.Addresses[0].Address = "192.168.49.3"
	if _, err := cs.CoreV1().Nodes().Update(context.Background(), n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	res2, err := start(context.Background(), cs, Options{}, out, func(time.Duration) {})
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := cs.CoreV1().Secrets(Namespace).Get(context.Background(), TLSSecret, metav1.GetOptions{})
	if !bytes.Equal(s2.Data[caCert], s.Data[caCert]) || !bytes.Equal(res2.CA, res.CA) {
		t.Error("the CA was replaced")
	}
	if !certValid(s2.Data[tlsCert], ca, "192.168.49.3", Defaults.CertRenew) {
		t.Error("certificate not renewed for the new address")
	}
}

func TestDetectAndImportInstructions(t *testing.T) {
	k3s := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	k3s.Status.NodeInfo.KubeletVersion = "v1.33.1+k3s1"
	kind := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "dev-control-plane"}, Spec: corev1.NodeSpec{ProviderID: "kind://docker/dev/dev-control-plane"}}
	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}
	plain.Status.NodeInfo.ContainerRuntimeVersion = "containerd://2.1.0"
	for _, tc := range []struct {
		n    *corev1.Node
		d    Distribution
		want string
	}{
		{k3s, K3s, "k3s ctr -n k8s.io images import zot.tar"},
		{kind, Kind, "kind load image-archive zot.tar --name dev --nodes dev-control-plane"},
		{plain, Containerd, "on node w1: sudo ctr -n k8s.io images import zot.tar"},
	} {
		if got := Detect(tc.n); got != tc.d {
			t.Errorf("%s: %s, want %s", tc.n.Name, got, tc.d)
		}
		if got := ImportInstructions(tc.n); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s", tc.n.Name, got)
		}
	}
}

func TestTheCAIsACertificateAuthority(t *testing.T) {
	_, _, raw, _, err := newCA(Defaults)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(raw)
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil || !c.IsCA {
		t.Fatalf("ca = %v %v", c, err)
	}
}

func TestSettingsAreCheckedAtLoad(t *testing.T) {
	if Defaults.Port == 0 || Defaults.Size == "" || Defaults.ReadyPoll == 0 || Defaults.ClockSkew == 0 {
		t.Fatalf("defaults = %+v", Defaults)
	}
	base := string(settingsFile)
	for _, bad := range []string{
		strings.Replace(base, "port: 5000", "port: 70000", 1),
		strings.Replace(base, "size: 50Gi", "size: lots", 1),
		strings.Replace(base, "readyWait: 3m", "readyWait: soon", 1),
		strings.Replace(base, "certRenew: 720h", "certRenew: 20000h", 1),
		base + "unknown: 1\n",
	} {
		if _, err := parseSettings([]byte(bad)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
	if _, err := start(context.Background(), fake.NewSimpleClientset(), Options{Settings: Settings{Port: 1, Size: "-1Gi"}}, &bytes.Buffer{}, func(time.Duration) {}); err == nil {
		t.Error("negative size accepted")
	}
}
