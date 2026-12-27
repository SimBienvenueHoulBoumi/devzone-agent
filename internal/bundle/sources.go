package bundle

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/engine"
	"sigs.k8s.io/yaml"
)

// maxChartBytes et maxIndexBytes bornent les téléchargements (l'index de certains dépôts dépasse 20 Mio).
const (
	maxChartBytes = 64 << 20
	maxIndexBytes = 128 << 20
)

// HTTPCharts télécharge les charts des dépôts Helm classiques (index.yaml) et vérifie leur sha256.
type HTTPCharts struct {
	Client *http.Client
}

type repoIndex struct {
	Entries map[string][]struct {
		Version string   `json:"version"`
		URLs    []string `json:"urls"`
		Digest  string   `json:"digest"`
	} `json:"entries"`
}

// Fetch lit l'index du dépôt, trouve la version et télécharge l'archive ; refuse une empreinte absente ou fausse.
func (h HTTPCharts) Fetch(ctx context.Context, repoURL, chart, version string) ([]byte, string, error) {
	if strings.HasPrefix(repoURL, "oci://") {
		return nil, "", fmt.Errorf("oci repository %s: not supported yet", repoURL)
	}
	base, err := url.Parse(strings.TrimSuffix(repoURL, "/") + "/")
	if err != nil {
		return nil, "", err
	}
	raw, err := h.get(ctx, base.JoinPath("index.yaml").String(), maxIndexBytes)
	if err != nil {
		return nil, "", fmt.Errorf("index: %w", err)
	}
	var idx repoIndex
	if err := yaml.Unmarshal(raw, &idx); err != nil {
		return nil, "", fmt.Errorf("index: %w", err)
	}
	for _, e := range idx.Entries[chart] {
		if strings.TrimPrefix(e.Version, "v") != strings.TrimPrefix(version, "v") || len(e.URLs) == 0 {
			continue
		}
		if e.Digest == "" {
			return nil, "", fmt.Errorf("%s %s: no digest in the repository index", chart, version)
		}
		ref, err := url.Parse(e.URLs[0])
		if err != nil {
			return nil, "", err
		}
		data, err := h.get(ctx, base.ResolveReference(ref).String(), maxChartBytes)
		if err != nil {
			return nil, "", err
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != e.Digest {
			return nil, "", fmt.Errorf("%s %s: digest %s, index says %s", chart, version, got, e.Digest)
		}
		return data, e.Digest, nil
	}
	return nil, "", fmt.Errorf("%s %s: not in the repository index", chart, version)
}

// FetchRelease télécharge une archive jointe à une release et son fichier <archive>.sha256 ; refuse une empreinte
// absente ou fausse.
func (h HTTPCharts) FetchRelease(ctx context.Context, u string) ([]byte, string, error) {
	sums, err := h.get(ctx, u+".sha256", 4096)
	if err != nil {
		return nil, "", fmt.Errorf("checksum: %w", err)
	}
	fields := strings.Fields(string(sums))
	if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
		return nil, "", fmt.Errorf("%s.sha256: no SHA-256", u)
	}
	want := strings.ToLower(fields[0])
	data, err := h.get(ctx, u, maxChartBytes)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, "", fmt.Errorf("%s: digest %s, checksum file says %s", u, got, want)
	}
	return data, want, nil
}

func (h HTTPCharts) get(ctx context.Context, u string, limit int64) ([]byte, error) {
	c := h.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: larger than %d bytes", u, limit)
	}
	return data, nil
}

// HelmRenderer rend un chart comme helm template (dépendances conditionnelles, capacités par défaut).
type HelmRenderer struct{}

// Images rend le chart et renvoie les images de ses objets.
func (HelmRenderer) Images(archive []byte, values map[string]any, release, namespace string) ([]string, error) {
	ch, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	if err := chartutil.ProcessDependencies(ch, values); err != nil {
		return nil, err
	}
	opts := common.ReleaseOptions{Name: release, Namespace: namespace, Revision: 1, IsInstall: true}
	vals, err := util.ToRenderValuesWithSchemaValidation(ch, values, opts, nil, true)
	if err != nil {
		return nil, err
	}
	rendered, err := engine.Render(ch, vals)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rendered))
	for n := range rendered {
		names = append(names, n)
	}
	sort.Strings(names)
	var all bytes.Buffer
	for _, n := range names {
		// Pourquoi : les pods de test (helm test) ne tournent jamais dans une installation.
		if strings.Contains(n, "/tests/") {
			continue
		}
		if strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".tpl") {
			all.WriteString("\n---\n")
			all.WriteString(rendered[n])
		}
	}
	return ManifestImages(all.Bytes())
}

// Layout copie les images dans un dossier OCI ; l'annotation org.opencontainers.image.ref.name garde leur nom.
type Layout struct {
	path layout.Path
	// Platforms : architectures gardées des index multi-architecture ; vide, toutes.
	Platforms []v1.Platform
}

// ParsePlatforms lit une liste os/arch[/variant] séparée par des virgules.
func ParsePlatforms(list string) ([]v1.Platform, error) {
	var out []v1.Platform
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		p, err := v1.ParsePlatform(s)
		if err != nil || p.OS == "" || p.Architecture == "" {
			return nil, fmt.Errorf("platform %q: want os/arch", s)
		}
		out = append(out, *p)
	}
	return out, nil
}

// NewLayout crée (ou rouvre) le dossier OCI dir.
func NewLayout(dir string) (*Layout, error) {
	if p, err := layout.FromPath(dir); err == nil {
		return &Layout{path: p}, nil
	}
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		return nil, err
	}
	return &Layout{path: p}, nil
}

// RefAnnotation : annotation du nom complet de l'image dans index.json.
const RefAnnotation = "org.opencontainers.image.ref.name"

// Copy copie l'image ref telle quelle (index multi-architecture compris : les références par digest restent justes).
func (l *Layout) Copy(ctx context.Context, ref string) error {
	r, err := name.ParseReference(ref)
	if err != nil {
		return err
	}
	desc, err := remote.Get(r, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return err
	}
	ann := layout.WithAnnotations(map[string]string{RefAnnotation: ref})
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return err
		}
		// Pourquoi : filtrer change le digest de l'index ; une référence par digest garde donc l'index entier.
		if _, byDigest := r.(name.Digest); len(l.Platforms) > 0 && !byDigest {
			idx = mutate.RemoveManifests(idx, func(d v1.Descriptor) bool { return !l.wanted(d) })
			kept, err := idx.IndexManifest()
			if err != nil {
				return err
			}
			if len(kept.Manifests) == 0 {
				return fmt.Errorf("no manifest for platforms %v", l.Platforms)
			}
		}
		return l.path.AppendIndex(idx, ann)
	}
	img, err := desc.Image()
	if err != nil {
		return err
	}
	return l.path.AppendImage(img, ann)
}

// Archive écrit le dossier dir dans l'archive tar output (sans compression : les couches le sont déjà).
func Archive(dir, output string) error {
	f, err := os.Create(output)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		hdr.Name = filepath.ToSlash(rel)
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
	if cerr := tw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// wanted : le manifeste vise une architecture gardée ; la variante (arm64/v8) ne compte que si elle est précisée.
func (l *Layout) wanted(d v1.Descriptor) bool {
	if d.Platform == nil {
		return false
	}
	for _, p := range l.Platforms {
		if p.OS == d.Platform.OS && p.Architecture == d.Platform.Architecture && (p.Variant == "" || p.Variant == d.Platform.Variant) {
			return true
		}
	}
	return false
}
