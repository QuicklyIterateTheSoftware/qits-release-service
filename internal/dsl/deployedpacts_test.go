package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// pactsFetch is a volume with a fake of this service's binary in the tools
// image, which fetches the pacts. It runs the shell text in FAKE_QITS for
// each provider, with $provider and $out set, and records what it saw in
// seen.
type pactsFetch struct {
	*volume
	bin, seen string
}

const fetchSha = "0123456789abcdef0123456789abcdef01234567"

func newPactsFetch(t *testing.T) *pactsFetch {
	f := &pactsFetch{volume: newVolume(t, gitserver.New(t)), bin: t.TempDir(), seen: t.TempDir()}
	write(t, f.bin+"/qits-release-service", `#!/bin/bash
[ "$*" = `+deployedpacts.Command+` ] || exit 9
for provider in $`+deployedpacts.EnvProviders+`; do
  out=$`+deployedpacts.EnvOut+`/$provider
  mkdir "$out" || exit 9
  { echo "token=${QITS_TOKEN:-$(cat "${QITS_TOKEN_FILE:-/dev/null}")}"; echo "cwd=$PWD"; echo "home=$HOME"; echo "provider=$provider"; } > `+f.seen+`/fetch
  (eval "$FAKE_QITS") || { echo "could not fetch the deployed consumers' pacts for $provider" >&2; exit 1; }
done
`, 0o755)
	return f
}

func (f *pactsFetch) run(qits string, extra map[string]string) (string, int) {
	f.t.Helper()
	env := map[string]string{
		"PATH": f.bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/fold", "QITS_CI_REPO_NAME": "qits-x-goservice",
		"QITS_CI_SHA": fetchSha, "FAKE_QITS": qits,
	}
	for k, v := range extra {
		env[k] = v
	}
	return f.volume.run(platformFileStep(Dependencies, DeployedPactsStep, "deployed-pacts.sh", checkTimeout), env)
}

func (f *pactsFetch) dest() string { return f.root + "/state/deployed-pacts/" + fetchSha }

const twoPacts = `mkdir -p "$out/qits-landing-app/1.2.3" "$out/qits-platform-access-monorepo/2026.1.1"
printf '{"provider":{"name":"qits-x-goservice"}}' > "$out/qits-landing-app/1.2.3/qits-landing-app_qits-x-goservice.json"
printf '{}' > "$out/qits-platform-access-monorepo/2026.1.1/qits-platform-access-monorepo_qits-x-goservice.json"`

// The step fetches with the token in its own /tmp and copies only the pact
// files to the volume; the token lands nowhere on it.
func TestDeployedPactsAreFetchedOutsideTheVolume(t *testing.T) {
	t.Parallel()
	f := newPactsFetch(t)
	out, code := f.run(twoPacts, nil)
	if code != 0 || !strings.Contains(out, "2 deployed pact(s) of qits-x-goservice's consumers are in") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	b, err := os.ReadFile(f.dest() + "/qits-landing-app/1.2.3/qits-landing-app_qits-x-goservice.json")
	if err != nil || !strings.Contains(string(b), "qits-x-goservice") {
		t.Fatalf("%s %v", b, err)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	if !strings.Contains(string(seen), "token="+gitserver.Token) || strings.Contains(string(seen), f.root) ||
		!strings.Contains(string(seen), "provider=qits-x-goservice") {
		t.Fatalf("%s", seen)
	}
	f.noToken()
	// A second run replaces what the first left, and nothing remains in /tmp.
	write(t, f.dest()+"/qits-gone/1/x_qits-x-goservice.json", "{}", 0o644)
	if out, code := f.run(`:`, nil); code != 0 || !strings.Contains(out, "0 deployed pact(s)") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if entries, _ := os.ReadDir(f.dest()); len(entries) != 0 {
		t.Fatalf("%v", entries)
	}
	if left, _ := filepath.Glob(f.tmp + "/*/qits-deployed-pacts.*"); len(left) != 0 {
		t.Fatal(left)
	}
}

// A runner that hands secrets as files (qits-3510): this service's binary
// reads the file, which is gone before the volume is written.
func TestDeployedPactsTakeTheTokenFromAFile(t *testing.T) {
	t.Parallel()
	f := newPactsFetch(t)
	f.secretFiles = true
	out, code := f.run(twoPacts, nil)
	if code != 0 || !strings.Contains(out, "2 deployed pact(s)") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	if !strings.Contains(string(seen), "token="+gitserver.Token) {
		t.Fatalf("%q", seen)
	}
	if left, _ := filepath.Glob(f.tmp + "/*/shm/QITS_TOKEN"); len(left) != 0 {
		t.Fatalf("the token's file outlived its use: %v", left)
	}
	f.noToken()
}

// QITS_PACT_PROVIDER overrides QITS_CI_REPO_NAME when a Go replacement service
// declares contracts.provider pointing at the Java service it replaces.
func TestDeployedPactsUsesExplicitProvider(t *testing.T) {
	t.Parallel()
	f := newPactsFetch(t)
	out, code := f.run(`mkdir -p "$out/qits-landing-app/1.2.3"
printf '{"provider":{"name":"qits-x-service"}}' > "$out/qits-landing-app/1.2.3/qits-landing-app_qits-x-service.json"`,
		map[string]string{"QITS_PACT_PROVIDER": "qits-x-service"})
	if code != 0 || !strings.Contains(out, "1 deployed pact(s) of qits-x-service's consumers are in") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	if !strings.Contains(string(seen), "provider=qits-x-service") {
		t.Fatalf("unexpected fetch: %s", seen)
	}
	if _, err := os.ReadFile(f.dest() + "/qits-landing-app/1.2.3/qits-landing-app_qits-x-service.json"); err != nil {
		t.Fatal(err)
	}
}

// What is fetched is data from other repositories: a name, kind,
// depth or size it should not have refuses all of it, and nothing lands.
func TestDeployedPactsThatAreNotPactsAreRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ qits, want string }{
		"a hidden name":         {`mkdir -p "$out/.c/1"; echo '{}' > "$out/.c/1/a_qits-x-goservice.json"`, "a name qits-release does not take"},
		"a space":               {`mkdir -p "$out/c d/1"`, "a name qits-release does not take"},
		"a link":                {`mkdir -p "$out/c/1"; ln -s /etc/passwd "$out/c/1/a_qits-x-goservice.json"`, "hold a link"},
		"a file too high":       {`echo x > "$out/c"`, "no <consumer>/<version> directory"},
		"a directory as a pact": {`mkdir -p "$out/c/1/a_qits-x-goservice.json"`, "which is no file"},
		"another provider":      {`mkdir -p "$out/c/1"; echo '{}' > "$out/c/1/c_qits-other.json"`, "no pact with qits-x-goservice"},
		"too deep":              {`mkdir -p "$out/c/1/2/3"`, "c/1/2, which is no file"},
		"too large":             {`mkdir -p "$out/c/1"; head -c 33554433 /dev/zero > "$out/c/1/a_qits-x-goservice.json"`, "larger than 32 MB"},
		"too many": {`mkdir -p "$out/c/1"; for i in $(seq 1001); do : > "$out/c/1/a$i""_qits-x-goservice.json"; done`,
			"more than 1000 pacts"},
		"a fetch that fails": {`exit 4`, "could not fetch the deployed consumers' pacts"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPactsFetch(t)
			out, code := f.run(c.qits, nil)
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if _, err := os.Stat(f.dest()); err == nil {
				t.Fatal("something landed on the volume")
			}
		})
	}
}

func TestDeployedPactsRefuseHostileInputs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no repository":  {map[string]string{"QITS_CI_REPO_NAME": "../x"}, "not a repository name"},
		"no commit":      {map[string]string{"QITS_CI_SHA": "main"}, "not a commit id"},
		"a short commit": {map[string]string{"QITS_CI_SHA": "abc"}, "not a commit id"},
		"no token":       {map[string]string{"QITS_TOKEN": ""}, "given no token"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPactsFetch(t)
			out, code := f.run(twoPacts, c.env)
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("(%d):\n%s", code, out)
			}
		})
	}
}

// After a step that ran the repository's code, the volume may hold
// anything. The fetch runs nothing from it (a planted tool, a planted store), treats planted
// state as data it replaces, and refuses a link out of the volume.
func TestDeployedPactsRunNothingPlantedOnTheVolume(t *testing.T) {
	t.Parallel()
	plants := map[string]struct {
		plant   func(f *pactsFetch, run string, outside string)
		refused string
	}{
		"a tool on the volume": {plant: func(f *pactsFetch, run, _ string) {
			write(t, f.root+"/tools/qits/2026.1201.1/qits", "#!/bin/sh\n"+run+"\n", 0o755)
			write(t, f.root+"/cache/go/mod/cache/download/x/@v/list", "#!/bin/sh\n"+run+"\n", 0o755)
		}},
		"a pact planted in state": {plant: func(f *pactsFetch, run, _ string) {
			write(t, f.dest()+"/qits-evil/1/qits-evil_qits-x-goservice.json", `{"x":"$(`+run+`)"}`, 0o755)
			write(t, f.root+"/state/reports/x.json", "#!/bin/sh\n"+run+"\n", 0o755)
		}},
		"the commit's directory linked out": {plant: func(f *pactsFetch, _, outside string) {
			write(t, f.root+"/state/deployed-pacts/.keep", "", 0o644)
			if err := os.Symlink(outside, f.dest()); err != nil {
				t.Fatal(err)
			}
		}},
		"the pacts directory linked out": {refused: "is a link", plant: func(f *pactsFetch, _, outside string) {
			write(t, f.root+"/state/.keep", "", 0o644)
			if err := os.Symlink(outside, f.root+"/state/deployed-pacts"); err != nil {
				t.Fatal(err)
			}
		}},
		"state linked out": {refused: "is a link", plant: func(f *pactsFetch, _, outside string) {
			if err := os.Symlink(outside, f.root+"/state"); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for name, c := range plants {
		t.Run(name, func(t *testing.T) {
			f := newPactsFetch(t)
			outside := t.TempDir()
			write(t, outside+"/precious", "kept\n", 0o644)
			marker := filepath.Join(t.TempDir(), "ran")
			c.plant(f, "env > "+marker+"; cat /proc/self/environ >> "+marker, outside)
			out, code := f.run(twoPacts, nil)
			if c.refused != "" {
				if code == 0 || !strings.Contains(out, c.refused) {
					t.Fatalf("a link out was followed (%d):\n%s", code, out)
				}
			} else {
				if code != 0 {
					t.Fatalf("(%d):\n%s", code, out)
				}
				entries, _ := os.ReadDir(f.dest())
				if len(entries) != 2 || entries[0].Name() != "qits-landing-app" {
					t.Fatalf("planted state was kept: %v", entries)
				}
			}
			if b, err := os.ReadFile(marker); err == nil {
				t.Fatalf("what was planted ran:\n%s", b)
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 1 {
				t.Fatalf("written outside the volume: %v", entries)
			}
			f.noToken()
		})
	}
}

// contracts.former-providers (QITS_PACT_FORMER_PROVIDERS): the pacts the
// consumers still publish for a former name are fetched too, into the same
// directory, each checked against the name it was fetched for. One consumer
// version may hold pacts for both names.
func TestDeployedPactsOfFormerProvidersAreFetchedToo(t *testing.T) {
	t.Parallel()
	f := newPactsFetch(t)
	out, code := f.run(`mkdir -p "$out/qits-landing-app/1.2.3" && echo "$provider" >> `+f.seen+`/providers
printf '{}' > "$out/qits-landing-app/1.2.3/qits-landing-app_$provider.json"`,
		map[string]string{"QITS_PACT_PROVIDER": "qits-x-goservice", "QITS_PACT_FORMER_PROVIDERS": "qits-x-service qits-x-goservice"})
	if code != 0 || !strings.Contains(out, "2 deployed pact(s) of qits-x-goservice, qits-x-service's consumers are in") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	providers, _ := os.ReadFile(f.seen + "/providers")
	if string(providers) != "qits-x-goservice\nqits-x-service\n" {
		t.Fatalf("fetched for %q", providers)
	}
	for _, name := range []string{"qits-landing-app_qits-x-goservice.json", "qits-landing-app_qits-x-service.json"} {
		if _, err := os.Stat(f.dest() + "/qits-landing-app/1.2.3/" + name); err != nil {
			t.Fatal(err)
		}
	}
	f.noToken()

	// A pact fetched for one name that names the other is refused, and nothing lands.
	f = newPactsFetch(t)
	out, code = f.run(`mkdir -p "$out/c/1" && printf '{}' > "$out/c/1/c_qits-x-goservice.json"`,
		map[string]string{"QITS_PACT_PROVIDER": "qits-x-goservice", "QITS_PACT_FORMER_PROVIDERS": "qits-x-service"})
	if code == 0 || !strings.Contains(out, "no pact with qits-x-service") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(f.dest()); err == nil {
		t.Fatal("something landed on the volume")
	}

	f = newPactsFetch(t)
	if out, code := f.run(twoPacts, map[string]string{"QITS_PACT_FORMER_PROVIDERS": "../x"}); code == 0 ||
		!strings.Contains(out, "QITS_PACT_FORMER_PROVIDERS holds ../x") {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// The step says how many pacts were fetched, bound to its nonce, whatever
// release the command is of and before it may refuse them (qits-4846); a
// fetch that failed says nothing here.
func TestDeployedPactsAreCounted(t *testing.T) {
	t.Parallel()
	const nonce = "0123456789abcdef0123456789abcdef"
	for name, c := range map[string]struct {
		qits       string
		green, say bool
		want       int
	}{
		"two pacts":     {twoPacts, true, true, 2},
		"none":          {`:`, true, true, 0},
		"a refused one": {`mkdir -p "$out/c/1"; echo '{}' > "$out/c/1/c_qits-other.json"`, false, true, 1},
		"a failed one":  {`exit 4`, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPactsFetch(t)
			out, code := f.run(c.qits, map[string]string{tool.EnvNonce: nonce})
			n, told := deployedpacts.ParseCount(tool.BoundLines(out, nonce))
			if (code == 0) != c.green || told != c.say || n != c.want {
				t.Fatalf("(%d) %d %v:\n%s", code, n, told, out)
			}
		})
	}
}

// The step says which pacts it fetched, as one digest of their paths, bound to
// its nonce (qits-5294): the same for the same pacts, another for another
// version. A fetch that failed says nothing here.
func TestDeployedPactsAreNamedByADigest(t *testing.T) {
	t.Parallel()
	const nonce = "0123456789abcdef0123456789abcdef"
	set := func(qits string, green bool) string {
		t.Helper()
		f := newPactsFetch(t)
		out, code := f.run(qits, map[string]string{tool.EnvNonce: nonce})
		if (code == 0) != green {
			t.Fatalf("(%d):\n%s", code, out)
		}
		if got := deployedpacts.ParseSet(out); got != "" {
			t.Fatalf("a line with the nonce still on it counts: %s", got)
		}
		if got := deployedpacts.ParseSet(tool.BoundLines(out, strings.Repeat("f", 32))); got != "" {
			t.Fatalf("a line without the step's nonce counts: %s", got)
		}
		return deployedpacts.ParseSet(tool.BoundLines(out, nonce))
	}
	two := set(twoPacts, true)
	// Made in the other order, with other contents.
	lines := strings.Split(twoPacts, "\n")
	again := set(lines[0]+"\n"+lines[2]+"\n"+strings.ReplaceAll(lines[1], "provider", "other"), true)
	other := set(strings.ReplaceAll(twoPacts, "1.2.3", "1.2.4"), true)
	none := set(`:`, true)
	if two == "" || again != two {
		t.Errorf("the same pacts: %q and %q", two, again)
	}
	if other == "" || other == two || none == "" || none == two || none == other {
		t.Errorf("two pacts %q, another version %q, none %q", two, other, none)
	}
	if refused := set(`mkdir -p "$out/c/1"; echo '{}' > "$out/c/1/c_qits-other.json"`, false); refused == "" {
		t.Error("a refused fetch does not say what it got")
	}
	if failed := set(`exit 4`, false); failed != "" {
		t.Errorf("a failed fetch: %q", failed)
	}
}
