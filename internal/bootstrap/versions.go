package bootstrap

import (
	_ "embed"
	"fmt"
	"maps"
	"strings"

	"sigs.k8s.io/yaml"
)

//go:embed versions.yaml
var versionsFile []byte

// pinnedVersions : contenu de versions.yaml, lu une fois au chargement du paquet.
type pinnedVersions struct {
	ArgoCD struct {
		Repo   string `json:"repo"`
		Chart  string `json:"chart"`
		Digest string `json:"digest"`
	} `json:"argocd"`
	Modules map[string]string `json:"modules"`
	// Hold : versions laissées de côté, par module.
	Hold map[string]Hold `json:"hold"`
	// Revision : numéro de la liste des versions essayées.
	Revision int               `json:"revision"`
	Apps     map[string]App    `json:"apps"`
	Console  map[string]string `json:"console"`
	Images   map[string]string `json:"images"`
	Local    map[string]string `json:"local"`
}

// Hold : première version laissée de côté, et la raison.
type Hold struct {
	From string `json:"from"`
	Why  string `json:"why"`
}

// App : logiciel dont la version ne suit pas celle de son chart (champs décrits dans versions.yaml).
type App struct {
	Image  string            `json:"image"`
	Tag    string            `json:"tag"`
	Watch  string            `json:"watch"`
	Fixed  string            `json:"fixed"`
	Notes  string            `json:"notes"`
	Charts map[string]string `json:"charts"`
	Tried  []TriedVersion    `json:"tried"`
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

// Holds renvoie les versions laissées de côté, par module (outils du dépôt).
func Holds() map[string]Hold { return maps.Clone(versions.Hold) }

// Apps renvoie les logiciels épinglés hors de leur chart, par module (outils du dépôt).
func Apps() map[string]App { return maps.Clone(versions.Apps) }

// ArgoCDChart renvoie le dépôt et la version épinglée du chart argo-cd (outils du dépôt).
func ArgoCDChart() (repo, version string) { return versions.ArgoCD.Repo, versions.ArgoCD.Chart }

// appVersion renvoie l'étiquette épinglée de l'image d'un logiciel (gitlab, nexus) ; une absence est une erreur de
// construction (testée).
func appVersion(app string) string {
	v := versions.Apps[app].Tag
	if v == "" {
		panic("versions.yaml: no version for application " + app)
	}
	return v
}

// appImage renvoie le dépôt de l'image d'un logiciel ; une absence est une erreur de construction (testée).
func appImage(app string) string {
	v := versions.Apps[app].Image
	if v == "" {
		panic("versions.yaml: no image for application " + app)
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

// splitImage sépare le dépôt d'une image et son étiquette ; vide sans étiquette.
func splitImage(image string) (repository, tag string) {
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i:], "/") {
		return image, ""
	}
	return image[:i], image[i+1:]
}

// PinnedImage renvoie l'image épinglée name de versions.yaml (images lancées hors des charts).
func PinnedImage(name string) string {
	v, ok := versions.Images[name]
	if !ok || v == "" {
		panic("versions.yaml: no image " + name)
	}
	return v
}
