package bootstrap

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// MirrorPlaceholder : registre fictif de mirror.yaml, remplacé à l'installation par le registre de l'organisation.
const MirrorPlaceholder = "devzone.mirror.invalid"

// mirrorFile : valeurs qui font tirer aux charts toutes leurs images du registre (généré par tools/mirror-values).
//
//go:embed mirror.yaml
var mirrorFile []byte

type mirrorEntry struct {
	Version string         `json:"version"`
	Values  map[string]any `json:"values"`
}

var mirrors = mustMirrors(mirrorFile)

func mustMirrors(raw []byte) map[string]mirrorEntry {
	var m map[string]mirrorEntry
	if err := yaml.UnmarshalStrict(raw, &m); err != nil {
		panic(fmt.Sprintf("mirror.yaml: %v", err))
	}
	return m
}

// registryRe : hôte[:port] en minuscules suivi d'un chemin facultatif (projet Harbor, groupe GitLab…).
var registryRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)

// ValidateRegistry refuse un registre hors du gabarit hôte[:port]/chemin.
func ValidateRegistry(reg string) error {
	if len(reg) > 255 || !registryRe.MatchString(reg) {
		return fmt.Errorf("%w: registry %q: want host[:port]/path in lowercase", ErrInvalidRequest, reg)
	}
	return nil
}

// Canonical complète une référence courte comme le fait le runtime : docker.io, library/, :latest.
func Canonical(ref string) string {
	ref = strings.TrimSpace(ref)
	name, suffix := ref, ""
	if i := strings.Index(ref, "@"); i >= 0 {
		name, suffix = ref[:i], ref[i:]
	} else if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		name, suffix = ref[:i], ref[i:]
	}
	if suffix == "" {
		suffix = ":latest"
	}
	first, _, found := strings.Cut(name, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		name = "docker.io/" + name
	}
	// Images officielles de Docker Hub : docker.io/traefik et traefik désignent docker.io/library/traefik.
	if rest, ok := strings.CutPrefix(name, "docker.io/"); ok && !strings.Contains(rest, "/") {
		name = "docker.io/library/" + rest
	}
	return name + suffix
}

// MirrorImage : copie de ref dans registry, hôte d'origine gardé dans le chemin (devzonectl bundle push).
func MirrorImage(registry, ref string) string {
	return registry + "/" + Canonical(ref)
}

// Image renvoie ref, ou sa copie dans le registre de l'organisation quand la demande en a un.
func (r Request) Image(ref string) string {
	if r.Registry == "" {
		return ref
	}
	return MirrorImage(r.Registry, ref)
}

// ChartRepository : dépôt OCI des charts du paquet dans le registre (devzonectl bundle push).
func ChartRepository(registry string) string { return registry + "/charts" }

// MirrorValues renvoie les valeurs de mirror.yaml du module, registre réel à la place de MirrorPlaceholder.
func MirrorValues(m Module, registry string) (map[string]any, error) {
	e, ok := mirrors[m.Name]
	if !ok || e.Version != m.Version {
		return nil, fmt.Errorf("module %s %s: no mirror values (go run ./tools/mirror-values)", m.Name, m.Version)
	}
	out, _ := substitute(e.Values, registry).(map[string]any)
	return out, nil
}

func substitute(v any, registry string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = substitute(x, registry)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = substitute(x, registry)
		}
		return out
	case string:
		if rest, ok := strings.CutPrefix(t, MirrorPlaceholder); ok {
			return registry + rest
		}
	}
	return v
}

// MergeValues fusionne over dans base en profondeur (over l'emporte), sans modifier ni l'un ni l'autre.
func MergeValues(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if om, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = MergeValues(bm, om)
				continue
			}
		}
		out[k] = v
	}
	return out
}
