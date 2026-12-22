package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// pactsFetch is a volume with a fake of what fetches the pacts: this
// service's binary in the tools image, or, where that one does not know the
// command, the qits CLI a fake curl "downloads". Either runs the shell text
// in FAKE_QITS for each provider, with $provider and $out set, and records
// what it saw in seen.
type pactsFetch struct {
	*volume
	bin, seen string
}

// fetchers runs test with each of the two.
func fetchers(t *testing.T, test func(t *testing.T, fetch func(*testing.T) *pactsFetch)) {
	t.Run("own binary", func(t *testing.T) { test(t, newPactsFetch) })
	t.Run("qits CLI", func(t *testing.T) { test(t, newCLIPactsFetch) })
}

const fetchSha = "0123456789abcdef0123456789abcdef01234567"

// newPactsFetch has a tools image that knows the command.
func newPactsFetch(t *testing.T) *pactsFetch {
	f := newCLIPactsFetch(t)
	write(t, f.bin+"/qits-release-service", `#!/bin/bash
[ "$1" = `+deployedpacts.Command+` ] || exit 9
if [ $# -gt 1 ]; then
  [ -z "${QITS_TOKEN:-}${QITS_TOKEN_FILE:-}" ] || echo probe >> `+f.seen+`/leaks
  echo "qits-release: $1 takes no arguments; it reads its environment" >&2
  exit 2
fi
for provider in $`+deployedpacts.EnvProviders+`; do
  out=$`+deployedpacts.EnvOut+`/$provider
  mkdir "$out" || exit 9
  { echo "token=${QITS_TOKEN:-$(cat "${QITS_TOKEN_FILE:-/dev/null}")}"; echo "cwd=$PWD"; echo "home=$HOME"; echo "provider=$provider"; } > `+f.seen+`/fetch
  (eval "$FAKE_QITS") || { echo "could not fetch the deployed consumers' pacts for $provider" >&2; exit 1; }
done
`, 0o755)
	return f
}

// newCLIPactsFetch has an older tools image, whose binary takes the command
// for a start of the service, which its missing settings stop.
func newCLIPactsFetch(t *testing.T) *pactsFetch {
	v := newVolume(t, gitserver.New(t))
	f := &pactsFetch{volume: v, bin: t.TempDir(), seen: t.TempDir()}
	cli := `#!/bin/bash
[ "$1 $2 $3 $4" = "artifacts fetch deployed-pacts --provider" ] && [ "$6" = --out ] || exit 9
provider=$5
out=$7
{ echo "token=${QITS_TOKEN:-}"; echo "cwd=$PWD"; echo "home=$HOME"; echo "provider=$5"; } > ` + f.seen + `/fetch
eval "$FAKE_QITS"
`
	write(t, f.bin+"/qits-fake", cli, 0o755)
	write(t, f.bin+"/qits-release-service", "#!/bin/sh\necho 'missing required settings: QITS_RESOURCE_DB_URL' >&2\nexit 1\n", 0o755)
	write(t, f.bin+"/curl", `#!/bin/bash
case "$*" in *`+gitserver.Token+`*) echo argv >> `+f.seen+`/leaks ;; esac
[ -z "${QITS_TOKEN:-}" ] || echo env >> `+f.seen+`/leaks
while [ $# -gt 0 ]; do
  case "$1" in
    -H) shift; h=$1
      case "$h" in @*) h=$(cat -- "${h#@}") ;; esac
      [ "$h" = "Authorization: Bearer `+gitserver.Token+`" ] && echo the-steps > `+f.seen+`/bearer ;;
    -o) shift; cp `+f.bin+`/qits-fake "$1" ;;
    https://*) echo "$1" > `+f.seen+`/url ;;
  esac
  shift
done
[ -z "${FAKE_CURL_FAILS:-}" ]
`, 0o755)
	return f
}

func (f *pactsFetch) run(qits string, extra map[string]string) (string, int) {
	f.t.Helper()
	env := map[string]string{
		"PATH": f.bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/fold", "QITS_CI_REPO_NAME": "qits-x-goservice",
		"QITS_CI_SHA": fetchSha, "QITS_ARTIFACTS_CLI_PACKAGE": "qits-cli", "QITS_ARTIFACTS_CLI_VERSION": "2026.1201.1", "FAKE_QITS": qits,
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
// files to the volume; the token lands nowhere on it. It downloads the CLI
// only when the image's binary cannot fetch.
func TestDeployedPactsAreFetchedOutsideTheVolume(t *testing.T) {
	fetchers(t, testDeployedPactsAreFetchedOutsideTheVolume)
}

func testDeployedPactsAreFetchedOutsideTheVolume(t *testing.T, fetch func(*testing.T) *pactsFetch) {
	f := fetch(t)
	wantURL := ""
	if strings.HasSuffix(t.Name(), "CLI") {
		wantURL = "https://registry.qits.example.org/artifacts/daemons/qits-cli/2026.1201.1"
	}
	out, code := f.run(twoPacts, nil)
	if code != 0 || !strings.Contains(out, "2 deployed pact(s) of qits-x-goservice's consumers are in") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	b, err := os.ReadFile(f.dest() + "/qits-landing-app/1.2.3/qits-landing-app_qits-x-goservice.json")
	if err != nil || !strings.Contains(string(b), "qits-x-goservice") {
		t.Fatalf("%s %v", b, err)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	url, _ := os.ReadFile(f.seen + "/url")
	if !strings.Contains(string(seen), "token="+gitserver.Token) || strings.Contains(string(seen), f.root) ||
		!strings.Contains(string(seen), "provider=qits-x-goservice") ||
		strings.TrimSpace(string(url)) != wantURL {
		t.Fatalf("%s %s", seen, url)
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

// A runner that hands secrets as files (qits-3510): curl reads the bearer
// from a header file, with no token on its command line or in its
// environment; the qits CLI, which reads QITS_TOKEN alone, is the one
// process given it; this service's binary reads the file, and is asked
// whether it knows the command without it; the token's file is gone before
// the volume is written.
func TestDeployedPactsTakeTheTokenFromAFile(t *testing.T) {
	fetchers(t, testDeployedPactsTakeTheTokenFromAFile)
}

func testDeployedPactsTakeTheTokenFromAFile(t *testing.T, fetch func(*testing.T) *pactsFetch) {
	f := fetch(t)
	wantBearer := ""
	if strings.HasSuffix(t.Name(), "CLI") {
		wantBearer = "the-steps"
	}
	f.secretFiles = true
	out, code := f.run(twoPacts, nil)
	if code != 0 || !strings.Contains(out, "2 deployed pact(s)") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	bearer, _ := os.ReadFile(f.seen + "/bearer")
	leaks, _ := os.ReadFile(f.seen + "/leaks")
	if !strings.Contains(string(seen), "token="+gitserver.Token) || strings.TrimSpace(string(bearer)) != wantBearer || len(leaks) != 0 {
		t.Fatalf("cli %q, bearer %q, leaks %q", seen, bearer, leaks)
	}
	if left, _ := filepath.Glob(f.tmp + "/*/shm/QITS_TOKEN"); len(left) != 0 {
		t.Fatalf("the token's file outlived its use: %v", left)
	}
	f.noToken()
}

// QITS_PACT_PROVIDER overrides QITS_CI_REPO_NAME when a Go replacement service
// declares contracts.provider pointing at the Java service it replaces.
func TestDeployedPactsUsesExplicitProvider(t *testing.T) {
	f := newPactsFetch(t)
	out, code := f.run(`mkdir -p "$out/qits-landing-app/1.2.3"
printf '{"provider":{"name":"qits-x-service"}}' > "$out/qits-landing-app/1.2.3/qits-landing-app_qits-x-service.json"`,
		map[string]string{"QITS_PACT_PROVIDER": "qits-x-service"})
	if code != 0 || !strings.Contains(out, "1 deployed pact(s) of qits-x-service's consumers are in") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	seen, _ := os.ReadFile(f.seen + "/fetch")
	if !strings.Contains(string(seen), "provider=qits-x-service") {
		t.Fatalf("unexpected cli invocation: %s", seen)
	}
	if _, err := os.ReadFile(f.dest() + "/qits-landing-app/1.2.3/qits-landing-app_qits-x-service.json"); err != nil {
		t.Fatal(err)
	}
}

// What is fetched is data from other repositories: a name, kind,
// depth or size it should not have refuses all of it, and nothing lands.
func TestDeployedPactsThatAreNotPactsAreRefused(t *testing.T) {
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
			fetchers(t, func(t *testing.T, fetch func(*testing.T) *pactsFetch) {
				f := fetch(t)
				out, code := f.run(c.qits, nil)
				if code == 0 || !strings.Contains(out, c.want) {
					t.Fatalf("(%d):\n%s", code, out)
				}
				if _, err := os.Stat(f.dest()); err == nil {
					t.Fatal("something landed on the volume")
				}
			})
		})
	}
}

func TestDeployedPactsRefuseHostileInputs(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no repository":    {map[string]string{"QITS_CI_REPO_NAME": "../x"}, "not a repository name"},
		"no commit":        {map[string]string{"QITS_CI_SHA": "main"}, "not a commit id"},
		"a short commit":   {map[string]string{"QITS_CI_SHA": "abc"}, "not a commit id"},
		"no CLI package":   {map[string]string{"QITS_ARTIFACTS_CLI_PACKAGE": "a/b"}, "no qits CLI package"},
		"no CLI version":   {map[string]string{"QITS_ARTIFACTS_CLI_VERSION": ""}, "no qits CLI version"},
		"no token":         {map[string]string{"QITS_TOKEN": ""}, "given no token"},
		"a CLI not served": {map[string]string{"FAKE_CURL_FAILS": "1"}, "could not fetch qits-cli 2026.1201.1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCLIPactsFetch(t)
			if c.env["FAKE_CURL_FAILS"] != "" {
				// The retries wait 3 s each; one is enough here.
				write(t, f.bin+"/sleep", "#!/bin/sh\n", 0o755)
			}
			out, code := f.run(twoPacts, c.env)
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("(%d):\n%s", code, out)
			}
		})
	}
}

// After a step that ran the repository's code, the volume may hold
// anything. The fetch runs nothing from it (a CLI planted where the
// dependencies phase puts the pinned one, a planted store), treats planted
// state as data it replaces, and refuses a link out of the volume.
func TestDeployedPactsRunNothingPlantedOnTheVolume(t *testing.T) {
	plants := map[string]struct {
		plant   func(f *pactsFetch, run string, outside string)
		refused string
	}{
		"a CLI on the volume": {plant: func(f *pactsFetch, run, _ string) {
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

// The setting has the qits CLI fetch the pacts though the image's binary
// can: the way back without a release (qits-4715). Without it the step
// needs no CLI at all.
func TestTheSettingFetchesDeployedPactsWithTheCLI(t *testing.T) {
	for value, wantCLI := range map[string]bool{"true": true, "false": false, "": false} {
		f := newPactsFetch(t)
		out, code := f.run(twoPacts, map[string]string{DeployedPactsCLIEnv: value})
		_, err := os.Stat(f.seen + "/url")
		if code != 0 || (err == nil) != wantCLI || strings.Contains(out, "the setting "+DeployedPactsCLIEnv) != wantCLI {
			t.Fatalf("%q (%d) %v:\n%s", value, code, err, out)
		}
	}
	f := newPactsFetch(t)
	if out, code := f.run(twoPacts, map[string]string{"QITS_ARTIFACTS_CLI_PACKAGE": "", "QITS_ARTIFACTS_CLI_VERSION": ""}); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}
