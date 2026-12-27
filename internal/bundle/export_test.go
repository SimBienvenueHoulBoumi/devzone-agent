package bundle

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestExportImageWritesTheRequestedPlatform(t *testing.T) {
	dir := fixture(t)
	amd, _ := random.Image(128, 1)
	arm, _ := random.Image(128, 1)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	l, err := NewLayout(filepath.Join(dir, ImagesDir))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.path.AppendIndex(idx, layoutRef("ghcr.io/project-zot/zot:v2")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "zot.tar")
	if err := ExportImage(dir, "ghcr.io/project-zot/zot:v2", v1.Platform{OS: "linux", Architecture: "arm64"}, out); err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag("ghcr.io/project-zot/zot:v2")
	got, err := tarball.ImageFromPath(out, &tag)
	if err != nil {
		t.Fatal(err)
	}
	gd, _ := got.Digest()
	wd, _ := arm.Digest()
	if gd != wd {
		t.Errorf("exported %s, want the arm64 image %s", gd, wd)
	}
	// Image seule (pas d'index) : écrite telle quelle, quelle que soit la plateforme.
	if err := ExportImage(dir, "example.org/app:1", v1.Platform{OS: "linux", Architecture: "amd64"}, out); err != nil {
		t.Errorf("single image: %v", err)
	}
	if err := ExportImage(dir, "ghcr.io/project-zot/zot:v2", v1.Platform{OS: "linux", Architecture: "s390x"}, out); err == nil {
		t.Error("missing platform accepted")
	}
	if err := ExportImage(dir, "example.org/absent:1", v1.Platform{OS: "linux", Architecture: "amd64"}, out); !errors.Is(err, ErrImageNotInBundle) {
		t.Errorf("absent image: %v", err)
	}
}
