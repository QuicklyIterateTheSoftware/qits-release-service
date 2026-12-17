package dsl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A step in a request's container whose store borrows objects the
// container does not see stops before its script, with LacksBorrowedExit
// and the note (qits-4030): on 2026-12-16 qplam-rr-47's container on
// ws-proof lacked /qits-node-git/<project>/<name>.git/objects, and every
// golden-recordings run failed on a git read. The preparer, told
// QITS_NODE_GIT_MIRROR, is never stopped by it.
func TestAStepStopsWhenItsContainerLacksTheBorrowedObjects(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "fold")
	info := filepath.Join(root, "git", "objects", "info")
	for _, d := range []string{wt, info} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(root, "ran")
	step := PlanStep{Phase: Build, Owner: OwnerArchetype, Name: "golden recordings", Script: "touch " + ran + "\n"}
	// The node mirror's mount, under a directory of the test's own.
	node := t.TempDir()
	text := strings.ReplaceAll(Render(step), "/workspace", root)
	text = strings.ReplaceAll(text, NodeGitDir+"/", node+NodeGitDir+"/")
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	run := func(env ...string) (int, string) {
		t.Helper()
		_ = os.Remove(ran)
		cmd := exec.Command("bash", "-c", text)
		cmd.Env = append([]string{"QITS_DOMAIN=example.org", RootEnv + "=" + root, "QITS_WORKTREE=" + wt, "PATH=/usr/bin:/bin"}, env...)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), string(out)
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0, string(out)
	}
	ranScript := func() bool { _, err := os.Stat(ran); return err == nil }
	mirror := node + NodeGitDir + "/p/r.git/objects"
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(mirror+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != LacksBorrowedExit || !strings.Contains(out, LacksBorrowedNote) || ranScript() {
		t.Fatalf("a container without the borrowed objects: %d %v\n%s", code, ranScript(), out)
	}
	if code, out := run("QITS_NODE_GIT_MIRROR=/qits-node-git"); code != 0 || !ranScript() {
		t.Fatalf("the preparer: %d\n%s", code, out)
	}
	if err := os.MkdirAll(mirror, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 0 || !ranScript() {
		t.Fatalf("a container that sees them: %d\n%s", code, out)
	}
	// A line that is no mount of the node mirror is left to git.
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(filepath.Join(root, "elsewhere", "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 0 || !ranScript() {
		t.Fatalf("a line outside the mirror: %d\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(info, "alternates")); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 0 || !ranScript() {
		t.Fatalf("a store that borrows nothing: %d\n%s", code, out)
	}
}

// The path a step names is acted on only under the node mirror's mount.
func TestLacksBorrowedNamesOnlyAMountOfTheNodeMirror(t *testing.T) {
	for log, want := range map[string]string{
		"x\n" + LacksBorrowedNote + " (/qits-node-git/p/r.git/objects); it is made again\n": "/qits-node-git/p/r.git/objects",
		LacksBorrowedNote + " (/elsewhere/r.git/objects); it is made again":                 "",
		LacksBorrowedNote + " (/qits-node-git/../etc/r.git/objects); it is made again":      "",
		LacksBorrowedNote + " (/qits-node-git/p/r.git/hooks); it is made again":             "",
		"it exited with 76": "",
	} {
		got, ok := LacksBorrowed(log)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", log, got, ok)
		}
	}
}
