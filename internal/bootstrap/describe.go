package bootstrap

import (
	_ "embed"
	"fmt"

	"sigs.k8s.io/yaml"
)

//go:embed catalog.yaml
var catalogFile []byte

// Text : phrase dans les langues de la console.
type Text struct {
	FR string `json:"fr"`
	EN string `json:"en"`
}

// ServiceRole : rôle Zitadel qui ouvre un module, et ce qu'il permet (read, use, administer).
type ServiceRole struct {
	Key   string `json:"key"`
	Level string `json:"level"`
}

// Description : un module tel que la console le présente (champs décrits dans catalog.yaml).
type Description struct {
	Name    string        `json:"name"`
	Title   Text          `json:"title"`
	About   Text          `json:"about"`
	Service bool          `json:"service,omitempty"`
	Offered bool          `json:"offered,omitempty"`
	Entry   string        `json:"entry,omitempty"`
	Secret  string        `json:"secret,omitempty"`
	Roles   []ServiceRole `json:"roles,omitempty"`
	// Connection : comment une application le joint ; absent d'un service qui s'ouvre dans un navigateur.
	Connection *Connection `json:"connection,omitempty"`
	// Tirés du module lui-même.
	Namespace   string   `json:"namespace"`
	MemoryBytes int64    `json:"memoryBytes"`
	Requires    []string `json:"requires"`
	// CanSleep : il rend sa mémoire quand il ne sert pas ; la console ne l'additionne pas à celle des autres.
	CanSleep    bool `json:"canSleep,omitempty"`
	NeedsDomain bool `json:"needsDomain"`
	NeedsIssuer bool `json:"needsIssuer"`
}

var descriptions = mustDescriptions(catalogFile)

// mustDescriptions complète catalog.yaml avec les modules, dans l'ordre d'installation ; un module sans description,
// ou une description sans module, est une erreur de construction (testée).
func mustDescriptions(raw []byte) []Description {
	var file map[string]Description
	if err := yaml.UnmarshalStrict(raw, &file); err != nil {
		panic(fmt.Sprintf("catalog.yaml: %v", err))
	}
	out := make([]Description, 0, len(catalog))
	for _, m := range catalog {
		d, ok := file[m.Name]
		if !ok || d.Title.FR == "" || d.Title.EN == "" || d.About.FR == "" || d.About.EN == "" {
			panic("catalog.yaml: no complete description for module " + m.Name)
		}
		d.Name, d.Namespace, d.MemoryBytes = m.Name, m.Namespace, m.MemoryBytes
		d.Requires = append([]string{}, m.Requires...)
		d.CanSleep = sleepsAlone(m.Name)
		d.Connection = connectionOf(m.Name)
		d.NeedsDomain, d.NeedsIssuer = m.NeedsDomain, m.NeedsIssuer
		out = append(out, d)
	}
	if len(file) != len(out) {
		panic(fmt.Sprintf("catalog.yaml describes %d modules, the catalog has %d", len(file), len(out)))
	}
	return out
}
