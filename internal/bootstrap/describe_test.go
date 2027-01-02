package bootstrap

import (
	"slices"
	"strings"
	"testing"
)

// The console shows what this file says: it must match the modules and the roles the agent creates.
func TestDescriptionsMatchModulesAndRoles(t *testing.T) {
	if len(descriptions) != len(catalog) {
		t.Fatalf("%d descriptions for %d modules", len(descriptions), len(catalog))
	}
	described := map[string]string{}
	for _, d := range descriptions {
		if d.Offered && (!d.Service || !erasable(d.Name)) {
			t.Errorf("%s: only a service that can be uninstalled may be offered", d.Name)
		}
		if d.Secret != "" && !strings.HasPrefix(d.Secret, d.Namespace+"/") {
			t.Errorf("%s: secret %q outside its namespace", d.Name, d.Secret)
		}
		for _, r := range d.Roles {
			if !slices.Contains([]string{"read", "use", "administer"}, r.Level) {
				t.Errorf("%s: level %q", d.Name, r.Level)
			}
			described[r.Key] = d.Name
		}
	}
	want := map[string]string{gitlabRole.Key: "gitlab", grafanaRole.Key: "monitoring"}
	for _, r := range nexusRoles {
		want[r.Key] = "nexus"
	}
	for role, module := range want {
		if described[role] != module {
			t.Errorf("role %s opens %s, described under %q", role, module, described[role])
		}
	}
}

func TestDescriptionsRefuseAGap(t *testing.T) {
	for name, raw := range map[string]string{
		"missing module": "traefik: {title: a, about: {fr: a, en: a}}\n",
		"unknown key":    "traefik: {titel: a}\n",
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: accepted", name)
				}
			}()
			mustDescriptions([]byte(raw))
		}()
	}
}

// The console counts once the services that sleep in turn: each one must say so. Those that only a person puts to sleep
// count in full.
func TestTheCatalogTellsWhichServicesSleep(t *testing.T) {
	for _, d := range descriptions {
		if want := sleepsAlone(d.Name); d.CanSleep != want {
			t.Errorf("%s: canSleep = %t, want %t", d.Name, d.CanSleep, want)
		}
	}
}
