package dsl

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The node's Go cache is used where the runner gives one that can be written,
// else the request's own.
func TestAStepUsesTheNodesGoCacheOfTheDay(t *testing.T) {
	node := t.TempDir()
	run := func(cache string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\nGOMODCACHE=own GOCACHE=own\n"+nodeGoCache+`echo "$GOMODCACHE $GOCACHE${pnpm_config_cache_dir:+ $pnpm_config_cache_dir}"`)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), NodeGoCacheEnv + "=" + cache}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	before := time.Now().UTC().Format("20060102")
	got := run(node)
	day := node + "/" + time.Now().UTC().Format("20060102")
	want := func(day string) string { return day + "/mod " + day + "/build " + day + "/pnpm\n" }
	if got != want(day) && got != want(node+"/"+before) {
		t.Errorf("with a cache: %q", got)
	}
	if got := run(""); got != "own own\n" {
		t.Errorf("without one: %q", got)
	}
	if got := run("/dev/null"); !strings.Contains(got, "cannot be written") || !strings.HasSuffix(got, "own own\n") {
		t.Errorf("with one that cannot be written: %q", got)
	}
	if !strings.Contains(Render(PlanStep{Phase: Build, Name: "t", Owner: OwnerArchetype, Script: "true"}), nodeGoCache) {
		t.Error("a step does not ask for it")
	}
}
