package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/registry"
)

// registryRe : hôte[:port] en minuscules suivi d'un chemin facultatif (projet Harbor, groupe GitLab…).
var registryRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)

// ErrInvalidBundle : paquet incomplet, modifié ou malformé.
var ErrInvalidBundle = errors.New("invalid bundle")

// ValidateRegistry refuse un registre hors du gabarit hôte[:port]/chemin.
func ValidateRegistry(reg string) error {
	if len(reg) > 255 || !registryRe.MatchString(reg) {
		return fmt.Errorf("registry %q: want host[:port]/path in lowercase", reg)
	}
	return nil
}

// Mirror : nom d'une image du paquet dans le registre de l'organisation, hôte d'origine gardé (pas de collision).
func Mirror(registry, ref string) string {
	return registry + "/" + Canonical(ref)
}

// ChartRef : nom OCI d'un chart du paquet dans le registre de l'organisation.
func ChartRef(registry, chart, version string) string {
	return registry + "/charts/" + chart + ":" + version
}

// Pusher envoie images et charts vers le registre.
type Pusher interface {
	PushIndex(ctx context.Context, dst string, idx v1.ImageIndex) error
	PushImage(ctx context.Context, dst string, img v1.Image) error
	PushChart(ctx context.Context, dst string, archive []byte) error
}

// Verify contrôle SHA256SUMS : chaque ligne juste, bundle.json et chaque chart couverts.
func Verify(dir string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, SumsFile))
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrInvalidBundle, err)
	}
	covered := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		sum, file, ok := strings.Cut(sc.Text(), "  ")
		if !ok || len(sum) != 64 || !safePath(file) {
			return Manifest{}, fmt.Errorf("%w: malformed line %q", ErrInvalidBundle, sc.Text())
		}
		got, err := fileSum(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			return Manifest{}, fmt.Errorf("%w: %v", ErrInvalidBundle, err)
		}
		if got != sum {
			return Manifest{}, fmt.Errorf("%w: %s modified", ErrInvalidBundle, file)
		}
		covered[file] = true
	}
	var m Manifest
	mraw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil || json.Unmarshal(mraw, &m) != nil {
		return Manifest{}, fmt.Errorf("%w: unreadable %s", ErrInvalidBundle, ManifestFile)
	}
	need := []string{ManifestFile, ImagesDir + "/index.json"}
	for _, c := range m.Charts {
		if !safePath(c.File) || strings.Contains(c.File, "/") {
			return Manifest{}, fmt.Errorf("%w: chart file %q", ErrInvalidBundle, c.File)
		}
		need = append(need, ChartsDir+"/"+c.File)
	}
	for _, f := range need {
		if !covered[f] {
			return Manifest{}, fmt.Errorf("%w: %s not covered by %s", ErrInvalidBundle, f, SumsFile)
		}
	}
	return m, nil
}

func safePath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") && path.Clean(p) == p && !strings.HasPrefix(p, "../") && p != ".."
}

// Extract déballe l'archive dans dst ; refuse les chemins absolus, .. et tout ce qui n'est ni fichier ni dossier.
func Extract(archive, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidBundle, err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !safePath(name) {
			return fmt.Errorf("%w: entry %q", ErrInvalidBundle, h.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: entry %q is not a file", ErrInvalidBundle, h.Name)
		}
	}
}

// Push vérifie le paquet déballé dans dir puis envoie ses images et ses charts vers registry.
func Push(ctx context.Context, dir, registry string, p Pusher, out io.Writer) (Manifest, error) {
	if err := ValidateRegistry(registry); err != nil {
		return Manifest{}, err
	}
	m, err := Verify(dir)
	if err != nil {
		return Manifest{}, err
	}
	lp, err := layout.FromPath(filepath.Join(dir, ImagesDir))
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrInvalidBundle, err)
	}
	root, err := lp.ImageIndex()
	if err != nil {
		return Manifest{}, err
	}
	idx, err := root.IndexManifest()
	if err != nil {
		return Manifest{}, err
	}
	found := map[string]bool{}
	for i, d := range idx.Manifests {
		ref := d.Annotations[RefAnnotation]
		if ref == "" {
			continue
		}
		dst := Mirror(registry, ref)
		fmt.Fprintf(out, "… [%d/%d] %s\n", i+1, len(idx.Manifests), dst)
		if d.MediaType.IsIndex() {
			child, err := root.ImageIndex(d.Digest)
			if err == nil {
				err = p.PushIndex(ctx, dst, child)
			}
			if err != nil {
				return Manifest{}, fmt.Errorf("image %s: %w", ref, err)
			}
		} else {
			img, err := root.Image(d.Digest)
			if err == nil {
				err = p.PushImage(ctx, dst, img)
			}
			if err != nil {
				return Manifest{}, fmt.Errorf("image %s: %w", ref, err)
			}
		}
		found[Canonical(ref)] = true
	}
	for _, ref := range m.Images {
		if !found[ref] {
			return Manifest{}, fmt.Errorf("%w: image %s missing from the OCI layout", ErrInvalidBundle, ref)
		}
	}
	for _, c := range m.Charts {
		data, err := os.ReadFile(filepath.Join(dir, ChartsDir, c.File))
		if err != nil {
			return Manifest{}, err
		}
		dst := ChartRef(registry, c.Name, c.Version)
		fmt.Fprintf(out, "… chart %s\n", dst)
		if err := p.PushChart(ctx, dst, data); err != nil {
			return Manifest{}, fmt.Errorf("chart %s: %w", c.Name, err)
		}
	}
	return m, nil
}

// RegistryPusher envoie vers un vrai registre avec les identifiants de docker login (aides comprises).
type RegistryPusher struct {
	transport http.RoundTripper
	plainHTTP bool
	helm      *registry.Client
}

// NewRegistryPusher : ca (PEM, facultatif) s'ajoute aux racines système ; plainHTTP pour un registre sans TLS.
func NewRegistryPusher(ca []byte, plainHTTP bool) (*RegistryPusher, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if len(ca) > 0 && !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("certificate authority: no PEM certificate")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	opts := []registry.ClientOption{registry.ClientOptHTTPClient(&http.Client{Transport: tr})}
	if plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	hc, err := registry.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &RegistryPusher{transport: tr, plainHTTP: plainHTTP, helm: hc}, nil
}

func (r *RegistryPusher) ref(dst string) (name.Reference, error) {
	if r.plainHTTP {
		return name.ParseReference(dst, name.Insecure)
	}
	return name.ParseReference(dst)
}

func (r *RegistryPusher) remote(ctx context.Context) []remote.Option {
	return []remote.Option{remote.WithContext(ctx), remote.WithTransport(r.transport), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
}

// PushIndex envoie l'index et toutes ses images.
func (r *RegistryPusher) PushIndex(ctx context.Context, dst string, idx v1.ImageIndex) error {
	ref, err := r.ref(dst)
	if err != nil {
		return err
	}
	return remote.WriteIndex(ref, idx, r.remote(ctx)...)
}

// PushImage envoie une image seule.
func (r *RegistryPusher) PushImage(ctx context.Context, dst string, img v1.Image) error {
	ref, err := r.ref(dst)
	if err != nil {
		return err
	}
	return remote.Write(ref, img, r.remote(ctx)...)
}

// PushChart envoie le chart en artefact OCI Helm ; le tag doit être sa version (mode strict de Helm).
func (r *RegistryPusher) PushChart(_ context.Context, dst string, archive []byte) error {
	ch, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	if !strings.HasSuffix(dst, ":"+ch.Metadata.Version) {
		return fmt.Errorf("chart version %s does not match %s", ch.Metadata.Version, dst)
	}
	_, err = r.helm.Push(archive, dst, registry.PushOptStrictMode(true))
	return err
}
