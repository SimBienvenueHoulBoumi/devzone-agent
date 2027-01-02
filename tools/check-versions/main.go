// check-versions compare versions.yaml aux versions publiées : étiquettes Docker Hub des services, dépôts des
// charts. Il écrit la liste des versions plus récentes (Markdown, en anglais comme les tickets), ou rien si
// tout est à jour. Il ne change aucune version. Une source muette est une erreur : elle ne vaut pas « à jour ».
//
//	go run ./tools/check-versions
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"sigs.k8s.io/yaml"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	// tagsURL : étiquettes d'une image sur Docker Hub, de la plus récemment publiée à la plus ancienne.
	tagsURL = "https://hub.docker.com/v2/repositories/%s/tags?page_size=100&name=%s"
	// maxBody : l'index du dépôt prometheus-community dépasse 10 Mio.
	maxBody = 100 << 20
)

// stableTag : une version X.Y.Z (X.Y pour PostgreSQL), puis la variante de l'image, s'il y en a une (« -ce.0 », « -ubi »).
var stableTag = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(-.+)?$`)

// pin : version épinglée d'un chart, et le dépôt qui publie les suivantes.
// hold, s'il est donné : première version à ne pas proposer.
type pin struct{ name, repo, chart, version, hold string }

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "check-versions:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	lines := []string{}
	apps, holds := bootstrap.Apps(), bootstrap.Holds()
	for _, name := range slices.Sorted(maps.Keys(apps)) {
		app := apps[name]
		pinned := stableTag.FindStringSubmatch(app.Tag)
		if pinned == nil {
			return fmt.Errorf("%s: unexpected pin %q", name, app.Tag)
		}
		variant := pinned[2]
		image := app.Image
		if app.Watch != "" {
			image, variant = app.Watch, ""
		}
		tags, err := publishedTags(ctx, image, pinned[1], variant)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		line, err := compare(name, pinned[1], holds[name].From, tags)
		if err != nil {
			return err
		}
		if line != "" {
			lines = append(lines, line+" ([release notes]("+app.Notes+"))")
		}
	}
	repo, version := bootstrap.ArgoCDChart()
	charts := []pin{{"argo-cd chart", repo, "argo-cd", version, ""}}
	for _, m := range bootstrap.Catalog() {
		if m.Chart != "" {
			charts = append(charts, pin{m.Name + " chart", m.RepoURL, m.Chart, m.Version, holds[m.Name].From})
		}
	}
	for _, c := range charts {
		body, err := get(ctx, strings.TrimSuffix(c.repo, "/")+"/index.yaml")
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		published, err := chartVersions(body, c.chart)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		line, err := compare(c.name, c.version, c.hold, published)
		if err != nil {
			return err
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		_, err := fmt.Fprintln(out, strings.Join(lines, "\n"))
		return err
	}
	return nil
}

// publishedTags lit les versions publiées d'une image sur Docker Hub, rangées par date. Une image sans variante n'y est
// cherchée que dans sa version majeure : sinon les reconstructions des anciennes versions remplissent la page, et une
// version majeure demande une conversion des données.
func publishedTags(ctx context.Context, image, version, variant string) ([]string, error) {
	if !strings.Contains(image, "/") {
		image = "library/" + image
	}
	filter := variant
	if filter == "" {
		filter, _, _ = strings.Cut(version, ".")
		filter += "."
	}
	body, err := get(ctx, fmt.Sprintf(tagsURL, image, url.QueryEscape(filter)))
	if err != nil {
		return nil, err
	}
	return imageVersions(body, variant)
}

// imageVersions lit, dans une page d'étiquettes de Docker Hub, les versions stables de cette variante de l'image.
func imageVersions(body []byte, variant string) ([]string, error) {
	var page struct {
		Results []struct {
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	out := []string{}
	for _, r := range page.Results {
		if m := stableTag.FindStringSubmatch(r.Name); m != nil && m[2] == variant {
			out = append(out, m[1])
		}
	}
	return out, nil
}

// chartVersions lit les versions d'un chart dans l'index de son dépôt.
func chartVersions(body []byte, chart string) ([]string, error) {
	var index struct {
		Entries map[string][]struct {
			Version string `json:"version"`
		} `json:"entries"`
	}
	if err := yaml.Unmarshal(body, &index); err != nil {
		return nil, err
	}
	out := []string{}
	for _, e := range index.Entries[chart] {
		out = append(out, e.Version)
	}
	return out, nil
}

// compare rend une ligne si une version stable dépasse celle épinglée. Aucune version stable publiée : la source
// a changé de forme, c'est une erreur. Les versions à partir de hold sont laissées de côté.
func compare(name, pinned, hold string, published []string) (string, error) {
	current, err := semver.NewVersion(pinned)
	if err != nil {
		return "", fmt.Errorf("%s: pin %q: %w", name, pinned, err)
	}
	var limit *semver.Version
	if hold != "" {
		if limit, err = semver.NewVersion(hold); err != nil {
			return "", fmt.Errorf("%s: hold %q: %w", name, hold, err)
		}
	}
	var best *semver.Version
	for _, p := range published {
		v, err := semver.NewVersion(p)
		if err != nil || v.Prerelease() != "" || (limit != nil && !v.LessThan(limit)) {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best = v
		}
	}
	if best == nil {
		return "", fmt.Errorf("%s: no stable version published", name)
	}
	if !best.GreaterThan(current) {
		return "", nil
	}
	return fmt.Sprintf("- **%s**: %s → %s", name, pinned, best.Original()), nil
}

func get(ctx context.Context, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", address, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBody))
}
