package dsl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// go builds in the container's directory in memory, where there is one: a
// step removes its own when it ends, and what a killed one left.
func TestGoBuildsInMemoryAndLeavesNothingThere(t *testing.T) {
	dir := t.TempDir()
	left := filepath.Join(dir, "step.999999999")
	alive := filepath.Join(dir, "step.1")
	for _, d := range []string{left, alive} {
		if err := os.MkdirAll(d+"/go-build1", 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(where string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\n"+stepTmpPrologue+goTmp+`echo "${GOTMPDIR:-none}"; [ -z "${GOTMPDIR:-}" ] || : > "$GOTMPDIR/x"`)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), GoTmpEnv + "=" + where}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	got := run(dir)
	if !strings.HasPrefix(got, dir+"/step.") {
		t.Fatalf("go builds in %q", got)
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Errorf("the step's own directory stays: %v", err)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("what a killed step left stays: %v", err)
	}
	for _, where := range []string{"", dir + "/absent"} {
		if got := run(where); got != "none" {
			t.Errorf("without one (%q): %q", where, got)
		}
	}
	if !strings.Contains(Render(PlanStep{Phase: Build, Name: "t", Owner: OwnerArchetype, Script: "true"}), goTmp) {
		t.Error("a step does not ask for it")
	}
}
