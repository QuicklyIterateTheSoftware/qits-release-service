package dsl

import (
	"os"
	"os/exec"
	"path/filepath"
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

// lockfileCheck runs the lockfile origin check in a tree of the given files.
func lockfileCheck(t *testing.T, files map[string]string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(content, "->"); ok {
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", platformScript("lockfile-origins.sh"))
	cmd.Dir = dir
	cmd.Env = []string{"QITS_DOMAIN=example.org", "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const (
	npmClean = `{"packages": {
  "": {"name": "x"},
  "node_modules/a": {"version": "1.0.0", "resolved": "https://mirror.qits.example.org/npm/npmjs/a/-/a-1.0.0.tgz"},
  "node_modules/@qits/b": {"version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npm/@qits/b/-/b-1.0.0.tgz"},
  "node_modules/c": {"resolved": "packages/c", "link": true}
}}`
	npmBad = `{"packages": {"node_modules/a": {"resolved":"https://registry.npmjs.org/a/-/a-1.0.0.tgz"}}}`
	// The estate's pnpm lockfiles carry integrity only; a deprecation text
	// with an address and a package named repo are no origins.
	pnpmClean = `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      repo:
        specifier: ^1.0.0
        version: 1.0.0
packages:
  a@1.0.0:
    resolution: {integrity: sha512-abc}
    deprecated: 'Use b instead. See https://example.com/why.'
  b@1.0.0:
    resolution: {integrity: sha512-def, tarball: https://mirror.qits.example.org/npm/npmjs/b/-/b-1.0.0.tgz}
  c@file:c.tgz:
    resolution: {integrity: sha512-ghi, tarball: file:c.tgz}
  d@1.0.0:
    resolution:
      tarball: 'https://registry.qits.example.org/artifacts/npm/npm/d/-/d-1.0.0.tgz'
snapshots:
  repo@1.0.0: {}
  x@1.0.0:
    dependencies:
      repo: 1.0.0
`
)

// The lockfile origin check reads npm and pnpm lockfiles, refuses any it
// cannot read, and leaves the pruned directories alone.
func TestLockfileOrigins(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  []string // empty: the check passes
	}{
		{"no lockfiles", map[string]string{"README": "x"}, nil},
		{"clean npm", map[string]string{"package-lock.json": npmClean}, nil},
		{"bad npm origin", map[string]string{"package-lock.json": npmBad},
			[]string{"./package-lock.json resolves 1 package(s)", "https://registry.npmjs.org/a/-/a-1.0.0.tgz"}},
		{"npm origin that holds the registry as a prefix", map[string]string{"package-lock.json": `{"resolved": "https://registry.qits.example.org.evil.net/a.tgz"}`},
			[]string{"registry.qits.example.org.evil.net"}},
		{"npm git dependency", map[string]string{"package-lock.json": `{"resolved": "git+ssh://git@github.com/x/y.git#abc"}`},
			[]string{"git+ssh://git@github.com/x/y.git#abc"}},
		{"bad npm-shrinkwrap origin", map[string]string{"npm-shrinkwrap.json": npmBad},
			[]string{"./npm-shrinkwrap.json resolves 1 package(s)"}},
		{"clean pnpm", map[string]string{"pnpm-lock.yaml": pnpmClean}, nil},
		{"bad pnpm tarball", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {integrity: sha512-x, tarball: https://registry.npmjs.org/a/-/a-1.0.0.tgz}\n"},
			[]string{"./pnpm-lock.yaml resolves 1 package(s)", "https://registry.npmjs.org/a/-/a-1.0.0.tgz"}},
		{"bad pnpm tarball, block style and quoted", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution:\n      tarball: \"https://evil.example.com/a.tgz\"\n"},
			[]string{"https://evil.example.com/a.tgz"}},
		{"pnpm git dependency over https", map[string]string{"pnpm-lock.yaml": "packages:\n  y@git+https://github.com/x/y.git#abc:\n    resolution: {commit: abc, repo: https://github.com/x/y.git, type: git}\n"},
			[]string{"https://github.com/x/y.git"}},
		{"pnpm git dependency over ssh", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {commit: abc, repo: git@github.com:x/y.git, type: git}\n"},
			[]string{"git@github.com:x/y.git"}},
		{"yarn.lock present", map[string]string{"package-lock.json": npmClean, "yarn.lock": "a@^1:\n  resolved \"https://registry.yarnpkg.com/a\"\n"},
			[]string{"./yarn.lock is a lockfile this check cannot read"}},
		{"bun.lock present", map[string]string{"web/bun.lock": "{}"}, []string{"./web/bun.lock is a lockfile this check cannot read"}},
		{"bun.lockb present", map[string]string{"bun.lockb": "\x00"}, []string{"./bun.lockb is a lockfile this check cannot read"}},
		{"nested lockfiles", map[string]string{"package-lock.json": npmClean, "service/src/main/webui/package-lock.json": npmBad, "libs/ui/pnpm-lock.yaml": "resolution: {tarball: http://evil.example.com/u.tgz}\n"},
			[]string{"./service/src/main/webui/package-lock.json resolves", "./libs/ui/pnpm-lock.yaml resolves", "http://evil.example.com/u.tgz"}},
		{"pruned directories", map[string]string{"package-lock.json": npmClean, "node_modules/a/package-lock.json": npmBad, "target/test/yarn.lock": "x", ".git/pnpm-lock.yaml": "resolution: {tarball: https://evil.example.com/a.tgz}\n", "web/node_modules/b/bun.lock": "{}"}, nil},
		{"a linked lockfile is read", map[string]string{"elsewhere/lock.json": npmBad, "package-lock.json": "->elsewhere/lock.json"},
			[]string{"./package-lock.json resolves 1 package(s)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := lockfileCheck(t, c.files)
			if len(c.want) == 0 {
				if err != nil {
					t.Fatalf("refused: %v\n%s", err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("passed, want a refusal\n%s", out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q\n%s", w, out)
				}
			}
			if !strings.Contains(out, "no lockfile is rewritten on this platform") {
				t.Errorf("output lacks the advice\n%s", out)
			}
		})
	}
}
