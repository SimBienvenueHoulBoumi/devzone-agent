package main

import (
	"slices"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		name, pinned, hold string
		published          []string
		want               string
		fails              bool
	}{
		{"newer", "19.6.4", "", []string{"19.6.4", "19.10.1", "19.9.8"}, "- **x**: 19.6.4 → 19.10.1", false},
		{"up to date", "v1.21.3", "", []string{"v1.21.3", "v1.20.9"}, "", false},
		{"prereleases do not count", "1.0.0", "", []string{"1.0.0", "2.0.0-rc.1"}, "", false},
		{"nothing published", "1.0.0", "", nil, "", true},
		{"only prereleases", "1.0.0", "", []string{"2.0.0-rc.1"}, "", true},
		{"bad pin", "latest", "", []string{"1.0.0"}, "", true},
		{"held", "v1.21.3", "1.22.0", []string{"v1.21.3", "v1.22.0", "v1.23.1"}, "", false},
		{"fix of a held version", "v1.21.3", "1.22.0", []string{"v1.21.4", "v1.22.0"}, "- **x**: v1.21.3 → v1.21.4", false},
		{"bad hold", "1.0.0", "later", []string{"1.0.0"}, "", true},
	} {
		got, err := compare("x", c.pinned, c.hold, c.published)
		if got != c.want || (err != nil) != c.fails {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}

func TestImageVersionsKeepStableTags(t *testing.T) {
	gitlab := []byte(`{"results":[{"name":"19.6.4-ce.0"},{"name":"19.7.0-rc42.ce.0"},{"name":"latest"}]}`)
	if got, err := imageVersions(gitlab, "-ce.0"); err != nil || !slices.Equal(got, []string{"19.6.4"}) {
		t.Errorf("gitlab: %v, %v", got, err)
	}
	nexus := []byte(`{"results":[{"name":"3.99.3-ubi"},{"name":"3.99.3-java21-ubi"}]}`)
	if got, err := imageVersions(nexus, "-ubi"); err != nil || !slices.Equal(got, []string{"3.99.3"}) {
		t.Errorf("nexus: %v, %v", got, err)
	}
	if _, err := imageVersions([]byte("<html>"), "-ce.0"); err == nil {
		t.Error("an unreadable page must be an error")
	}
}

func TestChartVersions(t *testing.T) {
	index := []byte("entries:\n  a:\n    - version: 1.2.0\n    - version: 1.1.0\n  b:\n    - version: 9.0.0\n")
	if got, err := chartVersions(index, "a"); err != nil || !slices.Equal(got, []string{"1.2.0", "1.1.0"}) {
		t.Errorf("%v, %v", got, err)
	}
}

func TestHoldsNameAModuleAndSayWhy(t *testing.T) {
	modules := map[string]bool{}
	for _, m := range bootstrap.Catalog() {
		modules[m.Name] = true
	}
	for name, hold := range bootstrap.Holds() {
		if !modules[name] || hold.From == "" || hold.Why == "" {
			t.Errorf("%s: %+v", name, hold)
		}
	}
}
