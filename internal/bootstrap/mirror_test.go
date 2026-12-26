package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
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

func TestRunRefusesAGitModuleFromTheRegistry(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	if err := in.SetRegistry(testRegistry); err != nil {
		t.Fatal(err)
	}
	m, _ := lookup("devzone-org-operator")
	if err := in.Run(context.Background(), Request{Modules: []Module{m}}); err == nil || !strings.Contains(err.Error(), "git source") {
		t.Errorf("err = %v", err)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied before refusing: %v", rec.applied)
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
	in.sleep = func(time.Duration) {}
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
