package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bundle"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/registry"
)

// zotBundle : paquet déballé qui ne contient que l'image de zot.
func zotBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	lp, err := layout.Write(filepath.Join(dir, bundle.ImagesDir), empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	img, _ := random.Image(128, 1)
	ref := bootstrap.Canonical(registry.Image())
	if err := lp.AppendImage(img, layout.WithAnnotations(map[string]string{bundle.RefAnnotation: ref})); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bundle.Manifest{AgentVersion: "v1.0.0", Images: []string{ref}})
	os.WriteFile(filepath.Join(dir, bundle.ManifestFile), raw, 0o644)
	if err := bundle.WriteSums(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func withRegistry(t *testing.T, start func(context.Context, kubernetes.Interface, registry.Options, io.Writer) (registry.Result, error)) (*recordPusher, *[]byte) {
	t.Helper()
	p := &recordPusher{}
	var ca []byte
	prevCluster, prevStart, prevForward, prevPusher := registryCluster, startRegistry, forwardRegistry, newPusher
	registryCluster = func(string, string) (kubernetes.Interface, *rest.Config, error) {
		return fake.NewSimpleClientset(), &rest.Config{}, nil
	}
	startRegistry = start
	forwardRegistry = func(context.Context, *rest.Config, int) (string, func(), error) {
		return "127.0.0.1:40000", func() {}, nil
	}
	newPusher = func(c []byte, plain bool) (bundle.Pusher, error) {
		if plain {
			t.Error("plain HTTP towards the registry")
		}
		ca = c
		return p, nil
	}
	t.Cleanup(func() {
		registryCluster, startRegistry, forwardRegistry, newPusher = prevCluster, prevStart, prevForward, prevPusher
	})
	return p, &ca
}

func TestRegistryStartPushesTheBundleAndWritesTheCA(t *testing.T) {
	p, ca := withRegistry(t, func(_ context.Context, _ kubernetes.Interface, o registry.Options, _ io.Writer) (registry.Result, error) {
		if o.Node != "n1" || o.Settings.Port != 5443 || o.Settings.Size != registry.Defaults.Size {
			t.Errorf("options = %+v", o)
		}
		return registry.Result{Address: "192.168.49.2:5000", Node: "n1", CA: []byte("CA PEM")}, nil
	})
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	var out strings.Builder
	args := []string{"registry", "start", "--bundle", zotBundle(t), "--node", "n1", "--port", "5443", "--ca-output", caFile}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(caFile); string(got) != "CA PEM" || string(*ca) != "CA PEM" {
		t.Errorf("CA file %q, pusher CA %q", got, *ca)
	}
	want := bootstrap.MirrorImage("127.0.0.1:40000", registry.Image())
	if len(p.refs) != 1 || p.refs[0] != want {
		t.Errorf("pushed %v, want %s", p.refs, want)
	}
	for _, s := range []string{"--registry 192.168.49.2:5000", "/etc/containerd/certs.d/192.168.49.2:5000/hosts.toml"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q: %s", s, out.String())
		}
	}
}

func TestRegistryStartStopsWhenTheImageIsNotOnTheNode(t *testing.T) {
	p, _ := withRegistry(t, func(context.Context, kubernetes.Interface, registry.Options, io.Writer) (registry.Result, error) {
		return registry.Result{}, registry.ErrImageMissing
	})
	src := zotBundle(t)
	err := run(context.Background(), []string{"registry", "start", "--bundle", src, "--ca-output", filepath.Join(t.TempDir(), "ca")}, nil, io.Discard, nil)
	if !errors.Is(err, registry.ErrImageMissing) || !strings.Contains(err.Error(), src) {
		t.Errorf("err = %v", err)
	}
	if len(p.refs) != 0 {
		t.Errorf("pushed without a registry: %v", p.refs)
	}
	if err := run(context.Background(), []string{"registry", "start"}, nil, io.Discard, nil); err == nil {
		t.Error("missing --bundle accepted")
	}
	if err := run(context.Background(), []string{"registry", "start", "--bundle", src, "--port", "0"}, nil, io.Discard, nil); err == nil {
		t.Error("port 0 accepted")
	}
}

func TestBundleExportImageWritesADockerArchive(t *testing.T) {
	src := zotBundle(t)
	output := filepath.Join(t.TempDir(), "zot.tar")
	var out strings.Builder
	args := []string{"bundle", "export-image", "--bundle", src, "--image", registry.Image(), "--output", output}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(output); err != nil || info.Size() == 0 {
		t.Fatalf("archive: %v", err)
	}
	for _, bad := range [][]string{
		{"bundle", "export-image", "--bundle", src, "--output", output},
		{"bundle", "export-image", "--bundle", src, "--image", registry.Image(), "--output", output, "--platform", "amd64"},
		{"bundle", "export-image", "--bundle", src, "--image", "example.org/absent:1", "--output", output},
	} {
		if err := run(context.Background(), bad, nil, io.Discard, nil); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
