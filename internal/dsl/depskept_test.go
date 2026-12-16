package dsl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A keyed dependency step told its key did not change fetches nothing only
// while what its last good run left is all in the worktree (qits-3976):
// qlana-rr-49's fold skipped "npm packages" for an unchanged lockfile while
// its node_modules had lost .bin, and the build failed "prettier: not found".
func TestAKeyedDependencyStepFetchesWhatIsGone(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "fold")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(root, "runs")
	script := "echo run >> " + ran + "\n" +
		"[ ! -f fail ] || exit 3\n" +
		"mkdir -p node_modules/.bin node_modules/prettier sub/node_modules/x\n" +
		"touch node_modules/prettier/index.js sub/node_modules/x/y\n" +
		"ln -sf ../prettier/index.js node_modules/.bin/prettier\n"
	step := PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "npm packages", Key: []string{"package-lock.json"}, Script: script}
	text := strings.ReplaceAll(Render(step), "/workspace", root)
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	runs := func() int {
		b, _ := os.ReadFile(ran)
		return strings.Count(string(b), "run")
	}
	step1 := func(kept bool) (string, error) {
		t.Helper()
		cmd := exec.Command("bash", "-c", text)
		cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + root, "QITS_WORKTREE=" + wt, "PATH=/usr/bin:/bin"}
		if kept {
			cmd.Env = append(cmd.Env, DepsKeptEnv+"=1")
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	mark := filepath.Join(root, "state", "deps", "fold", StepDigest(step))

	// No mark yet (a new volume, or a run before qits-3976): it fetches.
	if out, err := step1(true); err != nil || runs() != 1 {
		t.Fatalf("first run: %v %d\n%s", err, runs(), out)
	}
	if b, err := os.ReadFile(mark); err != nil || !strings.Contains(string(b), "./node_modules/.bin/prettier") ||
		!strings.Contains(string(b), "./sub/node_modules/x/y") {
		t.Fatalf("mark: %v\n%s", err, b)
	}
	// Everything still there: nothing is fetched.
	if out, err := step1(true); err != nil || runs() != 1 || !strings.Contains(out, "nothing is fetched") {
		t.Fatalf("kept run: %v %d\n%s", err, runs(), out)
	}
	// Something more in node_modules (a build's cache) changes nothing.
	if err := os.MkdirAll(filepath.Join(wt, "node_modules", ".vite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := step1(true); err != nil || runs() != 1 {
		t.Fatalf("a cache added: %v %d\n%s", err, runs(), out)
	}
	// .bin gone, as on qlana-rr-49: it fetches again, naming what is gone.
	if err := os.RemoveAll(filepath.Join(wt, "node_modules", ".bin")); err != nil {
		t.Fatal(err)
	}
	if out, err := step1(true); err != nil || runs() != 2 || !strings.Contains(out, "./node_modules/.bin") {
		t.Fatalf("after .bin went: %v %d\n%s", err, runs(), out)
	}
	if _, err := os.Stat(filepath.Join(wt, "node_modules", ".bin", "prettier")); err != nil {
		t.Fatal(err)
	}
	// Not told its key is unchanged: it fetches.
	if out, err := step1(false); err != nil || runs() != 3 {
		t.Fatalf("key changed: %v %d\n%s", err, runs(), out)
	}
	// A run that fails leaves no mark, so the next one fetches.
	if err := os.WriteFile(filepath.Join(wt, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := step1(false); err == nil || runs() != 4 {
		t.Fatalf("a failing run: %v %d\n%s", err, runs(), out)
	}
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Fatalf("a failed run left its mark: %v", err)
	}
	os.Remove(filepath.Join(wt, "fail"))
	if out, err := step1(true); err != nil || runs() != 5 {
		t.Fatalf("after a failed run: %v %d\n%s", err, runs(), out)
	}

	// A step with no key is not wrapped.
	if strings.Contains(Render(PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "x", Script: "true"}), DepsKeptEnv) {
		t.Fatal("a step with no key checks a mark")
	}
}
