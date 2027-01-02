package pagecache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const header = "Filename Type Size Used Priority\n"

// machine writes a cgroup tree with the given files of the pods' group, and a list of swap spaces.
func machine(t *testing.T, group string, files map[string]string, swaps string) (root, swapsFile string) {
	t.Helper()
	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, group), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(root, group, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	swapsFile = filepath.Join(root, "swaps")
	if err := os.WriteFile(swapsFile, []byte(swaps), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, swapsFile
}

func TestFreeAsksForThreeQuartersOfTheCacheWithoutSwap(t *testing.T) {
	for _, group := range []string{"kubepods.slice", "kubepods"} {
		root, swaps := machine(t, group, map[string]string{
			"memory.stat": "anon 999999\nactive_file 3000\ninactive_file 1000\nslab 5\n", "memory.reclaim": ""}, header)
		if _, err := Free(root, swaps); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(root, group, "memory.reclaim")); string(got) != "3000 swappiness=0" {
			t.Errorf("%s: asked %q", group, got)
		}
	}
}

func TestFreeLeavesASystemThatCannotDoItAlone(t *testing.T) {
	root, swaps := machine(t, "kubepods.slice", map[string]string{"memory.stat": "active_file 3000\n"}, header)
	if _, err := Free(root, swaps); !errors.Is(err, ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
	root, swaps = machine(t, "kubepods.slice", map[string]string{"memory.stat": "active_file 0\n", "memory.reclaim": ""}, header)
	if freed, err := Free(root, swaps); freed != 0 || err != nil {
		t.Errorf("no cache: %d, %v", freed, err)
	}
}

// Without the argument of recent kernels, swap would receive the memory of the programs.
func TestSwapIsSeen(t *testing.T) {
	const disk = header + "/swapfile file 100 0 -2\n"
	for name, tc := range map[string]struct {
		files map[string]string
		swaps string
		want  bool
	}{
		"none":                {nil, header, false},
		"on":                  {nil, disk, true},
		"on, refused to pods": {map[string]string{"memory.swap.max": "0\n"}, disk, false},
		"on, allowed to pods": {map[string]string{"memory.swap.max": "max\n"}, disk, true},
	} {
		root, swaps := machine(t, "kubepods", tc.files, tc.swaps)
		if got := swapping(filepath.Join(root, "kubepods"), swaps); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if !swapping(t.TempDir(), "/nonexistent") {
		t.Error("unknown swap taken for none")
	}
}
