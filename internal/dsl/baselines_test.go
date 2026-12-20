package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The fetch of baselines sends the step's bearer to the registry from a
// header file: never on curl's command line, and, from a runner that hands
// secrets as files (qits-3510), in no process's environment either. The
// token is dropped before the blobs are written into the worktree.
func TestBaselinesAreFetchedWithTheTokenFromAFile(t *testing.T) {
	for name, files := range map[string]bool{"from the variable": false, "from a file": true} {
		t.Run(name, func(t *testing.T) {
			baselinesFetched(t, files, false)
		})
	}
}

// With the node mirror routed (qits-3986) a blob comes through it, with no
// bearer, as the mirror adds the node's.
func TestBaselinesComeThroughTheNodeMirrorFirst(t *testing.T) {
	baselinesFetched(t, true, true)
}

func baselinesFetched(t *testing.T, files, node bool) {
	t.Helper()
	v := newVolume(t, gitserver.New(t))
	v.secretFiles = files
	bin, seen := t.TempDir(), t.TempDir()
	blob := "a baseline\n"
	sum := sha256.Sum256([]byte(blob))
	digest := hex.EncodeToString(sum[:])
	write(t, v.root+"/rel/1.0/.baselines/routes/app/shot.png.ref", "sha256:"+digest+"\n", 0o644)
	write(t, bin+"/curl", `#!/bin/bash
case "$*" in *`+gitserver.Token+`*) echo argv >> `+seen+`/leaks ;; esac
[ -z "${QITS_TOKEN:-}" ] || echo env >> `+seen+`/leaks
bearer=none
while [ $# -gt 0 ]; do
  case "$1" in
    -H) shift; h=$1
      case "$h" in @*) h=$(cat -- "${h#@}") ;; esac
      [ "$h" = "Authorization: Bearer `+gitserver.Token+`" ] && bearer=the-steps ;;
    -o) shift; printf '`+strings.TrimSuffix(blob, "\n")+`\n' > "$1" ;;
    http*://*) echo "$1" >> `+seen+`/urls ;;
  esac
  shift
done
echo "$bearer" >> `+seen+`/bearer
`, 0o755)
	s := platformFileStep(Publish, FetchBaselinesStep, "baselines.sh", checkTimeout)
	s.Script = "export QITS_BASELINES_PREFIX=routes\n" + s.Script
	env := map[string]string{"PATH": bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/rel/1.0"}
	wantURL, wantBearer := "https://registry.qits.example.org/artifacts/api/repositories/ci-baselines/blobs/"+digest, "the-steps"
	if node {
		env["QITS_MAVEN_REPOSITORY_URL"] = "http://172.21.0.1:47380/artifacts/registry/artifacts/maven/maven"
		wantURL, wantBearer = "http://172.21.0.1:47380/artifacts/registry/artifacts/api/repositories/ci-baselines/blobs/"+digest, "none"
	}
	out, code := v.run(s, env)
	if code != 0 || !strings.Contains(out, "pulled 1 baseline file(s) under routes") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	got, err := os.ReadFile(v.root + "/rel/1.0/routes/app/shot.png")
	if err != nil || string(got) != blob {
		t.Fatalf("%q %v", got, err)
	}
	bearer, _ := os.ReadFile(seen + "/bearer")
	leaks, _ := os.ReadFile(seen + "/leaks")
	urls, _ := os.ReadFile(seen + "/urls")
	if strings.TrimSpace(string(urls)) != wantURL {
		t.Fatalf("urls %q", urls)
	}
	if strings.TrimSpace(string(bearer)) != wantBearer || strings.Contains(string(leaks), "argv") ||
		files && len(leaks) != 0 {
		t.Fatalf("bearer %q, leaks %q", bearer, leaks)
	}
	v.noToken()
}

// The fetch runs in the target's preparer (qits-4249), which shows every
// request's directory: a link the repository's code planted anywhere on a
// path it writes, or the worktree swapped for one, stops it before it
// writes, and nothing lands outside the worktree.
func TestBaselinesAreWrittenThroughNoLink(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, root, outside string){
		"a parent of the destination": func(t *testing.T, root, outside string) {
			if err := os.Symlink(outside, root+"/rel/1.0/routes"); err != nil {
				t.Fatal(err)
			}
		},
		"a deeper parent": func(t *testing.T, root, outside string) {
			if err := os.MkdirAll(root+"/rel/1.0/routes", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, root+"/rel/1.0/routes/app"); err != nil {
				t.Fatal(err)
			}
		},
		"the worktree": func(t *testing.T, root, outside string) {
			if err := os.Rename(root+"/rel/1.0", outside+"/wt"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside+"/wt", root+"/rel/1.0"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, gitserver.New(t))
			v.secretFiles = true
			outside, bin := t.TempDir(), t.TempDir()
			blob := "a baseline\n"
			sum := sha256.Sum256([]byte(blob))
			write(t, v.root+"/rel/1.0/.baselines/routes/app/shot.png.ref", "sha256:"+hex.EncodeToString(sum[:])+"\n", 0o644)
			write(t, bin+"/curl", "#!/bin/bash\nwhile [ $# -gt 0 ]; do case \"$1\" in -o) shift; printf 'a baseline\\n' > \"$1\" ;; esac; shift; done\n", 0o755)
			plant(t, v.root, outside)
			s := platformFileStep(Publish, FetchBaselinesStep, "baselines.sh", checkTimeout)
			s.Script = "export QITS_BASELINES_PREFIX=routes\n" + s.Script
			out, code := v.run(s, map[string]string{"PATH": bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/rel/1.0"})
			if code != 2 || !strings.Contains(out, "link") {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if _, err := os.Stat(outside + "/shot.png"); err == nil {
				t.Fatal("a baseline was written through the link")
			}
			if _, err := os.Stat(outside + "/app/shot.png"); err == nil {
				t.Fatal("a baseline was written through the link")
			}
			if _, err := os.Stat(outside + "/wt/routes/app/shot.png"); err == nil {
				t.Fatal("a baseline was written through the link")
			}
		})
	}
}
