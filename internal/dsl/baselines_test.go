package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// fakeCurl is a curl on PATH that understands the fetch's -K list: for each url/output pair it
// copies store/<last segment of the url> to the output, unless a pattern in fail (always) or
// fail-once (the first time) matches the url, when it writes nothing and ends 22 as curl -f
// does on a 404. It logs each invocation's argv to calls, each transfer as "<url> <bearer>" to
// urls, and where it met the step's token to leaks: argv, env or list.
type fakeCurl struct {
	t   *testing.T
	dir string
	bin string
}

func newFakeCurl(t *testing.T) *fakeCurl {
	t.Helper()
	f := &fakeCurl{t: t, dir: t.TempDir(), bin: t.TempDir()}
	if err := os.MkdirAll(f.dir+"/store", 0o755); err != nil {
		t.Fatal(err)
	}
	d, token := f.dir, gitserver.Token
	write(t, f.bin+"/curl", `#!/bin/bash
d=`+d+`
printf '%s\n' "$*" >> $d/calls
case "$*" in *`+token+`*) echo argv >> $d/leaks ;; esac
[ -z "${QITS_TOKEN:-}" ] || echo env >> $d/leaks
fails() {
  local p
  if [ -f $d/fail ]; then
    while IFS= read -r p; do [[ $1 == $p ]] && return 0; done < $d/fail
  fi
  if [ -f $d/fail-once ]; then
    while IFS= read -r p; do
      if [[ $1 == $p ]] && ! grep -qxF -- "$1" $d/failed-once 2> /dev/null; then
        echo "$1" >> $d/failed-once
        return 0
      fi
    done < $d/fail-once
  fi
  return 1
}
bearer=none list=
while [ $# -gt 0 ]; do
  case "$1" in
    -H) shift; h=$1
      case "$h" in @*) h=$(cat -- "${h#@}") ;; esac
      [ "$h" = "Authorization: Bearer `+token+`" ] && bearer=the-steps ;;
    -K) shift; list=$1 ;;
    --parallel-max | --connect-timeout | --speed-limit | --speed-time) shift ;;
    -*) ;;
    *) echo "fake curl: an operand outside the list: $1" >&2; exit 2 ;;
  esac
  shift
done
[ -n "$list" ] || { echo "fake curl: no -K list" >&2; exit 2; }
! grep -q -- '`+token+`' "$list" || echo list >> $d/leaks
status=0 url=
while IFS= read -r line; do
  case "$line" in
    'url = "'*'"') url=${line#url = \"}; url=${url%\"} ;;
    'output = "'*'"') out=${line#output = \"}; out=${out%\"}
      echo "$url $bearer" >> $d/urls
      if fails "$url" || [ ! -f "$d/store/${url##*/}" ]; then
        echo "curl: (22) The requested URL returned error: 404" >&2
        status=22
        continue
      fi
      cp -- "$d/store/${url##*/}" "$out" ;;
    *) echo "fake curl: a line it does not know: $line" >&2; exit 2 ;;
  esac
done < "$list"
exit $status
`, 0o755)
	return f
}

// serve stores content for its own digest, which it answers.
func (f *fakeCurl) serve(content string) string {
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	write(f.t, f.dir+"/store/"+digest, content, 0o644)
	return digest
}

// serveAs stores content under digest, whatever its own is.
func (f *fakeCurl) serveAs(digest, content string) {
	write(f.t, f.dir+"/store/"+digest, content, 0o644)
}

func (f *fakeCurl) addLine(name, line string) {
	file, err := os.OpenFile(f.dir+"/"+name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	fmt.Fprintln(file, line)
}

func (f *fakeCurl) failOn(pattern string)     { f.addLine("fail", pattern) }
func (f *fakeCurl) failOnceOn(pattern string) { f.addLine("fail-once", pattern) }

func (f *fakeCurl) read(name string) string {
	b, _ := os.ReadFile(f.dir + "/" + name)
	return string(b)
}

func (f *fakeCurl) calls() int { return strings.Count(f.read("calls"), "\n") }

// noLeaks fails the test when the token was on curl's argv or in its list, or, with secrets
// from files, in its environment.
func (f *fakeCurl) noLeaks(files bool) {
	f.t.Helper()
	leaks := f.read("leaks")
	if strings.Contains(leaks, "argv") || strings.Contains(leaks, "list") || files && leaks != "" {
		f.t.Fatalf("leaks %q", leaks)
	}
}

// baselinesStep is the fetch of the routes prefix, its later rounds after delays (the
// script's QITS_BASELINES_DELAYS, unset when delays is nil).
func baselinesStep(delays *string) PlanStep {
	s := platformFileStep(Publish, FetchBaselinesStep, "baselines.sh", checkTimeout)
	pre := "export QITS_BASELINES_PREFIX=routes\n"
	if delays != nil {
		pre += "export QITS_BASELINES_DELAYS=" + shellQuote(*delays) + "\n"
	}
	s.Script = pre + s.Script
	return s
}

func delays(s string) *string { return &s }

const (
	nodeMirror   = "http://172.21.0.1:47380/artifacts/registry"
	registryBase = "https://registry.qits.example.org"
	blobsPath    = "/artifacts/api/repositories/ci-baselines/blobs/"
)

func baselinesEnv(bin string, node bool) map[string]string {
	env := map[string]string{"PATH": bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/rel/1.0"}
	if node {
		env["QITS_MAVEN_REPOSITORY_URL"] = nodeMirror + "/artifacts/maven/maven"
	}
	return env
}

func baselineRef(t *testing.T, v *volume, rel, digest string) {
	t.Helper()
	write(t, v.root+"/rel/1.0/.baselines/routes/"+rel+".ref", "sha256:"+digest+"\n", 0o644)
}

// The fetch of baselines sends the step's bearer to the registry from a
// header file: never on curl's command line or in its list, and, from a
// runner that hands secrets as files (qits-3510), in no process's
// environment either. The token is dropped before the blobs are written
// into the worktree.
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
	curl := newFakeCurl(t)
	blob := "a baseline\n"
	digest := curl.serve(blob)
	baselineRef(t, v, "app/shot.png", digest)
	want, summary := registryBase+blobsPath+digest+" the-steps", "0 baseline blob(s) from the node mirror, 1 from the registry"
	if node {
		want, summary = nodeMirror+blobsPath+digest+" none", "1 baseline blob(s) from the node mirror, 0 from the registry"
	}
	out, code := v.run(baselinesStep(nil), baselinesEnv(curl.bin, node))
	if code != 0 || !strings.Contains(out, "pulled 1 baseline file(s) under routes") || !strings.Contains(out, summary) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	got, err := os.ReadFile(v.root + "/rel/1.0/routes/app/shot.png")
	if err != nil || string(got) != blob {
		t.Fatalf("%q %v", got, err)
	}
	if urls := strings.TrimSpace(curl.read("urls")); urls != want {
		t.Fatalf("urls %q", urls)
	}
	curl.noLeaks(files)
	v.noToken()
}

// pictures puts n pictures with distinct blobs in the worktree's .baselines and answers their
// digests by relative path.
func pictures(t *testing.T, v *volume, serve func(string) string, n int) map[string]string {
	t.Helper()
	out := map[string]string{}
	for i := range n {
		rel := fmt.Sprintf("app/page%02d/shot.png", i)
		digest := serve(fmt.Sprintf("picture %d\n", i))
		baselineRef(t, v, rel, digest)
		out[rel] = digest
	}
	return out
}

func materialized(t *testing.T, v *volume, pics map[string]string) {
	t.Helper()
	for rel, digest := range pics {
		got, err := os.ReadFile(v.root + "/rel/1.0/routes/" + rel)
		sum := sha256.Sum256(got)
		if err != nil || hex.EncodeToString(sum[:]) != digest {
			t.Fatalf("%s: %q %v", rel, got, err)
		}
	}
}

// One curl fetches every picture, not one per picture: a curl per blob
// looked the host up once per picture and flooded the resolver (qits-5359).
func TestBaselinesComeInOneCurlForAllPictures(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	v.secretFiles = true
	curl := newFakeCurl(t)
	pics := pictures(t, v, curl.serve, 40)
	out, code := v.run(baselinesStep(nil), baselinesEnv(curl.bin, true))
	if code != 0 || !strings.Contains(out, "40 baseline blob(s) from the node mirror, 0 from the registry") ||
		!strings.Contains(out, "pulled 40 baseline file(s) under routes") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if n := curl.calls(); n != 1 {
		t.Fatalf("curl ran %d times:\n%s", n, curl.read("calls"))
	}
	if !strings.Contains(curl.read("calls"), "--parallel") || !strings.Contains(curl.read("calls"), "--http1.1") {
		t.Fatalf("calls %q", curl.read("calls"))
	}
	materialized(t, v, pics)
	curl.noLeaks(true)
}

// A blob the node mirror does not have comes from the registry, with the
// step's bearer; the rest come from the mirror without it. dash runs it, as
// the fetch is POSIX sh.
func TestBaselinesTheMirrorMissesComeFromTheRegistry(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	v.shell = "dash"
	v.secretFiles = true
	curl := newFakeCurl(t)
	pics := pictures(t, v, curl.serve, 10)
	missed := map[string]bool{}
	for _, rel := range []string{"app/page02/shot.png", "app/page07/shot.png", "app/page09/shot.png"} {
		missed[pics[rel]] = true
		curl.failOn(nodeMirror + blobsPath + pics[rel])
	}
	out, code := v.run(baselinesStep(delays("")), baselinesEnv(curl.bin, true))
	if code != 0 || !strings.Contains(out, "7 baseline blob(s) from the node mirror, 3 from the registry") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if n := curl.calls(); n != 2 {
		t.Fatalf("curl ran %d times:\n%s", n, curl.read("calls"))
	}
	// The mirror downloads a miss before it answers, so its call waits 300 s for silence (qits-5360);
	// the registry call keeps the built-in 30 s.
	calls := strings.Split(strings.TrimSpace(curl.read("calls")), "\n")
	// curl takes the last value, so the 300 must come after the built-in 30.
	if i, j := strings.Index(calls[0], "--speed-time 30 "), strings.Index(calls[0], "--speed-time 300"); i < 0 || j < i {
		t.Fatalf("node call %q", calls[0])
	}
	if strings.Contains(calls[1], "--speed-time 300") || !strings.Contains(calls[1], "--speed-time 30 ") {
		t.Fatalf("registry call %q", calls[1])
	}
	for _, line := range strings.Split(strings.TrimSpace(curl.read("urls")), "\n") {
		url, bearer, _ := strings.Cut(line, " ")
		digest := url[strings.LastIndex(url, "/")+1:]
		switch {
		case strings.HasPrefix(url, nodeMirror) && bearer == "none":
		case strings.HasPrefix(url, registryBase) && bearer == "the-steps" && missed[digest]:
		default:
			t.Fatalf("a transfer %q:\n%s", line, curl.read("urls"))
		}
	}
	materialized(t, v, pics)
	curl.noLeaks(true)
	v.noToken()
}

// A blob that fails once comes in the next round, and only it is asked
// for again.
func TestBaselinesAreRetriedInTheNextRound(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	curl := newFakeCurl(t)
	pics := pictures(t, v, curl.serve, 5)
	flaky := pics["app/page03/shot.png"]
	curl.failOnceOn(registryBase + blobsPath + flaky)
	out, code := v.run(baselinesStep(delays("0")), baselinesEnv(curl.bin, false))
	if code != 0 || !strings.Contains(out, "0 baseline blob(s) from the node mirror, 5 from the registry") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if n := curl.calls(); n != 2 {
		t.Fatalf("curl ran %d times:\n%s", n, curl.read("calls"))
	}
	urls := strings.Split(strings.TrimSpace(curl.read("urls")), "\n")
	if len(urls) != 6 || urls[5] != registryBase+blobsPath+flaky+" the-steps" {
		t.Fatalf("urls %q", urls)
	}
	materialized(t, v, pics)
	curl.noLeaks(false)
}

// A blob that is not what its digest says fails the step, and nothing is
// written into the worktree.
func TestBaselinesRefuseABlobOfAnotherDigest(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	curl := newFakeCurl(t)
	pictures(t, v, curl.serve, 3)
	sum := sha256.Sum256([]byte("the real one\n"))
	digest := hex.EncodeToString(sum[:])
	curl.serveAs(digest, "another one\n")
	baselineRef(t, v, "app/bad.png", digest)
	out, code := v.run(baselinesStep(delays("0")), baselinesEnv(curl.bin, true))
	if code == 0 || !strings.Contains(out, "baseline blob "+digest+" digest mismatch (got ") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(v.root + "/rel/1.0/routes"); err == nil {
		t.Fatal("baselines were written after a mismatch")
	}
}

// A blob that never comes fails the step after the last round, and says
// which.
func TestBaselinesFailWhenABlobNeverComes(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	curl := newFakeCurl(t)
	pics := pictures(t, v, curl.serve, 3)
	gone := pics["app/page01/shot.png"]
	curl.failOn("*/" + gone)
	out, code := v.run(baselinesStep(delays("0 0")), baselinesEnv(curl.bin, true))
	if code != 1 || !strings.Contains(out, "could not fetch baseline blob "+gone) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// Three rounds, the mirror and the registry each.
	if n := curl.calls(); n != 6 {
		t.Fatalf("curl ran %d times:\n%s", n, curl.read("calls"))
	}
}

// The list and the options work with the real curl: a node mirror on
// 127.0.0.1 serves every blob, over a few connections rather than one per
// blob. It serves them all, so the step never reaches for the registry.
func TestBaselinesWithTheRealCurl(t *testing.T) {
	if _, err := os.Stat("/usr/bin/curl"); err != nil {
		t.Skip("no /usr/bin/curl")
	}
	v := newVolume(t, gitserver.New(t))
	v.secretFiles = true
	store := map[string]string{}
	var mu sync.Mutex
	pics := pictures(t, v, func(content string) string {
		sum := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(sum[:])
		mu.Lock()
		store[digest] = content
		mu.Unlock()
		return digest
	}, 40)
	var requests, conns atomic.Int64
	var bad atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			bad.Store("a bearer went to the node mirror")
		}
		digest, ok := strings.CutPrefix(r.URL.Path, "/artifacts/registry"+blobsPath)
		mu.Lock()
		content, found := store[digest]
		mu.Unlock()
		if !ok || !found {
			bad.Store("an unknown path " + r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, content)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	env := baselinesEnv(t.TempDir(), false)
	env["QITS_MAVEN_REPOSITORY_URL"] = srv.URL + "/artifacts/registry/artifacts/maven/maven"
	out, code := v.run(baselinesStep(delays("")), env)
	if code != 0 || !strings.Contains(out, "40 baseline blob(s) from the node mirror, 0 from the registry") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if strings.Contains(out, "DL%") {
		t.Fatalf("curl's progress meter is in the log:\n%s", out)
	}
	if b := bad.Load(); b != nil {
		t.Fatal(b)
	}
	if n := requests.Load(); n != 40 {
		t.Fatalf("%d requests", n)
	}
	t.Logf("%d requests over %d connections", requests.Load(), conns.Load())
	if n := conns.Load(); n > 16 {
		t.Fatalf("%d connections for 40 blobs", n)
	}
	materialized(t, v, pics)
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
			outside := t.TempDir()
			curl := newFakeCurl(t)
			baselineRef(t, v, "app/shot.png", curl.serve("a baseline\n"))
			plant(t, v.root, outside)
			out, code := v.run(baselinesStep(nil), baselinesEnv(curl.bin, false))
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
