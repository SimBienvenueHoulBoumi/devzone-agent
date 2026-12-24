package bootstrap

import (
	"regexp"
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
