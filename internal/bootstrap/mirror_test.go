package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const testRegistry = "registry.corp:5000/devzone"

func TestMirrorYAMLCoversEveryChartModuleAtItsPinnedVersion(t *testing.T) {
	for _, m := range Catalog() {
		if m.Chart == "" {
			continue
		}
		values, err := MirrorValues(m, testRegistry)
		if err != nil {
			t.Errorf("%s: %v", m.Name, err)
			continue
		}
		if m.Name == "postgresql" {
			// Its only image is the one of the operator, rewritten by Request.Image.
			raw, _ := json.Marshal(ModuleValues(m, Request{Registry: testRegistry}))
			if !strings.Contains(string(raw), `"imageName":"`+testRegistry+`/ghcr.io/`) {
				t.Errorf("postgresql: public image: %s", raw)
			}
			continue
		}
		raw, _ := json.Marshal(values)
		if strings.Contains(string(raw), MirrorPlaceholder) || !strings.Contains(string(raw), testRegistry+"/") {
			t.Errorf("%s: placeholder not replaced: %s", m.Name, raw)
		}
	}
}

func TestApplicationInstallsTheChartFromTheRegistry(t *testing.T) {
	m, _ := lookup("traefik")
	app := Application(m, Request{Registry: testRegistry})
	src, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	if src["repoURL"] != testRegistry+"/charts" || src["chart"] != "traefik" || src["targetRevision"] != m.Version {
		t.Errorf("source = %v", src)
	}
	reg, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "valuesObject", "image", "registry")
	class, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "valuesObject", "ingressClass", "name")
	if reg != testRegistry+"/docker.io" || class != IngressClass {
		t.Errorf("image registry %q, module values kept: %q", reg, class)
	}
	public := Application(m, Request{})
	if u, _, _ := unstructured.NestedString(public.Object, "spec", "source", "repoURL"); u != m.RepoURL {
		t.Errorf("public source = %q", u)
	}
}

func TestRequestImageUsesTheRegistryCopy(t *testing.T) {
	if got := (Request{Registry: testRegistry}).Image("ghcr.io/cloudnative-pg/postgresql:19"); got != testRegistry+"/ghcr.io/cloudnative-pg/postgresql:19" {
		t.Errorf("Image = %s", got)
	}
	if got := (Request{}).Image("redis:8"); got != "redis:8" {
		t.Errorf("public Image = %s", got)
	}
}

func TestTheRegistryNeverComesFromASignedInstruction(t *testing.T) {
	if _, err := ParseRequest("modules=traefik;registry=evil.example.org/x"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("err = %v", err)
	}
	in := NewInstaller(&recorder{})
	for _, bad := range []string{"https://registry.corp", "Registry.corp", "registry.corp/../x"} {
		if err := in.SetRegistry(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRunRefusesAGitModuleWithoutReleaseChartFromTheRegistry(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	if err := in.SetRegistry(testRegistry); err != nil {
		t.Fatal(err)
	}
	m, _ := lookup("devzone-org-operator")
	m.releaseChart = ""
	if err := in.Run(context.Background(), Request{Modules: []Module{m}}); err == nil || !strings.Contains(err.Error(), "git source") {
		t.Errorf("err = %v", err)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied before refusing: %v", rec.applied)
	}
}

// Pourquoi : hors ligne, l'opérateur vient de son chart de release poussé dans le registre, image comprise.
func TestApplicationInstallsTheOperatorChartFromTheRegistry(t *testing.T) {
	m, _ := lookup("devzone-org-operator")
	app := Application(m, Request{Domain: "example.org", Registry: testRegistry})
	src, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	_, version, _, _ := m.ReleaseChart()
	if src["repoURL"] != ChartRepository(testRegistry) || src["chart"] != "devzone-org-operator" || src["targetRevision"] != version {
		t.Fatalf("source = %v", src)
	}
	if _, ok := src["path"]; ok {
		t.Errorf("git path kept: %v", src)
	}
	values, _, _ := unstructured.NestedMap(src, "helm", "valuesObject")
	if values["image"] != MirrorImage(testRegistry, operatorImage+":"+m.Version) || values["zitadelHost"] != "zitadel.example.org" {
		t.Errorf("values = %v", values)
	}
	// Sans registre : manifestes kustomize du dépôt git, comme avant.
	src, _, _ = unstructured.NestedMap(Application(m, Request{Domain: "example.org"}).Object, "spec", "source")
	if src["path"] != "config/default" || src["repoURL"] != operatorRepo {
		t.Errorf("online source = %v", src)
	}
}

// capture : recorder qui garde aussi les objets appliqués.
type capture struct {
	*recorder
	mu   sync.Mutex
	objs []*unstructured.Unstructured
}

func (c *capture) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	c.mu.Lock()
	c.objs = append(c.objs, obj.DeepCopy())
	c.mu.Unlock()
	return c.recorder.Apply(ctx, obj)
}

func TestInstallArgoCDFromTheRegistry(t *testing.T) {
	c := &capture{recorder: &recorder{}}
	in := NewInstaller(c)
	simulateClock(in)
	if err := in.SetRegistry(testRegistry); err != nil {
		t.Fatal(err)
	}
	if err := in.InstallArgoCD(context.Background()); err != nil {
		t.Fatal(err)
	}
	images, secret := 0, false
	for _, o := range c.objs {
		for _, key := range []string{"initContainers", "containers"} {
			list, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", key)
			for _, x := range list {
				img, _ := x.(map[string]any)["image"].(string)
				if !strings.HasPrefix(img, testRegistry+"/") {
					t.Errorf("%s %s: image %s not from the registry", o.GetKind(), o.GetName(), img)
				}
				images++
			}
		}
		if o.GetKind() == "Secret" && o.GetName() == "devzone-registry-charts" {
			data, _, _ := unstructured.NestedStringMap(o.Object, "stringData")
			secret = data["url"] == testRegistry+"/charts" && data["enableOCI"] == "true" && data["type"] == "helm"
		}
	}
	if images == 0 || !secret {
		t.Errorf("images %d, chart repository secret %v", images, secret)
	}
}

// selfSigned : certificat PEM autosigné pour les adresses ips (CA et certificat du registre à la fois).
func selfSigned(t *testing.T, ips ...string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	for _, ip := range ips {
		tpl.IPAddresses = append(tpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// Pourquoi : le registre démarré dans le cluster a sa propre CA ; Argo CD doit la reconnaître pour lire ses charts,
// et seulement pour l'hôte que couvre son certificat.
func TestInstallArgoCDTrustsTheInClusterRegistry(t *testing.T) {
	trusted := func(registry, cert string) map[string]any {
		t.Helper()
		c := &capture{recorder: &recorder{}}
		c.recorder.secrets = map[string]map[string]string{
			RegistryNamespace + "/" + RegistryTLSSecret: {"ca.crt": "CA PEM", "tls.crt": cert},
		}
		in := NewInstaller(c)
		simulateClock(in)
		if err := in.SetRegistry(registry); err != nil {
			t.Fatal(err)
		}
		if err := in.InstallArgoCD(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, o := range c.objs {
			if o.GetKind() == "ConfigMap" && o.GetName() == "argocd-tls-certs-cm" {
				data, _, _ := unstructured.NestedMap(o.Object, "data")
				return data
			}
		}
		t.Fatal("argocd-tls-certs-cm not applied")
		return nil
	}
	cert := selfSigned(t, "192.168.49.2")
	if data := trusted("192.168.49.2:5000", cert); data["192.168.49.2"] != "CA PEM" {
		t.Errorf("in-cluster registry: data = %v", data)
	}
	if data := trusted("registry.corp:5000/devzone", cert); len(data) != 0 {
		t.Errorf("organization registry: data = %v", data)
	}
}
