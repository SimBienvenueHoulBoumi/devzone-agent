// Package bundle construit le paquet hors ligne de devzone : charts du catalogue à leurs versions épinglées,
// images de la console, d'Argo CD, de l'agent et des modules, dans une archive vérifiable.
package bundle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
)

// Fichiers et dossiers de l'archive.
const (
	ManifestFile = "bundle.json"
	SumsFile     = "SHA256SUMS"
	ChartsDir    = "charts"
	ImagesDir    = "images"
	// renderDomain : domaine fictif du rendu des charts ; les images n'en dépendent pas.
	renderDomain = "offline.devzone.invalid"
)

// Manifest décrit le contenu du paquet (bundle.json).
type Manifest struct {
	// Version : version de devzonectl qui a construit le paquet ; AgentVersion : agent embarqué.
	Version      string  `json:"version"`
	AgentVersion string  `json:"agentVersion"`
	Charts       []Chart `json:"charts"`
	// Images : toutes les images du paquet, triées, sous leur nom complet (registre/dépôt:tag ou @digest).
	Images []string `json:"images"`
	// Skipped : modules choisis mais pas encore installables hors ligne, avec la raison.
	Skipped []Skipped `json:"skipped,omitempty"`
}

// Chart : chart d'un module, rangé dans charts/<File>.
type Chart struct {
	Module  string   `json:"module"`
	Repo    string   `json:"repo"`
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Digest  string   `json:"digest"`
	File    string   `json:"file"`
	Images  []string `json:"images"`
}

// Skipped : module laissé hors du paquet.
type Skipped struct {
	Module string `json:"module"`
	Reason string `json:"reason"`
}

// ChartSource télécharge un chart ; digest est le sha256 vérifié contre l'index du dépôt (Fetch) ou contre le
// fichier <archive>.sha256 publié à côté (FetchRelease, chart joint à une release).
type ChartSource interface {
	Fetch(ctx context.Context, repoURL, name, version string) (archive []byte, digest string, err error)
	FetchRelease(ctx context.Context, url string) (archive []byte, digest string, err error)
}

// Renderer rend un chart avec ses valeurs et renvoie les images de ses objets.
type Renderer interface {
	Images(archive []byte, values map[string]any, release, namespace string) ([]string, error)
}

// ImageStore copie une image (index multi-architecture compris) dans le dossier OCI du paquet.
type ImageStore interface {
	Copy(ctx context.Context, ref string) error
}

// Options : contenu demandé.
type Options struct {
	// Modules : modules du catalogue à embarquer, avec leurs dépendances ; vide, tout le catalogue.
	Modules      []string
	Version      string
	AgentVersion string
}

// Plan calcule le paquet sans rien copier : charts téléchargés et rendus, liste des images.
func Plan(ctx context.Context, opts Options, charts ChartSource, render Renderer) (Manifest, map[string][]byte, error) {
	if err := install.ValidateVersion(opts.AgentVersion); err != nil {
		return Manifest{}, nil, fmt.Errorf("agent version: %w", err)
	}
	modules, err := selectModules(opts.Modules)
	if err != nil {
		return Manifest{}, nil, err
	}
	m := Manifest{Version: opts.Version, AgentVersion: opts.AgentVersion}
	images := map[string]bool{}
	add := func(refs ...string) {
		for _, r := range refs {
			images[Canonical(r)] = true
		}
	}
	argo, err := ManifestImages(bootstrap.ArgoCDManifest())
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("argo cd manifest: %w", err)
	}
	add(argo...)
	defaults := console.Defaults(renderDomain)
	add(defaults.SentinelImage, defaults.WebImage, install.ImageRepo+":"+opts.AgentVersion, bootstrap.PinnedImage("zot"))
	req := bootstrap.Request{Modules: modules, Domain: renderDomain, Issuer: bootstrap.IssuerSelfSigned}
	files := map[string][]byte{}
	for _, mod := range modules {
		if mod.Chart == "" {
			c, archive, err := releaseChart(ctx, mod, req, charts, render)
			if err != nil {
				return Manifest{}, nil, err
			}
			if archive == nil {
				m.Skipped = append(m.Skipped, Skipped{Module: mod.Name, Reason: "git source: not available offline yet"})
				continue
			}
			add(c.Images...)
			files[c.File] = archive
			m.Charts = append(m.Charts, c)
			continue
		}
		archive, digest, err := charts.Fetch(ctx, mod.RepoURL, mod.Chart, mod.Version)
		if err != nil {
			return Manifest{}, nil, fmt.Errorf("chart %s: %w", mod.Name, err)
		}
		values := bootstrap.ModuleValues(mod, req)
		found, err := render.Images(archive, values, bootstrap.ApplicationName(mod), mod.Namespace)
		if err != nil {
			return Manifest{}, nil, fmt.Errorf("render %s: %w", mod.Name, err)
		}
		// Pourquoi : installé depuis le registre, le chart ne doit tirer que les copies rangées par ce paquet.
		mirror, err := bootstrap.MirrorValues(mod, MirrorPlaceholder)
		if err != nil {
			return Manifest{}, nil, err
		}
		if err := CheckMirrored(render, archive, values, mirror, bootstrap.ApplicationName(mod), mod.Namespace); err != nil {
			return Manifest{}, nil, fmt.Errorf("module %s from the registry: %w (go run ./tools/mirror-values)", mod.Name, err)
		}
		found = append(found, mod.Operands()...)
		c := Chart{Module: mod.Name, Repo: mod.RepoURL, Name: mod.Chart, Version: mod.Version, Digest: digest,
			File: fmt.Sprintf("%s-%s.tgz", mod.Chart, mod.Version), Images: canonicalSorted(found)}
		add(c.Images...)
		files[c.File] = archive
		m.Charts = append(m.Charts, c)
	}
	for r := range images {
		m.Images = append(m.Images, r)
	}
	sort.Strings(m.Images)
	return m, files, nil
}

// releaseChart : chart joint à la release d'un module publié par Path (archive nil s'il n'en a pas), rendu avec
// ses valeurs publiques puis avec celles du registre, qui doivent déplacer toutes ses images vers le registre.
func releaseChart(ctx context.Context, mod bootstrap.Module, req bootstrap.Request, charts ChartSource, render Renderer) (Chart, []byte, error) {
	name, version, url, ok := mod.ReleaseChart()
	if !ok {
		return Chart{}, nil, nil
	}
	archive, digest, err := charts.FetchRelease(ctx, url)
	if err != nil {
		return Chart{}, nil, fmt.Errorf("chart %s: %w", mod.Name, err)
	}
	values := mod.ReleaseValues(req)
	release := bootstrap.ApplicationName(mod)
	found, err := render.Images(archive, values, release, mod.Namespace)
	if err != nil {
		return Chart{}, nil, fmt.Errorf("render %s: %w", mod.Name, err)
	}
	mirrorReq := req
	mirrorReq.Registry = MirrorPlaceholder
	if err := CheckMirrored(render, archive, values, mod.ReleaseValues(mirrorReq), release, mod.Namespace); err != nil {
		return Chart{}, nil, fmt.Errorf("module %s from the registry: %w", mod.Name, err)
	}
	found = append(found, mod.Operands()...)
	return Chart{Module: mod.Name, Repo: url, Name: name, Version: version, Digest: digest,
		File: fmt.Sprintf("%s-%s.tgz", name, version), Images: canonicalSorted(found)}, archive, nil
}

// Create construit le paquet dans le dossier dir (vide ou absent) : charts, images, bundle.json, SHA256SUMS.
func Create(ctx context.Context, dir string, opts Options, charts ChartSource, render Renderer, store ImageStore, out io.Writer) (Manifest, error) {
	m, files, err := Plan(ctx, opts, charts, render)
	if err != nil {
		return Manifest{}, err
	}
	fmt.Fprintf(out, "✔ %d charts, %d images\n", len(m.Charts), len(m.Images))
	for _, s := range m.Skipped {
		fmt.Fprintf(out, "! %s left out: %s\n", s.Module, s.Reason)
	}
	if err := os.MkdirAll(filepath.Join(dir, ChartsDir), 0o755); err != nil {
		return Manifest{}, err
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, ChartsDir, name), data, 0o644); err != nil {
			return Manifest{}, err
		}
	}
	for i, ref := range m.Images {
		fmt.Fprintf(out, "… [%d/%d] %s\n", i+1, len(m.Images), ref)
		if err := store.Copy(ctx, ref); err != nil {
			return Manifest{}, fmt.Errorf("image %s: %w", ref, err)
		}
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), append(raw, '\n'), 0o644); err != nil {
		return Manifest{}, err
	}
	return m, WriteSums(dir)
}

// WriteSums écrit SHA256SUMS : bundle.json, charts et fichiers de tête du dossier OCI (les blobs sont nommés
// par leur propre sha256).
func WriteSums(dir string) error {
	var lines []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
		if rel == SumsFile || strings.HasPrefix(rel, ImagesDir+"/blobs/") {
			return nil
		}
		sum, err := fileSum(path)
		if err != nil {
			return err
		}
		lines = append(lines, sum+"  "+rel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i][66:] < lines[j][66:] })
	return os.WriteFile(filepath.Join(dir, SumsFile), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// selectModules : modules demandés et leurs dépendances, dans l'ordre du catalogue ; vide, tout le catalogue.
func selectModules(names []string) ([]bootstrap.Module, error) {
	catalog := bootstrap.Catalog()
	if len(names) == 0 {
		return catalog, nil
	}
	byName := map[string]bootstrap.Module{}
	for _, m := range catalog {
		byName[m.Name] = m
	}
	want := map[string]bool{}
	var visit func(string) error
	visit = func(n string) error {
		m, ok := byName[n]
		if !ok {
			return fmt.Errorf("%w: %q", ErrUnknownModule, n)
		}
		if want[n] {
			return nil
		}
		want[n] = true
		for _, r := range m.Requires {
			if err := visit(r); err != nil {
				return err
			}
		}
		return nil
	}
	for _, n := range names {
		if err := visit(strings.TrimSpace(n)); err != nil {
			return nil, err
		}
	}
	var out []bootstrap.Module
	for _, m := range catalog {
		if want[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

// ErrUnknownModule : module hors du catalogue.
var ErrUnknownModule = errors.New("module not in the catalog")

func canonicalSorted(refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, Canonical(r))
	}
	sort.Strings(out)
	return slices.Compact(out)
}
