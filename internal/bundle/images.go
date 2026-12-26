package bundle

import (
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// imageArgRe : image passée en argument d'un conteneur (--prometheus-config-reloader=quay.io/...:v1).
var imageArgRe = regexp.MustCompile(`^--[a-z0-9-]*(image|reloader)[a-z0-9-]*=([a-z0-9.-]+(:[0-9]+)?/[^\s=]+[:@][^\s=]+)$`)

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

// ManifestImages renvoie les images d'un flux YAML multi-documents : champs image (conteneurs, ressources
// personnalisées comme Prometheus) et images passées en argument d'un conteneur.
func ManifestImages(manifest []byte) ([]string, error) {
	var out []string
	for _, doc := range strings.Split(string(manifest), "\n---") {
		var obj any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, err
		}
		walk(obj, &out)
	}
	return canonicalSorted(out), nil
}

func walk(v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if s, ok := x.(string); ok && k == "image" && s != "" && !strings.ContainsAny(s, " {}") {
				*out = append(*out, s)
				continue
			}
			if k == "args" || k == "command" {
				if list, ok := x.([]any); ok {
					for _, a := range list {
						if s, ok := a.(string); ok {
							if m := imageArgRe.FindStringSubmatch(s); m != nil {
								*out = append(*out, m[2])
							}
						}
					}
				}
			}
			walk(x, out)
		}
	case []any:
		for _, x := range t {
			walk(x, out)
		}
	}
}
