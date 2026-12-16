package dsl

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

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
	cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + tmp + "/volume", "QITS_WORKTREE=" + tmp + "/volume/fold", "QITS_TOKEN=tok",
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
		{Publish, OwnerPlatform, false},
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
	cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + tmp, "QITS_WORKTREE=" + tmp + "/fold", "PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "ran") {
		t.Errorf("build step: %v\n%s", err, out)
	}
}

// A builtin that reads the worktree runs as a 0-MB platform step: this
// service's binary in the tools image, with no git credential. Any other
// builtin stays the builtin it is.
func TestToolStep(t *testing.T) {
	for builtin, command := range map[string]string{
		BuiltinLockfileOrigins: "check-lockfile-origins",
		BuiltinConsistency:     "check-application-consistency",
		BuiltinPactParity:      "check-pact-parity",
		BuiltinReports:         "collect-reports",
	} {
		b := PlanStep{Phase: Build, Name: "a check", Owner: OwnerPlatform, Builtin: builtin, Feature: "qits-3377", Always: true}
		s := ToolStep(b, "qits/build-images/release-tools:1")
		if s.Builtin != "" || s.Script != "exec qits-release-service "+command+"\n" || s.Image != "qits/build-images/release-tools:1" ||
			s.MemoryMB != 0 || s.LimitMB != FixedLimitMB || s.User != DefaultUser || s.Name != "a check" || s.Phase != Build || !s.Always || GitCredential(s) {
			t.Fatalf("%s: %+v", builtin, s)
		}
		if !strings.Contains(Render(s), "exec qits-release-service "+command) {
			t.Fatal(Render(s))
		}
	}
	other := PlanStep{Phase: Publish, Name: "unknown", Builtin: "no-such-builtin"}
	if s := ToolStep(other, "qits/build-images/release-tools:1"); s.Builtin != "no-such-builtin" || s.Image != "" {
		t.Fatalf("%+v", s)
	}
}

// A step takes the root of its volume from QITS_RELEASE_ROOT alone, and
// refuses one it does not take; no script names a root of its own.
func TestTheRootComesFromItsVariable(t *testing.T) {
	text := Render(PlanStep{Phase: Build, Owner: OwnerArchetype, Name: "b", Script: "echo ran"})
	if strings.Contains(text, "/workspace") {
		t.Fatalf("a rendered step names a root:\n%s", text)
	}
	for _, name := range []string{"checkout.sh", "submodule.sh", "qits-cli.sh", "deployed-pacts.sh"} {
		if strings.Contains(strings.ReplaceAll(platformScript(name), "QITS_RELEASE_ROOT", ""), "/workspace") {
			t.Errorf("%s names a root of its own", name)
		}
	}
	for _, root := range []string{"", "work", "/", "/work/", "/work/../x", "/work/.a", "/wo rk"} {
		cmd := exec.Command("bash", "-c", text)
		cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + root, "QITS_WORKTREE=" + root + "/fold", "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), RootEnv) {
			t.Errorf("the root %q: %v %s", root, err, out)
		}
	}
}

// The preparer runs up to four commands at once in one container, sharing
// /tmp. Each step writes its git credential helper into a directory of its
// own and removes the directory when it ends, so one step never rewrites
// the helper another is running ("Text file busy").
func TestConcurrentStepsKeepTheirOwnHelper(t *testing.T) {
	tmp := t.TempDir()
	probe := `echo "dir=$QITS_STEP_TMP"
[ "$GIT_CONFIG_VALUE_0" = "$QITS_STEP_TMP/git-credential" ] || { echo "git names another helper: $GIT_CONFIG_VALUE_0"; exit 1; }
i=0
while [ $i -lt 50 ]; do
  printf 'protocol=https\nhost=githost.example.org\n\n' | "$QITS_STEP_TMP/git-credential" get | grep -qx password=tok || exit 1
  i=$((i + 1))
done`
	text := strings.ReplaceAll(Render(PlanStep{Phase: Checkout, Name: "probe", Owner: OwnerRepository, Script: probe}), "/workspace", tmp+"/volume")
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	const steps = 4
	outs := make([]string, steps)
	errs := make([]error, steps)
	var wg sync.WaitGroup
	for i := range steps {
		wg.Go(func() {
			cmd := exec.Command("bash", "-c", text)
			cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + tmp + "/volume", "QITS_WORKTREE=" + tmp + "/volume/fold",
				"QITS_TOKEN=tok", "PATH=/usr/bin:/bin", "QITS_CI_REPOSITORY_URL=https://githost.example.org/git/p/r.git"}
			out, err := cmd.CombinedOutput()
			outs[i], errs[i] = string(out), err
		})
	}
	wg.Wait()
	dirs := map[string]bool{}
	for i := range steps {
		if errs[i] != nil {
			t.Fatalf("step %d: %v\n%s", i, errs[i], outs[i])
		}
		_, dir, _ := strings.Cut(strings.TrimSpace(outs[i]), "dir=")
		dir, _, _ = strings.Cut(dir, "\n")
		if !strings.HasPrefix(dir, "/tmp/qits-step.") || dirs[dir] {
			t.Fatalf("step %d: directory %q is not its own", i, dir)
		}
		dirs[dir] = true
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("step %d left %s behind: %v", i, dir, err)
		}
	}
}

// A runner that hands secrets as files (qits-3510): the git credential
// helper and the BuildKit prologue read the token and its subject from the
// files QITS_TOKEN_FILE and QITS_TOKEN_SUBJECT_FILE name, before any
// QITS_TOKEN of an older runner, and the prologue exports neither.
func TestTheTokenIsReadFromItsFile(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp+"/token", "tok-from-file", 0o400)
	write(t, tmp+"/subject", "sub-from-file", 0o400)
	run := func(s PlanStep, extra ...string) string {
		t.Helper()
		text := strings.ReplaceAll(Render(s), "/workspace", tmp+"/volume")
		text = strings.ReplaceAll(text, "/tmp/qits-client-", tmp+"/qits-client-")
		text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
		cmd := exec.Command("bash", "-c", text)
		cmd.Env = append([]string{"QITS_DOMAIN=example.org", RootEnv + "=" + tmp + "/volume", "QITS_WORKTREE=" + tmp + "/volume/fold",
			"QITS_TOKEN=stale", "QITS_TOKEN_FILE=" + tmp + "/token", "QITS_TOKEN_SUBJECT_FILE=" + tmp + "/subject", "PATH=/usr/bin:/bin",
			"QITS_CI_REPOSITORY_URL=https://githost.example.org/git/p/r.git"}, extra...)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=githost.example.org\n\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	out := run(PlanStep{Phase: Checkout, Name: "t", Owner: OwnerPlatform, Script: GitCredentialHelper + " get\n"})
	if !strings.Contains(out, "username=sub-from-file\npassword=tok-from-file\n") {
		t.Fatalf("the helper did not answer from the files:\n%s", out)
	}
	out = run(PlanStep{Phase: Build, Name: "t", Owner: OwnerPlatform, Buildkit: true,
		Script: "cat " + tmp + "/qits-client-id; echo; cat " + tmp + "/qits-client-secret; echo; env | grep -c '^QITS_TOKEN=' || true\n"},
		"BUILDKIT_HOST=tcp://buildkit:1234")
	if !strings.HasPrefix(out, "sub-from-file\ntok-from-file\n") {
		t.Fatalf("the BuildKit prologue did not read the files:\n%s", out)
	}
	// Without a file, the variable of an older runner.
	out = run(PlanStep{Phase: Checkout, Name: "t", Owner: OwnerPlatform, Script: "qits_token; echo; QITS_TOKEN_FILE= qits_token; echo\n"})
	if !strings.Contains(out, "tok-from-file\nstale\n") {
		t.Fatalf("qits_token:\n%s", out)
	}
}
