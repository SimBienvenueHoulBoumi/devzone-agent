package bootstrap

import (
	"regexp"
	"slices"
	"strconv"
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

// The published flaws of each application: a pin below the fix must not come back.
func TestGitLabAndNexusCarryTheirSecurityFixes(t *testing.T) {
	for app, c := range map[string]struct {
		pattern string
		fixed   [3]int
	}{
		"gitlab": {`^(\d+)\.(\d+)\.(\d+)-ce\.0$`, [3]int{19, 6, 4}},
		"nexus":  {`^(\d+)\.(\d+)\.(\d+)-ubi$`, [3]int{3, 99, 0}},
	} {
		m := regexp.MustCompile(c.pattern).FindStringSubmatch(appVersion(app))
		if m == nil {
			t.Errorf("%s: unexpected tag %q", app, appVersion(app))
			continue
		}
		var got [3]int
		for i := range got {
			got[i], _ = strconv.Atoi(m[i+1])
		}
		if slices.Compare(got[:], c.fixed[:]) < 0 {
			t.Errorf("%s: %v is older than the security fix %v", app, got, c.fixed)
		}
	}
}

func TestNexusRunsThePinnedImage(t *testing.T) {
	image, _ := nexusValues(Request{Domain: "devzone.test"})["image"].(map[string]any)
	if image["tag"] != appVersion("nexus") {
		t.Errorf("image = %v", image)
	}
}
