package bundle

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// ErrImageNotInBundle : l'image demandée n'est pas dans le dossier OCI du paquet.
var ErrImageNotInBundle = errors.New("image not in the bundle")

// ExportImage écrit dans output l'image ref du paquet dir (déballé, vérifié par l'appelant), pour la plateforme
// demandée, en archive « docker save » : le format que chargent minikube image load, kind load image-archive et
// ctr images import, sur un nœud qui ne peut joindre aucun registre.
func ExportImage(dir, ref string, platform v1.Platform, output string) error {
	tag, err := name.ParseReference(ref)
	if err != nil {
		return fmt.Errorf("image %q: %w", ref, err)
	}
	lp, err := layout.FromPath(filepath.Join(dir, ImagesDir))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBundle, err)
	}
	root, err := lp.ImageIndex()
	if err != nil {
		return err
	}
	idx, err := root.IndexManifest()
	if err != nil {
		return err
	}
	want := Canonical(ref)
	for _, d := range idx.Manifests {
		if Canonical(d.Annotations[RefAnnotation]) != want {
			continue
		}
		img, err := pick(root, d, platform)
		if err != nil {
			return fmt.Errorf("image %s: %w", ref, err)
		}
		return tarball.WriteToFile(output, tag, img)
	}
	return fmt.Errorf("%w: %s", ErrImageNotInBundle, ref)
}

// pick : l'image elle-même, ou celle de la plateforme dans un index multi-architecture.
func pick(root v1.ImageIndex, d v1.Descriptor, platform v1.Platform) (v1.Image, error) {
	if !d.MediaType.IsIndex() {
		return root.Image(d.Digest)
	}
	child, err := root.ImageIndex(d.Digest)
	if err != nil {
		return nil, err
	}
	m, err := child.IndexManifest()
	if err != nil {
		return nil, err
	}
	for _, c := range m.Manifests {
		if c.Platform != nil && c.Platform.Satisfies(platform) && c.MediaType.IsImage() {
			return child.Image(c.Digest)
		}
	}
	return nil, fmt.Errorf("no %s variant", platform.String())
}
