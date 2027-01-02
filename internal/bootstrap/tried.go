package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// Tried : versions de service essayées avec cette plateforme. La liste est livrée avec l'agent (versions.yaml) et
// publiée en ligne, signée (internal/online). Elle ne porte que des étiquettes : les dépôts d'images, les charts et
// les valeurs restent dans l'agent, une mauvaise liste ne peut pas faire lancer une autre image.
type Tried struct {
	// Revision croît à chaque changement : une liste plus ancienne que la dernière lue est refusée.
	Revision int `json:"revision"`
	// Services : par module.
	Services map[string]TriedService `json:"services"`
}

// TriedService : versions d'un service. Fixed : première version sans faille publiée.
type TriedService struct {
	Fixed    string         `json:"fixed"`
	Versions []TriedVersion `json:"versions"`
}

// TriedVersion : étiquette de l'image. From : plus ancienne version à partir de laquelle l'installer ; vide, toutes.
type TriedVersion struct {
	Tag  string `json:"tag"`
	From string `json:"from,omitempty"`
}

// maxTried borne les versions d'un service, et donc celles proposées (la console refuse une liste plus longue).
const maxTried = 16

// triedTag : X.Y.Z, ou X.Y, puis la variante de l'image. Pourquoi strict : l'étiquette entre dans les valeurs du chart.
var triedTag = regexp.MustCompile(`^\d+\.\d+(\.\d+)?(-[a-z0-9][a-z0-9.-]{0,31})?$`)

// BuiltinTried : liste livrée avec cet agent.
func BuiltinTried() Tried {
	t := Tried{Revision: versions.Revision, Services: map[string]TriedService{}}
	for name, app := range versions.Apps {
		t.Services[name] = TriedService{Fixed: app.Fixed, Versions: slices.Clone(app.Tried)}
	}
	return t
}

// ParseTried lit une liste publiée ; un service que cet agent ne connaît pas est ignoré.
func ParseTried(raw []byte) (Tried, error) {
	var t Tried
	if err := json.Unmarshal(raw, &t); err != nil {
		return Tried{}, fmt.Errorf("tried versions: %w", err)
	}
	if t.Revision < 1 {
		return Tried{}, errors.New("tried versions: no revision")
	}
	maps.DeleteFunc(t.Services, func(name string, _ TriedService) bool { return versions.Apps[name].Image == "" })
	for name, s := range t.Services {
		if _, ok := numbers(s.Fixed); !ok || len(s.Versions) > maxTried {
			return Tried{}, fmt.Errorf("tried versions: %s: invalid entry", name)
		}
		for _, v := range s.Versions {
			if _, ok := numbers(v.From); !triedTag.MatchString(v.Tag) || (v.From != "" && !ok) {
				return Tried{}, fmt.Errorf("tried versions: %s: invalid version", name)
			}
		}
	}
	return t, nil
}

// flawed : la version précède le correctif d'une faille publiée.
func (t Tried) flawed(module, version string) bool { return older(version, t.Services[module].Fixed) }

// choices : versions à proposer pour un service en version current, de la plus récente à la plus ancienne.
func (t Tried) choices(module, current string) []string {
	if _, ok := versions.Apps[module]; !ok {
		// Version du chart : seule celle de cet agent est essayée avec ses valeurs.
		if known := pinned(module); older(current, known) {
			return []string{known}
		}
		return nil
	}
	var out []string
	for _, v := range t.Services[module].Versions {
		version := cleanVersion(v.Tag)
		if older(current, version) && !older(current, v.From) && !contains(out, version) {
			out = append(out, version)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		x, _ := numbers(a)
		y, _ := numbers(b)
		return slices.Compare(y, x)
	})
	return out
}

// tag renvoie l'étiquette de l'image d'une version proposée ; vide pour un service dont la version est celle du chart.
func (t Tried) tag(module, version string) string {
	for _, v := range t.Services[module].Versions {
		if cleanVersion(v.Tag) == version {
			return v.Tag
		}
	}
	return ""
}

// SetTried remplace les versions proposées, sauf par une liste plus ancienne ; renvoie si elle est prise.
func (in *Installer) SetTried(t Tried) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.registry != "" || t.Revision < in.tried.Revision || t.Revision <= versions.Revision {
		return false
	}
	in.tried = t
	return true
}

// triedVersions : liste publiée si elle est plus récente que celle de cet agent, sinon la sienne.
func (in *Installer) triedVersions() Tried {
	if in != nil {
		in.mu.Lock()
		defer in.mu.Unlock()
		if in.tried.Revision > 0 {
			return in.tried
		}
		// Paquet hors ligne : seules les images aux versions de cet agent s'y trouvent.
		if in.registry != "" {
			t := BuiltinTried()
			for name, s := range t.Services {
				s.Versions = slices.DeleteFunc(s.Versions, func(v TriedVersion) bool { return v.Tag != appVersion(name) })
				t.Services[name] = s
			}
			return t
		}
	}
	return BuiltinTried()
}
