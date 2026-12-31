package bundle

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// fixture : paquet déballé avec une image seule, un index et un chart.
func fixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	l, err := NewLayout(filepath.Join(dir, ImagesDir))
	if err != nil {
		t.Fatal(err)
	}
	img, _ := random.Image(256, 1)
	idx, _ := random.Index(256, 1, 2)
	if err := l.path.AppendImage(img, layoutRef("example.org/app:1")); err != nil {
		t.Fatal(err)
	}
	if err := l.path.AppendIndex(idx, layoutRef("quay.io/team/multi:2")); err != nil {
		t.Fatal(err)
	}
	chart := tgz(t, map[string]string{"demo/Chart.yaml": "apiVersion: v2\nname: demo\nversion: 0.1.0\n"})
	os.MkdirAll(filepath.Join(dir, ChartsDir), 0o755)
	os.WriteFile(filepath.Join(dir, ChartsDir, "demo-0.1.0.tgz"), chart, 0o644)
	m := Manifest{AgentVersion: "v1.0.0", Images: []string{"example.org/app:1", "quay.io/team/multi:2"},
		Charts: []Chart{{Module: "demo", Name: "demo", Version: "0.1.0", File: "demo-0.1.0.tgz"}}}
	raw, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(dir, ManifestFile), raw, 0o644)
	if err := WriteSums(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPushSendsImagesAndChartsToARealRegistry(t *testing.T) {
	// The sign-in helpers of the machine that runs the tests are not part of it.
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	reg := u.Host + "/devzone"
	p, err := NewRegistryPusher(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	dir := fixture(t)
	if _, err := Push(context.Background(), dir, reg, p, io.Discard); err != nil {
		t.Fatalf("Push: %v", err)
	}
	for _, ref := range []string{reg + "/example.org/app:1", reg + "/quay.io/team/multi:2", reg + "/charts/demo:0.1.0"} {
		r, _ := name.ParseReference(ref, name.Insecure)
		if _, err := remote.Head(r); err != nil {
			t.Errorf("%s not in the registry: %v", ref, err)
		}
	}
	r, _ := name.ParseReference(reg+"/charts/demo:0.1.0", name.Insecure)
	desc, err := remote.Get(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(desc.Manifest), "application/vnd.cncf.helm.config.v1+json") {
		t.Errorf("chart is not an OCI Helm chart: %s", desc.Manifest)
	}
}

func TestVerifyRefusesAModifiedOrIncompleteBundle(t *testing.T) {
	dir := fixture(t)
	if _, err := Verify(dir); err != nil {
		t.Fatalf("intact bundle refused: %v", err)
	}
	os.WriteFile(filepath.Join(dir, ChartsDir, "demo-0.1.0.tgz"), []byte("evil"), 0o644)
	if _, err := Verify(dir); !errors.Is(err, ErrInvalidBundle) {
		t.Errorf("modified chart accepted: %v", err)
	}
	dir = fixture(t)
	sums, _ := os.ReadFile(filepath.Join(dir, SumsFile))
	var kept []string
	for _, l := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
		if !strings.HasSuffix(l, "demo-0.1.0.tgz") {
			kept = append(kept, l)
		}
	}
	os.WriteFile(filepath.Join(dir, SumsFile), []byte(strings.Join(kept, "\n")+"\n"), 0o644)
	if _, err := Verify(dir); !errors.Is(err, ErrInvalidBundle) {
		t.Errorf("chart outside SHA256SUMS accepted: %v", err)
	}
}

func TestPushRefusesAnImageMissingFromTheLayout(t *testing.T) {
	dir := fixture(t)
	var m Manifest
	raw, _ := os.ReadFile(filepath.Join(dir, ManifestFile))
	json.Unmarshal(raw, &m)
	m.Images = append(m.Images, "example.org/absent:1")
	raw, _ = json.Marshal(m)
	os.WriteFile(filepath.Join(dir, ManifestFile), raw, 0o644)
	WriteSums(dir)
	if _, err := Push(context.Background(), dir, "registry.example.org/devzone", nopPusher{}, io.Discard); !errors.Is(err, ErrInvalidBundle) {
		t.Errorf("err = %v", err)
	}
}

func TestExtractRefusesUnsafeEntries(t *testing.T) {
	for _, h := range []*tar.Header{
		{Name: "../evil", Typeflag: tar.TypeReg},
		{Name: "/etc/evil", Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
	} {
		archive := filepath.Join(t.TempDir(), "b.tar")
		f, _ := os.Create(archive)
		tw := tar.NewWriter(f)
		tw.WriteHeader(h)
		tw.Close()
		f.Close()
		if err := Extract(archive, t.TempDir()); !errors.Is(err, ErrInvalidBundle) {
			t.Errorf("%s accepted: %v", h.Name, err)
		}
	}
	dir := fixture(t)
	archive := filepath.Join(t.TempDir(), "b.tar")
	if err := Archive(dir, archive); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := Extract(archive, out); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(out); err != nil {
		t.Errorf("round trip: %v", err)
	}
}

func TestValidateRegistryAndMirror(t *testing.T) {
	for _, ok := range []string{"registry.corp:5000/devzone", "harbor.example.org/devzone/mirror", "localhost:5000"} {
		if err := ValidateRegistry(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "https://registry.corp", "Registry.corp", "registry.corp/a b", "registry.corp/../x"} {
		if err := ValidateRegistry(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got := Mirror("registry.corp/devzone", "traefik:v3"); got != "registry.corp/devzone/docker.io/library/traefik:v3" {
		t.Errorf("Mirror = %s", got)
	}
}

type nopPusher struct{}

func (nopPusher) PushIndex(context.Context, string, v1.ImageIndex) error { return nil }
func (nopPusher) PushImage(context.Context, string, v1.Image) error      { return nil }
func (nopPusher) PushChart(context.Context, string, []byte) error        { return nil }

func layoutRef(ref string) layout.Option {
	return layout.WithAnnotations(map[string]string{RefAnnotation: ref})
}
