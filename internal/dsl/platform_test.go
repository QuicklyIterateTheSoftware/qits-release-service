package dsl

import (
	"os/exec"
	"strings"
	"testing"
)

func run(t *testing.T, dir, script string, env ...string) string {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The platform's checkout makes a worktree from the volume's one object
// store, moves it when the source moves, keeps untracked build output, and
// the tag checkout puts the fold at the release tag.
func TestCheckoutScripts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git is needed: ", err)
	}
	origin := t.TempDir()
	run(t, origin, "git init -q -b main . && echo 1 > f && git add f && git commit -qm one && git checkout -qb rel/x/fold")
	sha1 := run(t, origin, "git rev-parse HEAD")
	volume := t.TempDir()
	checkout := strings.ReplaceAll(platformScript("checkout.sh"), "/workspace", volume)
	wt := volume + "/fold"
	env := []string{"QITS_CI_REPOSITORY_URL=file://" + origin, "QITS_CI_BRANCH=rel/x/fold", "QITS_WORKTREE=" + wt}

	run(t, volume, checkout, append(env, "QITS_CI_SHA="+sha1)...)
	if got := run(t, wt, "git rev-parse HEAD"); got != sha1 {
		t.Fatalf("worktree at %s, want %s", got, sha1)
	}
	run(t, wt, "mkdir -p target && echo built > target/out")

	run(t, origin, "echo 2 > f && git commit -qam two && git tag 2026.1207.1")
	sha2 := run(t, origin, "git rev-parse HEAD")
	run(t, volume, checkout, append(env, "QITS_CI_SHA="+sha2)...)
	if got := run(t, wt, "git rev-parse HEAD && cat target/out"); got != sha2+"\nbuilt" {
		t.Fatalf("after the move: %q", got)
	}

	tag := platformScript("checkout-tag.sh")
	out := run(t, wt, tag, append(env, "QITS_VERSION=2026.1207.1")...)
	if !strings.Contains(out, "at the tag 2026.1207.1") || run(t, wt, "git describe --tags") != "2026.1207.1" {
		t.Fatalf("tag checkout: %s", out)
	}
}
