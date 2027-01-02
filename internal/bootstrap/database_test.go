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
