package archetypes

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Every test program names every block: one stays, hit when any test hit it.
func TestTheCoverProfileKeepsEachBlockOnce(t *testing.T) {
	merge := func(profile string) string {
		t.Helper()
		file, raw := filepath.Join(t.TempDir(), "go-cover.out"), filepath.Join(t.TempDir(), "go-cover.out")
		if err := os.WriteFile(raw, []byte(profile), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sh", "-c", "set -eu\n"+mergeGoCover+`merge_go_cover "$1" "$2"; merge_go_cover "$1.absent" "$2"; merge_go_cover "$2" "$2"`, "sh", raw, file).CombinedOutput(); err != nil || len(out) > 0 {
			t.Fatalf("%v: %s", err, out)
		}
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(raw); !os.IsNotExist(err) {
			t.Errorf("go's profile is still there: %v", err)
		}
		if left, _ := filepath.Glob(file + ".*"); len(left) > 0 {
			t.Errorf("it leaves %v", left)
		}
		return string(got)
	}
	got := merge("mode: set\nm/a.go:3.10,5.2 2 0\nm/b.go:1.1,2.2 1 1\nm/a.go:3.10,5.2 2 1\nm/b.go:1.1,2.2 1 0\nm/a.go:7.1,8.2 1 0\nm/a.go:7.1,8.2 1 0\n")
	if want := "mode: set\nm/a.go:3.10,5.2 2 1\nm/b.go:1.1,2.2 1 1\nm/a.go:7.1,8.2 1 0\n"; got != want {
		t.Errorf("merged to\n%s, want\n%s", got, want)
	}
	if got := merge("mode: set\n"); got != "mode: set\n" {
		t.Errorf("a profile without blocks became %q", got)
	}
}
