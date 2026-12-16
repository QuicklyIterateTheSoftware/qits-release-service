package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// cliFetch is a volume with a fake curl: it records the URL and whether
// the step's bearer was sent, and "downloads" a fake qits CLI.
type cliFetch struct {
	*volume
	bin, seen string
}

func newCliFetch(t *testing.T) *cliFetch {
	v := newVolume(t, gitserver.New(t))
	f := &cliFetch{volume: v, bin: t.TempDir(), seen: t.TempDir()}
	write(t, f.bin+"/curl", `#!/bin/bash
bearer=none
case "$*" in *`+gitserver.Token+`*) echo argv >> `+f.seen+`/leaks ;; esac
[ -z "${QITS_TOKEN:-}" ] || echo env >> `+f.seen+`/leaks
while [ $# -gt 0 ]; do
  case "$1" in
    -H) shift; h=$1
      case "$h" in @*) h=$(cat -- "${h#@}") ;; esac
      [ "$h" = "Authorization: Bearer `+gitserver.Token+`" ] && bearer=the-steps ;;
    -o) shift; printf '#!/bin/sh\necho fake qits\n' > "$1" ;;
    https://*) echo "$1" >> `+f.seen+`/urls ;;
    http://*) echo "$1" >> `+f.seen+`/urls; node=1 ;;
  esac
  shift
done
echo "$bearer" >> `+f.seen+`/bearer
if [ -n "${node:-}" ] && [ -n "${FAKE_NODE_FAILS:-}" ]; then
  echo "curl: (22) The requested URL returned error: 403" >&2
  exit 22
fi
echo x >> `+f.seen+`/tries
if [ "$(wc -l < `+f.seen+`/tries)" -le "${FAKE_CURL_503:-0}" ]; then
  echo "curl: (22) The requested URL returned error: 503" >&2
  exit 22
fi
[ -z "${FAKE_CURL_FAILS:-}" ]
`, 0o755)
	return f
}

func (f *cliFetch) run(extra map[string]string) (string, int) {
	f.t.Helper()
	env := map[string]string{
		"PATH": f.bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/fold", "QITS_ARTIFACTS_CLI_PACKAGE": "qits-platform-access-cli",
		"QITS_ARTIFACTS_CLI_VERSION": "2026.1208.112442",
	}
	for k, v := range extra {
		env[k] = v
	}
	return f.volume.run(CliStep(), env)
}

func (f *cliFetch) cli() string { return f.root + "/tools/qits/2026.1208.112442" }

func (f *cliFetch) read(name string) string {
	b, _ := os.ReadFile(f.seen + "/" + name)
	return strings.TrimSpace(string(b))
}

// With the node mirror routed (qits-3986) the CLI comes through it, with
// no bearer, as the mirror adds the node's; the platform only when the node
// cannot answer, with the step's bearer.
func TestTheQitsCliComesThroughTheNodeMirrorFirst(t *testing.T) {
	node := map[string]string{"QITS_MAVEN_REPOSITORY_URL": "http://172.21.0.1:47380/artifacts/registry/artifacts/maven/maven"}
	f := newCliFetch(t)
	if out, code := f.run(node); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if f.read("urls") != "http://172.21.0.1:47380/artifacts/registry/artifacts/daemons/qits-platform-access-cli/2026.1208.112442" ||
		f.read("bearer") != "none" {
		t.Fatalf("%s %s", f.read("urls"), f.read("bearer"))
	}

	f = newCliFetch(t)
	node["FAKE_NODE_FAILS"] = "1"
	if out, code := f.run(node); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if f.read("urls") != "http://172.21.0.1:47380/artifacts/registry/artifacts/daemons/qits-platform-access-cli/2026.1208.112442\n"+
		"https://registry.qits.example.org/artifacts/daemons/qits-platform-access-cli/2026.1208.112442" ||
		f.read("bearer") != "none\nthe-steps" {
		t.Fatalf("%s %s", f.read("urls"), f.read("bearer"))
	}

	// A platform URL in the variable is no node mirror.
	f = newCliFetch(t)
	if out, code := f.run(map[string]string{"QITS_MAVEN_REPOSITORY_URL": "https://registry.qits.example.org/artifacts/maven/maven"}); code != 0 ||
		f.read("urls") != "https://registry.qits.example.org/artifacts/daemons/qits-platform-access-cli/2026.1208.112442" {
		t.Fatalf("(%d) %s:\n%s", code, f.read("urls"), out)
	}
}

// The step fetches the CLI with its own bearer into its /tmp, and puts it
// on the volume without the token; a second run finds it there and asks
// the registry nothing.
func TestTheQitsCliIsFetchedWithTheStepsToken(t *testing.T) {
	f := newCliFetch(t)
	out, code := f.run(nil)
	if code != 0 || !strings.Contains(out, "fetched qits-platform-access-cli 2026.1208.112442") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if f.read("urls") != "https://registry.qits.example.org/artifacts/daemons/qits-platform-access-cli/2026.1208.112442" ||
		f.read("bearer") != "the-steps" || strings.Contains(f.read("leaks"), "argv") {
		t.Fatalf("%s %s %s", f.read("urls"), f.read("bearer"), f.read("leaks"))
	}
	info, err := os.Stat(f.cli() + "/qits")
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("%v %v", info, err)
	}
	if target, err := os.Readlink(f.cli() + "/qits-publish"); err != nil || target != "qits" {
		t.Fatalf("%q %v", target, err)
	}
	f.noToken()
	if left, _ := filepath.Glob(f.tmp + "/*/qits-cli.*"); len(left) != 0 {
		t.Fatal(left)
	}
	if left, _ := filepath.Glob(f.cli() + "/qits.part.*"); len(left) != 0 {
		t.Fatal(left)
	}
	// On the volume already: no download, no token needed.
	out, code = f.run(map[string]string{"QITS_TOKEN": ""})
	if code != 0 || !strings.Contains(out, "is on the volume") || strings.Count(f.read("urls"), "\n") != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// A runner that hands secrets as files (qits-3510): the step reads its
// token from QITS_TOKEN_FILE, curl gets it from a header file, and neither
// curl's command line nor its environment holds it; the file is gone once
// the step no longer needs it.
func TestTheQitsCliTakesItsTokenFromAFile(t *testing.T) {
	f := newCliFetch(t)
	f.secretFiles = true
	out, code := f.run(nil)
	if code != 0 || !strings.Contains(out, "fetched qits-platform-access-cli 2026.1208.112442") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if f.read("bearer") != "the-steps" || f.read("leaks") != "" {
		t.Fatalf("bearer %q, leaks %q", f.read("bearer"), f.read("leaks"))
	}
	if left, _ := filepath.Glob(f.tmp + "/*/shm/QITS_TOKEN"); len(left) != 0 {
		t.Fatalf("the token's file outlived its use: %v", left)
	}
	if strings.Contains(out, gitserver.Token) {
		t.Fatal("the token is in the output")
	}
	f.noToken()
}

func TestTheQitsCliFetchRefusesWhatItCannotUse(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no package":       {map[string]string{"QITS_ARTIFACTS_CLI_PACKAGE": ""}, "no qits CLI package is configured"},
		"a bad package":    {map[string]string{"QITS_ARTIFACTS_CLI_PACKAGE": "../x"}, "is not a package name"},
		"no version":       {map[string]string{"QITS_ARTIFACTS_CLI_VERSION": ""}, "no qits CLI version is pinned"},
		"a bad version":    {map[string]string{"QITS_ARTIFACTS_CLI_VERSION": "1/../2"}, "is not a version"},
		"no token":         {map[string]string{"QITS_TOKEN": ""}, "given no token"},
		"a CLI not served": {map[string]string{"FAKE_CURL_FAILS": "1"}, "could not fetch qits-platform-access-cli 2026.1208.112442"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCliFetch(t)
			// The retries wait 3 s each; none here.
			write(t, f.bin+"/sleep", "#!/bin/sh\n", 0o755)
			out, code := f.run(c.env)
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if _, err := os.Stat(f.cli() + "/qits"); err == nil {
				t.Fatal("a CLI landed on the volume")
			}
			if left, _ := filepath.Glob(f.tmp + "/*/qits-cli.*"); len(left) != 0 {
				t.Fatal(left)
			}
		})
	}
}

// After a step that ran the repository's code, the volume may hold links
// out of it: the CLI is never written through one.
func TestTheQitsCliIsNotWrittenThroughALink(t *testing.T) {
	for name, link := range map[string]string{"tools": "/tools", "the version's directory": "/tools/qits/2026.1208.112442"} {
		t.Run(name, func(t *testing.T) {
			f := newCliFetch(t)
			outside := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(f.root+link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, f.root+link); err != nil {
				t.Fatal(err)
			}
			out, code := f.run(nil)
			if code == 0 || !strings.Contains(out, "is a link") {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Fatalf("written outside the volume: %v", entries)
			}
		})
	}
}

// A registry that answers 503 for a while (a redeploy) is asked again; one
// that refuses otherwise is not.
func TestTheQitsCliFetchOutlastsA503(t *testing.T) {
	f := newCliFetch(t)
	out, code := f.run(map[string]string{"FAKE_CURL_503": "2"})
	if code != 0 || strings.Count(out, "a transient network error; trying again") != 2 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	g := newCliFetch(t)
	out, code = g.run(map[string]string{"FAKE_CURL_503": "9"})
	if code == 0 || strings.Count(out, "trying again") != 3 || !strings.Contains(out, "could not fetch") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	h := newCliFetch(t)
	out, code = h.run(map[string]string{"FAKE_CURL_FAILS": "1"})
	if code == 0 || strings.Contains(out, "trying again") || h.read("tries") != "x" {
		t.Fatalf("(%d):\n%s", code, out)
	}
}
