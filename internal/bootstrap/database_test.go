package bootstrap

import (
	"strings"
	"testing"
)

// A database without a replica keeps no logs for one: their disk cache counts as memory of the service.
func TestDatabasesKeepNoLogsForAReplica(t *testing.T) {
	rec, _, _, _ := installed(t)
	found := 0
	for name, obj := range rec.last {
		if strings.HasPrefix(name, "Cluster ") {
			found++
			if !strings.Contains(obj, `"wal_keep_size":"64MB"`) || !strings.Contains(obj, `"instances":1`) {
				t.Errorf("%s = %s", name, obj)
			}
		}
	}
	if found == 0 {
		t.Error("no database installed")
	}
	if got := singleInstance()["parameters"].(map[string]any)["wal_keep_size"]; got != "64MB" {
		t.Errorf("wal_keep_size = %v", got)
	}
}

// A component that asks for nothing is evicted first: these ones carry the way in to every service.
func TestThePlatformAsksForTheMemoryItUses(t *testing.T) {
	req := Request{Domain: "example.org", Issuer: IssuerSelfSigned}
	for _, name := range []string{"traefik", "cert-manager", "cloudnative-pg", "sso", "zitadel"} {
		m, _ := lookup(name)
		resources, _ := ModuleValues(m, req)["resources"].(map[string]any)
		requests, _ := resources["requests"].(map[string]any)
		if requests["memory"] == nil {
			t.Errorf("%s asks for no memory", name)
		}
	}
}
