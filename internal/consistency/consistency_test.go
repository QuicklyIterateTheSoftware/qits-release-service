package consistency

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cases of qits-ci's CiReleaseConsistencyTest, on the same files.

const repo = "qits-foo-service"

// release is a java-service's release.yml: one docker entry and, unless
// contracts is "", a contracts section naming it.
func release(image, contracts string) []byte {
	s := "archetype: java-service\nartifacts:\n  - { type: docker, name: " + image + ", sbom: .sbom/sbom.json }\n"
	if contracts != "" {
		s += "contracts:\n  application: " + contracts + "\n  golden-masters: { from: golden-masters/, packages: [maven] }\n"
	}
	return []byte(s)
}

func deployments(application string) []byte {
	s := "# how this deploys\n"
	if application != "" {
		s += "application: " + application + "\n"
	}
	return []byte(s + "routes: /foo\n")
}

func refusal(t *testing.T, rel, dep []byte) string {
	t.Helper()
	r, err := Refusal(repo, rel, dep)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTheRule(t *testing.T) {
	cases := []struct {
		name     string
		rel, dep []byte
		want     string
	}{
		{"matching names pass", release("qits/foo", "foo"), deployments("foo"), ""},
		{"a mismatched docker name is refused naming both values", release("qits/foo", ""), deployments("bar"),
			"release.yml's docker artifact is `qits/foo` but deployments.yml's application is `bar`: they must move together (qits/bar)"},
		{"a mismatched contracts application is refused naming both values", release("qits/bar", "foo"), deployments("bar"),
			"release.yml's contracts application is `foo` but deployments.yml's application is `bar` and the repository is " +
				"`qits-foo-service`: it must be one of them (bar or qits-foo-service)"},
		{"a contracts application naming the repository passes", release("qits/bar", "qits-foo-service"), deployments("bar"), ""},
		{"a contracts application naming the served host passes", release("qits/bar", "qits-githost"),
			append(deployments("bar"), "host: githost\n"...), ""},
		{"a contracts application naming another host is refused naming the host", release("qits/bar", "qits-other"),
			append(deployments("bar"), "host: githost\n"...),
			"release.yml's contracts application is `qits-other` but deployments.yml's application is `bar` and the repository is " +
				"`qits-foo-service` and its host names `qits-githost`: it must be one of them (bar or qits-foo-service or qits-githost)"},
		{"an absent application is the repository name", release("qits/qits-foo-service", "qits-foo-service"), deployments(""), ""},
		{"an absent application refuses another image, saying where it came from", release("qits/foo", ""), deployments(""),
			"release.yml's docker artifact is `qits/foo` but deployments.yml's application is `qits-foo-service` (the repository " +
				"name: it declares no `application:`): they must move together (qits/qits-foo-service)"},
		{"a repository with no deployments.yml is skipped", release("qits/anything", "anything"), nil, ""},
		{"a release.yml with no docker artifact compares what it declares",
			[]byte("archetype: daemon\nartifacts:\n  - { type: daemon, name: qits-foo-daemon, sbom: out/sbom.json }\n"), deployments("bar"), ""},
		{"a release.yml declaring nothing", []byte("archetype: java-service\n"), deployments("bar"), ""},
		{"an unreadable deployments.yml is not this check's refusal", release("qits/foo", ""), []byte("application: [unclosed\n"), ""},
		{"a deployments.yml that is no mapping is not this check's refusal", release("qits/foo", ""), []byte("- a\n- b\n"), ""},
		{"an empty deployments.yml names no application", release("qits/qits-foo-service", ""), []byte(""), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := refusal(t, c.rel, c.dep); got != c.want {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestBothMismatchesAreNamedInOneRefusal(t *testing.T) {
	r := refusal(t, release("qits/foo", "foo"), deployments("bar"))
	if !strings.Contains(r, "docker artifact is `qits/foo`") || !strings.Contains(r, "contracts application is `foo`") || !strings.Contains(r, "; ") {
		t.Fatal(r)
	}
}

func TestAReleaseYmlThatDoesNotParseIsAnError(t *testing.T) {
	if _, err := Refusal(repo, []byte("artifacts: [unclosed\n"), deployments("bar")); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Fatal(err)
	}
	if _, err := Refusal(repo, []byte("artifacts: [a, b]\n"), deployments("bar")); err == nil {
		t.Fatal("artifacts that are no mappings were read")
	}
}

// The command reads the fold's two files in the worktree QITS_WORKTREE
// names: 0 passes, 1 refuses with the sentence or cannot read, 2 is a
// wrong environment. A link out of the worktree is not followed.
func TestTheCommand(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	write := func(path string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": repo}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}
	if err := os.MkdirAll(fold, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "release.yml is not in the worktree") {
		t.Fatalf("no release.yml: %d %q", code, errs)
	}
	write(filepath.Join(fold, ReleasePath), release("qits/foo", ""))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "deploys nothing") {
		t.Fatalf("no deployments.yml: %d %q", code, out)
	}
	write(filepath.Join(fold, DeploymentsPath), deployments("foo"))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "the same application") || !strings.Contains(out, "nothing public to check") {
		t.Fatalf("consistent: %d %q", code, out)
	}
	// qits-5197: the public declarations, with and without deployments.yml.
	public := filepath.Join(fold, ConfigDir, "public.yml")
	write(public, publicYml("  - prefix: /foo\n    access: open # anybody\n"))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "says its access") {
		t.Fatalf("access said: %d %q", code, out)
	}
	write(public, publicYml("  - prefix: /foo\n"))
	if code, _, errs := run(); code != 1 || errs != "qits-release: this fold is refused: .config/qits/public.yml's claim `/foo` does not say its access: "+
		"write `access: key`, or `access: open` with the reason in a comment beside it\n" {
		t.Fatalf("access missing: %d %q", code, errs)
	}
	write(filepath.Join(fold, DeploymentsPath), deployments("bar"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "they must move together (qits/bar); .config/qits/public.yml's claim `/foo`") {
		t.Fatalf("both refusals: %d %q", code, errs)
	}
	if err := os.Remove(filepath.Join(fold, DeploymentsPath)); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "public.yml's claim `/foo` does not say its access") {
		t.Fatalf("no deployments.yml, access missing: %d %q", code, errs)
	}
	write(public, publicYml("  - prefix: /foo\n    access: key\n"))
	write(filepath.Join(fold, ConfigDir, "endpoints.edge.yml"), []byte("version: 1\nendpoints:\n  - https: /join\n  - port: 27812/udp\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, ".config/qits/endpoints.edge.yml's https endpoint `/join` does not say its access") {
		t.Fatalf("a variant's endpoint: %d %q", code, errs)
	}
	if err := os.Remove(filepath.Join(fold, ConfigDir, "endpoints.edge.yml")); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "deploys nothing") || !strings.Contains(out, "says its access") {
		t.Fatalf("no deployments.yml, access said: %d %q", code, out)
	}
	if err := os.Remove(public); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(volume, "outside.yml"), publicYml("  - prefix: /foo\n    access: key\n"))
	if err := os.Symlink(filepath.Join(volume, "outside.yml"), public); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "cannot read the fold") {
		t.Fatalf("a public.yml linked out: %d %q", code, errs)
	}
	if err := os.Remove(public); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(fold, DeploymentsPath), deployments("foo"))
	write(filepath.Join(fold, DeploymentsPath), deployments("bar"))
	if code, _, errs := run(); code != 1 || errs != "qits-release: this fold is refused: release.yml's docker artifact is `qits/foo` but "+
		"deployments.yml's application is `bar`: they must move together (qits/bar)\n" {
		t.Fatalf("refused: %d %q", code, errs)
	}
	write(filepath.Join(fold, ReleasePath), []byte("artifacts: [unclosed\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "does not parse") {
		t.Fatalf("unparsed: %d %q", code, errs)
	}
	// A deployments.yml linked out of the worktree is refused, not read.
	write(filepath.Join(fold, ReleasePath), release("qits/foo", ""))
	write(filepath.Join(volume, "outside.yml"), deployments("foo"))
	if err := os.Remove(filepath.Join(fold, DeploymentsPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(volume, "outside.yml"), filepath.Join(fold, DeploymentsPath)); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "cannot read the fold") {
		t.Fatalf("a link out: %d %q", code, errs)
	}
	// A file too large to be a configuration, and a directory in its place.
	if err := os.Remove(filepath.Join(fold, DeploymentsPath)); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(fold, DeploymentsPath), bytes.Repeat([]byte("#"), maxFile+1))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "larger than this check reads") {
		t.Fatalf("too large: %d %q", code, errs)
	}
	if err := os.Remove(filepath.Join(fold, ReleasePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fold, ReleasePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "is not a file") {
		t.Fatalf("a directory: %d %q", code, errs)
	}
	for name, v := range map[string]map[string]string{
		"no repository":  {"QITS_WORKTREE": fold},
		"bad repository": {"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": "../x"},
		"no worktree":    {"QITS_CI_REPO_NAME": repo},
	} {
		vars = v
		if code, _, _ := run(); code != 2 {
			t.Fatalf("%s: %d", name, code)
		}
	}
	vars = map[string]string{"QITS_WORKTREE": volume + "/src/gone-1a2b", "QITS_CI_REPO_NAME": repo}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "cannot be opened") {
		t.Fatalf("a missing worktree: %d %q", code, errs)
	}
}

// qits-5197: a public claim or an https endpoint must say its access.

func publicYml(claims string) []byte {
	return []byte("# what is public\nversion: 1\nclaims:\n" + claims)
}

func TestTheAccessRule(t *testing.T) {
	const fix = "write `access: key`, or `access: open` with the reason in a comment beside it"
	cases := []struct {
		name, file, raw string
		want            string
	}{
		{"a claim without access is refused naming the file, the prefix and the fix", "public.yml",
			"version: 1\nclaims:\n  - prefix: /foo\n    cookies: [a]\n",
			".config/qits/public.yml's claim `/foo` does not say its access: " + fix},
		{"claims saying open and key pass", "public.yml",
			"version: 1\nissuer: true\nclaims:\n  - prefix: /a\n    access: open # anybody: a phone that has not joined\n  - prefix: /a/b\n    access: key\n  - prefix: /c\n    access: \"key\"\n", ""},
		{"a variant's claim is checked", "public.edge.yml", "version: 1\nclaims:\n  - prefix: /foo\n",
			".config/qits/public.edge.yml's claim `/foo` does not say its access: " + fix},
		{"an empty access says nothing", "public.yml", "version: 1\nclaims:\n  - prefix: /foo\n    access:\n",
			".config/qits/public.yml's claim `/foo` does not say its access: " + fix},
		{"another access is refused", "public.yml", "version: 1\nclaims:\n  - prefix: /foo\n    access: public\n",
			".config/qits/public.yml's claim `/foo` has the access `public`, which is neither key nor open: " + fix},
		{"an https endpoint without access is refused", "endpoints.yml", "version: 1\nendpoints:\n  - https: /join\n",
			".config/qits/endpoints.yml's https endpoint `/join` does not say its access: " + fix},
		{"https endpoints saying open and key pass, a port has none", "endpoints.yml",
			"version: 1\nendpoints:\n  - https: /join\n    access: open # the join's proof is its token\n  - https: /x\n    access: key\n  - port: 27812/udp\n", ""},
		{"a variant's endpoint is checked", "endpoints.a.yml", "version: 1\nendpoints:\n  - https: /join\n  - port: 1/tcp\n",
			".config/qits/endpoints.a.yml's https endpoint `/join` does not say its access: " + fix},
		{"several are joined", "public.yml", "version: 1\nclaims:\n  - prefix: /a\n  - prefix: /b\n    access: key\n  - prefix: /c\n",
			".config/qits/public.yml's claim `/a` does not say its access: " + fix + "; .config/qits/public.yml's claim `/c` does not say its access: " + fix},
		{"a file that does not parse passes", "public.yml", "claims: [unclosed\n", ""},
		{"a file that is no mapping passes", "public.yml", "- prefix: /a\n", ""},
		{"claims that are no list pass", "public.yml", "version: 1\nclaims: /a\n", ""},
		{"an entry that is no mapping passes", "public.yml", "version: 1\nclaims:\n  - /a\n", ""},
		{"an entry without a prefix passes", "public.yml", "version: 1\nclaims:\n  - cookies: [a]\n", ""},
		{"endpoints in a public.yml are not its claims", "public.yml", "version: 1\nendpoints:\n  - https: /a\n", ""},
		{"an empty file passes", "endpoints.yml", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Join(AccessRefusals(c.file, []byte(c.raw)), "; "); got != c.want {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestThePublicDeclarations(t *testing.T) {
	for name, want := range map[string]bool{
		"public.yml": true, "public.edge.yml": true, "endpoints.yml": true, "endpoints.a.b.yml": true,
		"public..yml": false, "public.yaml": false, "endpoints.yaml": false, "release.yml": false,
		"deployments.yml": false, "publicx.yml": false, "public": false, "endpoints.yml.bak": false,
	} {
		if PublicDeclaration(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}
