package bootstrap

import (
	_ "embed"
	"fmt"

	"sigs.k8s.io/yaml"
)

//go:embed versions.yaml
var versionsFile []byte

// pinnedVersions : contenu de versions.yaml, lu une fois au chargement du paquet.
type pinnedVersions struct {
	ArgoCD struct {
		Chart  string `json:"chart"`
		Digest string `json:"digest"`
	} `json:"argocd"`
	Modules map[string]string `json:"modules"`
	Apps    map[string]string `json:"apps"`
	Fixes   map[string]string `json:"fixes"`
	Console map[string]string `json:"console"`
	Images  map[string]string `json:"images"`
	Local   map[string]string `json:"local"`
}

var versions = mustVersions(versionsFile)

func mustVersions(raw []byte) pinnedVersions {
	var v pinnedVersions
	if err := yaml.UnmarshalStrict(raw, &v); err != nil {
		panic(fmt.Sprintf("versions.yaml: %v", err))
	}
	return v
}

// pinned renvoie la version épinglée d'un module ; une absence est une erreur de construction (testée).
func pinned(module string) string {
	v, ok := versions.Modules[module]
	if !ok || v == "" {
		panic("versions.yaml: no version for module " + module)
	}
	return v
}

// appVersion renvoie l'étiquette épinglée de l'image d'un logiciel (gitlab, nexus) ; une absence est une erreur de
// construction (testée).
func appVersion(app string) string {
	v, ok := versions.Apps[app]
	if !ok || v == "" {
		panic("versions.yaml: no version for application " + app)
	}
	return v
}

// ConsoleVersion renvoie la version épinglée d'un composant de la console (sentinel, sentinel-web) ;
// une absence est une erreur de construction (testée).
func ConsoleVersion(component string) string {
	v, ok := versions.Console[component]
	if !ok || v == "" {
		panic("versions.yaml: no version for console component " + component)
	}
	return v
}

// LocalVersion renvoie la version épinglée d'un outil de la plateforme locale (kubernetes, minikube) ;
// une absence est une erreur de construction (testée).
func LocalVersion(tool string) string {
	v, ok := versions.Local[tool]
	if !ok || v == "" {
		panic("versions.yaml: no version for local tool " + tool)
	}
	return v
}

// PinnedImage renvoie l'image épinglée name de versions.yaml (images lancées hors des charts).
func PinnedImage(name string) string {
	v, ok := versions.Images[name]
	if !ok || v == "" {
		panic("versions.yaml: no image " + name)
	}
	return v
}
