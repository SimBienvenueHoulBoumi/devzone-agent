package bootstrap

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEveryModuleHasItsPinnedVersion(t *testing.T) {
	for _, m := range catalog {
		if m.Version == "" || m.Version != versions.Modules[m.Name] {
			t.Errorf("%s: version %q, versions.yaml %q", m.Name, m.Version, versions.Modules[m.Name])
		}
	}
	if len(versions.Modules) != len(catalog) {
		t.Errorf("versions.yaml lists %d modules, the catalog %d", len(versions.Modules), len(catalog))
	}
}

func TestTheArgoCDManifestMatchesThePinnedChart(t *testing.T) {
	if versions.ArgoCD.Chart == "" || len(versions.ArgoCD.Digest) != 64 {
		t.Fatalf("argocd pin = %+v", versions.ArgoCD)
	}
	if !strings.Contains(string(argocdManifest), "argo-cd-"+versions.ArgoCD.Chart) {
		t.Errorf("manifests/argocd.yaml was not rendered from chart %s: run tools/render-argocd.sh", versions.ArgoCD.Chart)
	}
}

func TestMustVersionsRefusesUnknownKeys(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("an unknown key was accepted")
		}
	}()
	mustVersions([]byte("modules: {}\nextra: 1\n"))
}

func TestEveryConsoleComponentHasAReleaseTag(t *testing.T) {
	tag := regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	for _, c := range []string{"sentinel", "sentinel-web"} {
		if v := ConsoleVersion(c); !tag.MatchString(v) {
			t.Errorf("console %s = %q, want vX.Y.Z (a published image tag)", c, v)
		}
	}
}

// A pin below the first version without a published flaw must not come back.
func TestEveryApplicationCarriesItsSecurityFixes(t *testing.T) {
	for name, app := range versions.Apps {
		if _, ok := versions.Modules[name]; !ok || app.Image == "" {
			t.Errorf("%s: no module, or no image", name)
		}
		for _, v := range append(slices.Collect(maps.Values(app.Charts)), app.Fixed, cleanVersion(app.Tag)) {
			if _, ok := numbers(v); !ok {
				t.Errorf("%s: %q is not X.Y.Z", name, v)
			}
		}
		if older(cleanVersion(app.Tag), app.Fixed) {
			t.Errorf("%s: %s is older than the security fix %s", name, app.Tag, app.Fixed)
		}
	}
}

func TestNexusRunsThePinnedImage(t *testing.T) {
	image, _ := nexusValues(Request{Domain: "devzone.test"})["image"].(map[string]any)
	if image["tag"] != appVersion("nexus") {
		t.Errorf("image = %v", image)
	}
}
