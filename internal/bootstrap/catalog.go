// Package bootstrap installe le socle devzone sur un cluster dont le propriétaire l'a accepté (#29) :
// Argo CD (manifeste épinglé embarqué), puis une Application Argo CD par module choisi dans un
// catalogue fermé. Argo CD déploie ensuite les modules en GitOps depuis leurs charts officiels.
package bootstrap

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Module est un service du socle : chart officiel épinglé, namespace et mémoire demandée.
type Module struct {
	Name        string
	RepoURL     string
	Chart       string
	Version     string
	Namespace   string
	MemoryBytes int64
	Values      map[string]any
}

const mi = int64(1) << 20

// ArgoCDMemoryBytes : mémoire demandée par Argo CD lui-même, toujours installé.
const ArgoCDMemoryBytes = 1024 * mi

// catalog : liste fermée des modules installables. Versions reprises des rôles ansible de la plateforme,
// où elles sont éprouvées. Une instruction ne peut choisir qu'ici : ni dépôt, ni chart, ni valeur venus d'ailleurs.
var catalog = []Module{
	{
		Name: "traefik", RepoURL: "https://traefik.github.io/charts", Chart: "traefik", Version: "43.2.0",
		Namespace: "traefik", MemoryBytes: 256 * mi,
	},
	{
		Name: "cert-manager", RepoURL: "https://charts.jetstack.io", Chart: "cert-manager", Version: "v1.21.3",
		Namespace: "cert-manager", MemoryBytes: 512 * mi,
		Values: map[string]any{"crds": map[string]any{"enabled": true}},
	},
	{
		Name: "cloudnative-pg", RepoURL: "https://cloudnative-pg.github.io/charts", Chart: "cloudnative-pg", Version: "0.30.0",
		Namespace: "cnpg-system", MemoryBytes: 256 * mi,
	},
	{
		Name: "kyverno", RepoURL: "https://kyverno.github.io/kyverno/", Chart: "kyverno", Version: "3.10.0",
		Namespace: "kyverno", MemoryBytes: 1024 * mi,
	},
	{
		Name: "harbor", RepoURL: "https://helm.goharbor.io", Chart: "harbor", Version: "1.20.0",
		Namespace: "harbor", MemoryBytes: 2048 * mi,
		Values: map[string]any{
			"expose":      map[string]any{"type": "clusterIP", "tls": map[string]any{"enabled": false}},
			"externalURL": "http://harbor.harbor.svc",
		},
	},
}

// ErrUnknownModule : un module hors catalogue a été demandé.
var ErrUnknownModule = errors.New("unknown module")

// Catalog renvoie une copie du catalogue, triée par nom.
func Catalog() []Module {
	out := append([]Module(nil), catalog...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ParseModules lit les paramètres signés « modules=a,b » et renvoie les modules du catalogue, sans doublon.
// Une liste vide est permise : Argo CD seul.
func ParseModules(params string) ([]Module, error) {
	value, ok := strings.CutPrefix(params, "modules=")
	if !ok {
		return nil, fmt.Errorf("params: expected modules=…")
	}
	var out []Module
	seen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		if name == "" || seen[name] {
			continue
		}
		m, found := lookup(name)
		if !found {
			return nil, fmt.Errorf("%w: %q", ErrUnknownModule, name)
		}
		seen[name] = true
		out = append(out, m)
	}
	return out, nil
}

// ParseModule lit le paramètre signé « module=a » et renvoie ce module du catalogue.
func ParseModule(params string) (Module, error) {
	name, ok := strings.CutPrefix(params, "module=")
	if !ok || name == "" {
		return Module{}, fmt.Errorf("params: expected module=…")
	}
	m, found := lookup(name)
	if !found {
		return Module{}, fmt.Errorf("%w: %q", ErrUnknownModule, name)
	}
	return m, nil
}

func lookup(name string) (Module, bool) {
	for _, m := range catalog {
		if m.Name == name {
			return m, true
		}
	}
	return Module{}, false
}
