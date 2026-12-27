package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

func TestCanonicalCompletesShortReferences(t *testing.T) {
	for in, want := range map[string]string{
		"redis":                          "docker.io/library/redis:latest",
		"traefik:v3.8.1":                 "docker.io/library/traefik:v3.8.1",
		"docker.io/traefik:v3.8.1":       "docker.io/library/traefik:v3.8.1",
		"bitnami/nginx:1":                "docker.io/bitnami/nginx:1",
		"quay.io/argoproj/argocd:v3.6.6": "quay.io/argoproj/argocd:v3.6.6",
		"localhost:5000/app@sha256:abc":  "localhost:5000/app@sha256:abc",
		"registry.local:5000/team/app":   "registry.local:5000/team/app:latest",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestManifestImagesFindsContainersResourcesAndArguments(t *testing.T) {
	manifest := []byte(`apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      initContainers:
        - name: init
          image: busybox:1.37
      containers:
        - name: operator
          image: quay.io/prometheus-operator/prometheus-operator:v0.96.0
          args:
            - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader:v0.96.0
            - --log-level=info
---
apiVersion: monitoring.coreos.com/v1
kind: Prometheus
spec:
  image: quay.io/prometheus/prometheus:v3.17.0
---
kind: ConfigMap
data:
  image: "{{ templated }}"
`)
	got, err := ManifestImages(manifest)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker.io/library/busybox:1.37",
		"quay.io/prometheus-operator/prometheus-config-reloader:v0.96.0",
		"quay.io/prometheus-operator/prometheus-operator:v0.96.0",
		"quay.io/prometheus/prometheus:v3.17.0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("images = %v", got)
	}
}

func TestSelectModulesAddsDependencies(t *testing.T) {
	mods, err := selectModules([]string{"sso"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range mods {
		names = append(names, m.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"cert-manager", "cloudnative-pg", "sso", "traefik", "zitadel"}) {
		t.Errorf("modules = %v", names)
	}
	if _, err := selectModules([]string{"evil"}); !errors.Is(err, ErrUnknownModule) {
		t.Errorf("err = %v", err)
	}
}

type fakeCharts struct{ fetched []string }

func (f *fakeCharts) Fetch(_ context.Context, _, name, version string) ([]byte, string, error) {
	f.fetched = append(f.fetched, name+"@"+version)
	return []byte("chart " + name), "digest-" + name, nil
}

func (f *fakeCharts) FetchRelease(_ context.Context, url string) ([]byte, string, error) {
	f.fetched = append(f.fetched, url)
	name := strings.TrimSuffix(url[strings.LastIndex(url, "/")+1:], ".tgz")
	name = name[:strings.LastIndex(name, "-")]
	return []byte("chart " + name), "digest-" + name, nil
}

type fakeRenderer struct{}

func (fakeRenderer) Images(archive []byte, values map[string]any, release, _ string) ([]string, error) {
	img := "example.org/" + strings.TrimPrefix(string(archive), "chart ") + ":1"
	if mirrored(values) {
		img = Mirror(MirrorPlaceholder, img)
	}
	return []string{img}, nil
}

// mirrored : les valeurs contiennent celles de mirror.yaml (registre fictif).
func mirrored(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for _, x := range t {
			if mirrored(x) {
				return true
			}
		}
	case string:
		return strings.HasPrefix(t, MirrorPlaceholder)
	}
	return false
}

type fakeStore struct{ copied []string }

func (f *fakeStore) Copy(_ context.Context, ref string) error {
	f.copied = append(f.copied, ref)
	return nil
}

func TestPlanListsChartsOperandsAndPlatformImages(t *testing.T) {
	charts := &fakeCharts{}
	m, files, err := Plan(context.Background(), Options{Modules: []string{"zitadel", "devzone-org-operator"}, AgentVersion: "v1.2.3"}, charts, fakeRenderer{})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Skipped) != 0 {
		t.Errorf("skipped = %v", m.Skipped)
	}
	if len(files) != 4 || len(m.Charts) != 4 {
		t.Errorf("charts %v files %d", m.Charts, len(files))
	}
	// L'opérateur (source git) vient du chart joint à sa release, à la version épinglée sans « v ».
	var version, url string
	for _, mod := range bootstrap.Catalog() {
		if mod.Name == "devzone-org-operator" {
			_, version, url, _ = mod.ReleaseChart()
		}
	}
	var found bool
	for _, c := range m.Charts {
		if c.Module == "devzone-org-operator" {
			found = c.Name == "devzone-org-operator" && c.Version == version && c.Repo == url &&
				c.File == "devzone-org-operator-"+version+".tgz" && !strings.HasPrefix(version, "v")
		}
	}
	if !found || !slices.Contains(charts.fetched, url) {
		t.Errorf("operator chart = %v (fetched %v)", m.Charts, charts.fetched)
	}
	if !strings.HasPrefix(url, "https://github.com/SimBienvenueHoulBoumi/devzone-org-operator/releases/download/v") {
		t.Errorf("release url = %s", url)
	}
	for _, want := range []string{
		"example.org/zitadel:1",
		bootstrap.PinnedImage("postgresql"),
		bootstrap.PinnedImage("zot"),
		"ghcr.io/simbienvenuehoulboumi/devzone-agent/agent:v1.2.3",
		"quay.io/argoproj/argocd:" + strings.TrimPrefix(argoTag(t), ":"),
	} {
		if !slices.Contains(m.Images, want) {
			t.Errorf("missing %s in %v", want, m.Images)
		}
	}
	if _, _, err := Plan(context.Background(), Options{AgentVersion: "dev"}, charts, fakeRenderer{}); err == nil {
		t.Error("development agent version accepted")
	}
}

func argoTag(t *testing.T) string {
	imgs, err := ManifestImages(bootstrap.ArgoCDManifest())
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range imgs {
		if strings.HasPrefix(i, "quay.io/argoproj/argocd") {
			return i[strings.LastIndex(i, ":"):]
		}
	}
	t.Fatal("no argocd image")
	return ""
}

func TestCreateWritesChartsManifestAndSums(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{}
	os.MkdirAll(filepath.Join(dir, ImagesDir, "blobs", "sha256"), 0o755)
	os.WriteFile(filepath.Join(dir, ImagesDir, "blobs", "sha256", "abc"), []byte("blob"), 0o644)
	os.WriteFile(filepath.Join(dir, ImagesDir, "index.json"), []byte("{}"), 0o644)
	m, err := Create(context.Background(), dir, Options{Modules: []string{"traefik"}, AgentVersion: "v1.2.3"}, &fakeCharts{}, fakeRenderer{}, store, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.copied, m.Images) {
		t.Errorf("copied %v, manifest %v", store.copied, m.Images)
	}
	sums, _ := os.ReadFile(filepath.Join(dir, SumsFile))
	for _, f := range []string{"bundle.json", "charts/traefik-" + m.Charts[0].Version + ".tgz", "images/index.json"} {
		if !strings.Contains(string(sums), "  "+f+"\n") {
			t.Errorf("%s not summed:\n%s", f, sums)
		}
	}
	if strings.Contains(string(sums), "blobs/") {
		t.Error("blobs summed although named by their digest")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ManifestFile))
	sum := sha256.Sum256(raw)
	if !strings.Contains(string(sums), hex.EncodeToString(sum[:])+"  bundle.json") {
		t.Error("wrong bundle.json sum")
	}
}

func TestArchiveKeepsTheTree(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "charts"), 0o755)
	os.WriteFile(filepath.Join(dir, "charts", "a.tgz"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(dir, "bundle.json"), []byte("{}"), 0o644)
	out := filepath.Join(t.TempDir(), "b.tar")
	if err := Archive(dir, out); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(out)
	defer f.Close()
	tr := tar.NewReader(f)
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{"bundle.json", "charts", "charts/a.tgz"}) {
		t.Errorf("entries = %v", names)
	}
}

func TestHTTPChartsChecksTheDigest(t *testing.T) {
	chart := []byte("archive")
	sum := sha256.Sum256(chart)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/charts/index.yaml":
			io.WriteString(w, "entries:\n  good:\n    - version: 1.0.0\n      urls: [good-1.0.0.tgz]\n      digest: "+digest+
				"\n  bad:\n    - version: 1.0.0\n      urls: [good-1.0.0.tgz]\n      digest: 00\n  nodigest:\n    - version: 1.0.0\n      urls: [good-1.0.0.tgz]\n")
		case "/charts/good-1.0.0.tgz":
			w.Write(chart)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	h := HTTPCharts{Client: srv.Client()}
	got, d, err := h.Fetch(context.Background(), srv.URL+"/charts", "good", "v1.0.0")
	if err != nil || !bytes.Equal(got, chart) || d != digest {
		t.Fatalf("good: %v %q", err, d)
	}
	for _, name := range []string{"bad", "nodigest", "absent"} {
		if _, _, err := h.Fetch(context.Background(), srv.URL+"/charts", name, "1.0.0"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, _, err := h.Fetch(context.Background(), "oci://registry/charts", "good", "1.0.0"); err == nil {
		t.Error("oci accepted")
	}
}

func TestHTTPChartsChecksTheReleaseChecksum(t *testing.T) {
	chart := []byte("archive")
	sum := sha256.Sum256(chart)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.tgz", "/bad.tgz", "/nosum.tgz":
			w.Write(chart)
		case "/good.tgz.sha256":
			io.WriteString(w, digest+"  good.tgz\n")
		case "/bad.tgz.sha256":
			io.WriteString(w, strings.Repeat("0", 64)+"  bad.tgz\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	h := HTTPCharts{Client: srv.Client()}
	got, d, err := h.FetchRelease(context.Background(), srv.URL+"/good.tgz")
	if err != nil || !bytes.Equal(got, chart) || d != digest {
		t.Fatalf("good: %v %q", err, d)
	}
	for _, name := range []string{"bad", "nosum"} {
		if _, _, err := h.FetchRelease(context.Background(), srv.URL+"/"+name+".tgz"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestHelmRendererFindsImagesAndSkipsTests(t *testing.T) {
	archive := tgz(t, map[string]string{
		"demo/Chart.yaml":                    "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"demo/values.yaml":                   "image: example.org/demo:1\nextra: false\n",
		"demo/templates/deploy.yaml":         "kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: c\n          image: {{ .Values.image }}\n",
		"demo/templates/extra.yaml":          "{{ if .Values.extra }}kind: Pod\nspec:\n  containers:\n    - image: example.org/extra:1\n{{ end }}\n",
		"demo/templates/tests/test-pod.yaml": "kind: Pod\nspec:\n  containers:\n    - image: example.org/test:1\n",
	})
	got, err := HelmRenderer{}.Images(archive, map[string]any{"extra": true}, "devzone-demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"example.org/demo:1", "example.org/extra:1"}) {
		t.Errorf("images = %v", got)
	}
}

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestLayoutKeepsTheChosenPlatformsWhateverTheVariant(t *testing.T) {
	l := &Layout{}
	var err error
	if l.Platforms, err = ParsePlatforms("linux/arm64, linux/amd64"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		p    *v1.Platform
		want bool
	}{
		{&v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, true},
		{&v1.Platform{OS: "linux", Architecture: "amd64"}, true},
		{&v1.Platform{OS: "linux", Architecture: "s390x"}, false},
		{&v1.Platform{OS: "unknown", Architecture: "unknown"}, false},
		{nil, false},
	} {
		if got := l.wanted(v1.Descriptor{Platform: c.p}); got != c.want {
			t.Errorf("%v: %v", c.p, got)
		}
	}
	l.Platforms, _ = ParsePlatforms("linux/arm/v7")
	if l.wanted(v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm", Variant: "v6"}}) {
		t.Error("variant ignored although given")
	}
	if _, err := ParsePlatforms("arm64"); err == nil {
		t.Error("platform without os accepted")
	}
}
