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

// renderedCredential runs a rendered checkout step whose script is probe, with
// the volume and the helper in temporary directories.
func renderedCredential(t *testing.T, repoURL, probe string) (string, error) {
	t.Helper()
	tmp := t.TempDir()
	s := PlanStep{Phase: Checkout, Name: "probe", Owner: OwnerRepository, Script: probe}
	text := strings.ReplaceAll(Render(s), "/workspace", tmp+"/volume")
	text = strings.ReplaceAll(text, GitCredentialHelper, tmp+"/helper")
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = []string{"QITS_DOMAIN=example.org", "QITS_WORKTREE=" + tmp + "/wt", "QITS_TOKEN=tok",
		"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "HELPER=" + tmp + "/helper"}
	if repoURL != "" {
		cmd.Env = append(cmd.Env, "QITS_CI_REPOSITORY_URL="+repoURL)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The git credential helper answers for the githost of QITS_CI_REPOSITORY_URL
// and nobody else: git asks it only for that host, and the helper itself stays
// silent for any other protocol, host or port.
func TestGitCredentialIsScopedToTheGithost(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git is needed: ", err)
	}
	cases := []struct {
		protocol, host string
		answers        bool
	}{
		{"https", "githost.example.org", true},
		{"https", "evil.example.org", false},
		{"https", "githost.example.org.evil.net", false},
		{"https", "evilgithost.example.org", false},
		{"https", "x.githost.example.org", false},
		{"https", "githost.example.org:8443", false},
		{"https", "githost.example.org:443", false},
		{"http", "githost.example.org", false},
		{"https", "", false},
	}
	for _, c := range cases {
		input := "protocol=" + c.protocol + "\nhost=" + c.host + "\n\n"
		// The helper alone, as git runs it.
		probe := "printf '" + strings.ReplaceAll(input, "\n", `\n`) + "' | \"$HELPER\" get; echo \"exit=$?\""
		out, err := renderedCredential(t, "https://githost.example.org/git/p/r.git", probe)
		if err != nil {
			t.Fatalf("%s://%s: %v\n%s", c.protocol, c.host, err, out)
		}
		if got := strings.Contains(out, "password=tok"); got != c.answers || !strings.Contains(out, "exit=0") {
			t.Errorf("helper for %s://%s: answers %v, want %v\n%s", c.protocol, c.host, got, c.answers, out)
		}
		if !c.answers && strings.Contains(out, "username=") {
			t.Errorf("helper for %s://%s says a username:\n%s", c.protocol, c.host, out)
		}
		// git itself, with the step's config: only the githost gets the helper.
		probe = "printf '" + strings.ReplaceAll(input, "\n", `\n`) + "' | git credential fill 2>&1 || echo \"git refused\""
		out, err = renderedCredential(t, "https://githost.example.org/git/p/r.git", probe)
		if err != nil {
			t.Fatalf("git %s://%s: %v\n%s", c.protocol, c.host, err, out)
		}
		if got := strings.Contains(out, "password=tok"); got != c.answers {
			t.Errorf("git credential fill for %s://%s: answers %v, want %v\n%s", c.protocol, c.host, got, c.answers, out)
		}
	}
	// The config key names the githost: git looks the helper up for it alone.
	out, err := renderedCredential(t, "https://githost.example.org:8443/git/p/r.git",
		"git config --get-urlmatch credential.helper https://githost.example.org:8443/x; echo \"other=$(git config --get-urlmatch credential.helper https://githost.example.org/x)\"")
	if err != nil || !strings.Contains(out, "helper\nother=\n") {
		t.Errorf("config scope with a port: %v\n%s", err, out)
	}
}

// A step that would get the credential stops when the githost address is
// missing, not https, or not a plain host.
func TestGitCredentialRefusesABadGithost(t *testing.T) {
	cases := map[string]string{
		"":                                   "told no QITS_CI_REPOSITORY_URL",
		"http://githost.example.org/git/p/r": "not an https:// address",
		"file:///srv/git/r":                  "not an https:// address",
		"ssh://git@githost.example.org/r":    "not an https:// address",
		"https://user@githost.example.org/r": "no plain host[:port]",
		"https:///git/r":                     "no plain host[:port]",
		"https://githost.example.org:/r":     "no plain host[:port]",
		"https://githost.example.org:x1/r":   "no plain host[:port]",
		"https://githost.example.org';x/r":   "no plain host[:port]",
		"https://githost.example.org?x=1":    "no plain host[:port]",
	}
	for url, want := range cases {
		out, err := renderedCredential(t, url, "echo ran")
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "ran") {
			t.Errorf("%q: %v, want a refusal %q\n%s", url, err, want, out)
		}
	}
}

// Dependency and build steps, and the declared publish steps, get no helper;
// checkout steps and the platform's publish steps do.
func TestGitCredentialOnlyWhereGitReachesTheGithost(t *testing.T) {
	cases := []struct {
		phase Phase
		owner Owner
		want  bool
	}{
		{Checkout, OwnerPlatform, true},
		{Checkout, OwnerArchetype, true},
		{Checkout, OwnerRepository, true},
		{Dependencies, OwnerPlatform, false},
		{Dependencies, OwnerArchetype, false},
		{Build, OwnerArchetype, false},
		{Build, OwnerPlatform, false},
		{Publish, OwnerPlatform, true},
		{Publish, OwnerArchetype, false},
		{Publish, OwnerRepository, false},
	}
	for _, c := range cases {
		s := PlanStep{Phase: c.phase, Owner: c.owner, Name: "s", Script: "true"}
		text := Render(s)
		if got := GitCredential(s); got != c.want || strings.Contains(text, GitCredentialHelper) != c.want {
			t.Errorf("%s/%s: credential %v, want %v", c.phase, c.owner, got, c.want)
		}
	}
	// A step without the helper runs without QITS_CI_REPOSITORY_URL.
	tmp := t.TempDir()
	text := strings.ReplaceAll(Render(PlanStep{Phase: Build, Owner: OwnerArchetype, Name: "b", Script: "echo ran"}), "/workspace", tmp)
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = []string{"QITS_DOMAIN=example.org", "QITS_WORKTREE=" + tmp + "/wt", "PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "ran") {
		t.Errorf("build step: %v\n%s", err, out)
	}
}
