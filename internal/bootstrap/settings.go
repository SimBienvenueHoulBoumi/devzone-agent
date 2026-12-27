package bootstrap

import (
	_ "embed"
	"fmt"

	"sigs.k8s.io/yaml"
)

//go:embed settings.yaml
var settingsFile []byte

// installSettings : contenu de settings.yaml, lu et vérifié une fois au chargement du paquet.
type installSettings struct {
	SSOGrantPage int `json:"ssoGrantPage"`
}

var settings = mustSettings(settingsFile)

func mustSettings(raw []byte) installSettings {
	var s installSettings
	if err := yaml.UnmarshalStrict(raw, &s); err != nil {
		panic(fmt.Sprintf("settings.yaml: %v", err))
	}
	if s.SSOGrantPage < 1 || s.SSOGrantPage > 1000 {
		panic(fmt.Sprintf("settings.yaml: ssoGrantPage %d: want 1-1000 (Zitadel's page limit)", s.SSOGrantPage))
	}
	return s
}
