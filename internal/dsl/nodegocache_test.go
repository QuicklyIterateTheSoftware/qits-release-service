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

// Each step has a temporary directory of its own (qits-5884), which goes with it. What
// steps share for speed is not in it: their caches are where they are, whatever it is.
func TestNoSharedCacheIsInTheStepsTemporaryDirectory(t *testing.T) {
	node, root := t.TempDir(), t.TempDir()
	var script strings.Builder
	script.WriteString("set -eu\n")
	for _, v := range StoreEnv {
		script.WriteString("export " + v.Name + "=\"" + v.Value + "\"\n")
	}
	script.WriteString(nodeGoCache + "env | grep -E '^(MAVEN|npm_|pnpm_|GO|XDG_|GRADLE_)' | sort\n")
	run := func(tmp string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", script.String())
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + tmp, RootEnv + "=" + root, NodeGoCacheEnv + "=" + node}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	first, second := run("/tmp/qits-step-first"), run("/tmp/qits-step-second")
	if first != second && run("/tmp/qits-step-first") != run("/tmp/qits-step-second") { // once more: midnight may have been between
		t.Errorf("two steps have different caches:\n%s\n%s", first, second)
	}
	for _, name := range []string{"GOMODCACHE=" + node, "GOCACHE=" + node, "pnpm_config_store_dir=" + root, "XDG_CACHE_HOME=" + root, "GRADLE_USER_HOME=" + root, "MAVEN_USER_HOME=" + root} {
		if !strings.Contains(first, name) {
			t.Errorf("no %s in\n%s", name, first)
		}
	}
	if strings.Contains(first, "/tmp/qits-step-first") {
		t.Errorf("a cache goes with its step:\n%s", first)
	}
}
