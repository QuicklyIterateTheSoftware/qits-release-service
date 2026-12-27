package automations

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

type fakeBaselineServer struct {
	mu      sync.Mutex
	blobs   map[string][]byte
	meta    map[string]map[string]string
	heads   int
	uploads int
	failPut int
	server  *httptest.Server
}

func newFakeBaselineServer(t *testing.T) *fakeBaselineServer {
	t.Helper()
	fb := &fakeBaselineServer{
		blobs: map[string][]byte{},
		meta:  map[string]map[string]string{},
	}
	fb.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		prefix := "/artifacts/api/repositories/ci-baselines/blobs"
		switch {
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, prefix+"/"):
			id := strings.TrimPrefix(r.URL.Path, prefix+"/")
			fb.mu.Lock()
			fb.heads++
			_, ok := fb.blobs[id]
			fb.mu.Unlock()
			if ok {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost && r.URL.Path == prefix:
			body, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			id := hex.EncodeToString(sum[:])
			fb.mu.Lock()
			if fb.failPut != 0 {
				code := fb.failPut
				fb.mu.Unlock()
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"message":"forced failure"}`))
				return
			}
			fb.uploads++
			fb.blobs[id] = body
			fb.meta[id] = map[string]string{
				"content-type": r.Header.Get("Content-Type"),
				"repo":         r.Header.Get("X-Artifacts-Meta-git.repository.name"),
				"path":         r.Header.Get("X-Artifacts-Meta-qits.path"),
			}
			fb.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + id + `","existing":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	origBase := baselineRegistryBase
	origClient := baselineHTTPClient
	origWaits := baselineRetryWaits
	baselineRegistryBase = func(string) string { return fb.server.URL }
	baselineHTTPClient = fb.server.Client()
	baselineRetryWaits = []time.Duration{0, time.Millisecond}
	t.Cleanup(func() {
		fb.server.Close()
		baselineRegistryBase = origBase
		baselineHTTPClient = origClient
		baselineRetryWaits = origWaits
	})
	return fb
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestCliTapesWithBaselinesUploadsGifsAndCommitsRefsOnly(t *testing.T) {
	fb := newFakeBaselineServer(t)
	keepGif := []byte("GIF89a-kept-gif")
	keepRef := formatBaselineRef(shaHex(keepGif), int64(len(keepGif)))
	goneRef := formatBaselineRef(shaHex([]byte("GIF89a-gone")), 11)

	f := newFixture(t, "cli-tapes", nil,
		".gitignore", "/tapes/recordings/\n",
		".baselines/README.md", "# baselines\n",
		".baselines/tapes/recordings/keep.gif.ref", keepRef,
		".baselines/tapes/recordings/gone.gif.ref", goneRef,
		"tapes/prepare.sh", "export TAPE_READY=1\n",
		"tapes/a.tape", "Output x.gif\nType \"qits a\"\n",
		"tapes/keep.tape", "Output x.gif\nType \"qits keep\"\n",
		"tapes/golden/a.txt", "old-a\n",
		"tapes/golden/keep.txt", "same-keep\n",
		"tapes/golden/gone.txt", "gone\n",
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-platform-access-monorepo"

	// Put a stale gitignored GIF on the standing worktree to prove cli-tapes.sh
	// clears tapes/recordings/ and does not re-render or upload keep.gif.
	f.write(f.wt, "tapes/recordings/keep.gif", "GIF89a-stale-leftover")

	renderedGifs := filepath.Join(t.TempDir(), "rendered.log")
	f.runKind("cli-tapes", map[string]string{
		"vhs": `[ "$TAPE_READY" = 1 ] || exit 2
out=$(sed -n '1s/^Output //p' "$1")
case "$out" in
  tapes/golden/a.txt) echo new-a > "$out" ;;
  tapes/golden/keep.txt) echo same-keep > "$out" ;;
  *.gif)
    echo "$out" >> "` + renderedGifs + `"
    printf 'GIF89a-new-a' > "$out" ;;
esac
`})

	commit := f.javaCommit("cli-tapes",
		".baselines/tapes/recordings/a.gif.ref",
		".baselines/tapes/recordings/gone.gif.ref",
		"tapes/golden/a.txt",
		"tapes/golden/gone.txt",
	)

	// Only a.gif was rendered and uploaded; keep.gif was neither rendered nor uploaded.
	rendered, _ := os.ReadFile(renderedGifs)
	if strings.TrimSpace(string(rendered)) != "tapes/recordings/a.gif" {
		t.Fatalf("rendered gifs = %q, want only tapes/recordings/a.gif", string(rendered))
	}
	wantBytes := []byte("GIF89a-new-a")
	wantHash := shaHex(wantBytes)
	wantRef := formatBaselineRef(wantHash, int64(len(wantBytes)))
	if got := f.server("show", commit+":.baselines/tapes/recordings/a.gif.ref") + "\n"; got != wantRef {
		t.Fatalf("committed ref = %q, want %q", got, wantRef)
	}
	if fb.uploads != 1 || fb.heads != 1 {
		t.Fatalf("uploads=%d heads=%d, want 1 and 1", fb.uploads, fb.heads)
	}
	if m := fb.meta[wantHash]; m["content-type"] != "image/gif" || m["repo"] != "qits-platform-access-monorepo" || m["path"] != "tapes/recordings/a.gif" {
		t.Fatalf("unexpected upload meta: %+v", m)
	}
}

func TestCliTapesWithBaselinesSkipsUploadWhenAlreadyStored(t *testing.T) {
	fb := newFakeBaselineServer(t)
	gifBytes := []byte("GIF89a-already-there")
	hash := shaHex(gifBytes)
	fb.blobs[hash] = gifBytes

	f := newFixture(t, "cli-tapes", nil,
		".gitignore", "/tapes/recordings/\n",
		".baselines/README.md", "# baselines\n",
		"tapes/prepare.sh", "export TAPE_READY=1\n",
		"tapes/a.tape", "Output x.gif\n",
		"tapes/golden/a.txt", "same\n",
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-platform-access-monorepo"
	f.runKind("cli-tapes", map[string]string{
		"vhs": `out=$(sed -n '1s/^Output //p' "$1")
case "$out" in
  *.gif) printf 'GIF89a-already-there' > "$out" ;;
  *) echo same > "$out" ;;
esac
`})

	f.javaCommit("cli-tapes", ".baselines/tapes/recordings/a.gif.ref")
	if fb.heads != 1 || fb.uploads != 0 {
		t.Fatalf("heads=%d uploads=%d, want 1 and 0", fb.heads, fb.uploads)
	}
}

func TestBaselineUploadFailureStopsPush(t *testing.T) {
	fb := newFakeBaselineServer(t)
	fb.failPut = http.StatusBadGateway

	f := newFixture(t, "cli-tapes", nil,
		".gitignore", "/tapes/recordings/\n",
		".baselines/README.md", "# baselines\n",
		"tapes/prepare.sh", "export TAPE_READY=1\n",
		"tapes/a.tape", "Output x.gif\n",
		"tapes/golden/a.txt", "same\n",
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-platform-access-monorepo"
	f.runKind("cli-tapes", map[string]string{
		"vhs": `out=$(sed -n '1s/^Output //p' "$1")
case "$out" in
  *.gif) printf 'GIF89a-new' > "$out" ;;
  *) echo same > "$out" ;;
esac
`})

	if code := f.publish(); code != ExitPushRefused {
		t.Fatalf("code=%d stderr=%s, want ExitPushRefused (%d)", code, f.stderr.String(), ExitPushRefused)
	}
	if refs := strings.TrimSpace(f.server("for-each-ref", "refs/heads/rel/x-rr-1/auto/cli-tapes")); refs != "" {
		t.Fatalf("commit was pushed despite failed baseline upload: %s", refs)
	}
}

func TestForgedBaselineRefWithoutRenderedFileIsRefused(t *testing.T) {
	_ = newFakeBaselineServer(t)
	k, _ := KindOf("cli-tapes")
	origRef := formatBaselineRef(shaHex([]byte("GIF89a-orig")), 11)
	forgedRef := formatBaselineRef(shaHex([]byte("GIF89a-forged")), 13)

	f := newFixture(t, "cli-tapes", k.Paths,
		".gitignore", "/tapes/recordings/\n",
		".baselines/README.md", "# baselines\n",
		".baselines/tapes/recordings/a.gif.ref", origRef,
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-platform-access-monorepo"
	// Tamper with the tracked .ref without rendering tapes/recordings/a.gif.
	f.write(f.wt, ".baselines/tapes/recordings/a.gif.ref", forgedRef)

	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "without rendering its baseline file") {
		t.Fatalf("code=%d stderr=%s", code, f.stderr.String())
	}
}

func TestScreenshotBaselinesWithBaselinesDirUploadsAndCommitsRefs(t *testing.T) {
	fb := newFakeBaselineServer(t)
	keptPng := []byte("\x89PNG\r\n\x1a\nkept")
	keptRef := formatBaselineRef(shaHex(keptPng), int64(len(keptPng)))
	prunedRef := formatBaselineRef(shaHex([]byte("gone")), 4)

	f := newFixture(t, "screenshot-baselines", nil,
		".gitignore", "/src/**/__screenshots__/\n/src/testing/browser/freezes/\n",
		".baselines/README.md", "# baselines\n",
		".baselines/src/app/__screenshots__/kept.png.ref", keptRef,
		".baselines/src/app/__screenshots__/pruned.png.ref", prunedRef,
		"package.json", `{"scripts":{"test:browser":"vitest","screenshots:prune":"prune"}}`+"\n",
		"src/testing/browser/renderer.txt", "chromium 1\n",
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-landing-app"

	f.runKind("screenshot-baselines", map[string]string{
		"npm": `case "$1 ${2:-}" in
  "ci --ignore-scripts") mkdir -p node_modules ;;
  "run test:browser")
    mkdir -p src/app/__screenshots__ src/testing/browser/freezes
    printf '\x89PNG\r\n\x1a\nchanged' > src/app/__screenshots__/new.png
    printf '<html>ok</html>' > src/testing/browser/freezes/page.html
    echo '["/"]' > src/testing/browser/routes.json ;;
  "run --if-present")
    rm -f .baselines/src/app/__screenshots__/pruned.png.ref ;;
esac
`})

	commit := f.javaCommit("screenshot-baselines",
		".baselines/src/app/__screenshots__/new.png.ref",
		".baselines/src/app/__screenshots__/pruned.png.ref",
		".baselines/src/testing/browser/freezes/page.html.ref",
		"src/testing/browser/routes.json",
	)
	if fb.uploads != 2 {
		t.Fatalf("uploads=%d, want 2", fb.uploads)
	}
	if got := f.server("show", commit+":.baselines/src/app/__screenshots__/kept.png.ref") + "\n"; got != keptRef {
		t.Fatalf("skipped baseline ref was altered: %q", got)
	}
}

// An Angular route folder is named [slug], [repo]: its shots and their refs
// are baselines like any other (qits-3953: every landing baselines run was
// refused on them).
func TestScreenshotBaselinesInRouteFolders(t *testing.T) {
	fb := newFakeBaselineServer(t)
	keptPng := []byte("\x89PNG\r\n\x1a\nkept")
	keptRef := formatBaselineRef(shaHex(keptPng), int64(len(keptPng)))
	prunedRef := formatBaselineRef(shaHex([]byte("gone")), 4)

	f := newFixture(t, "screenshot-baselines", nil,
		".gitignore", "/src/**/__screenshots__/\n/src/testing/browser/freezes/\n",
		".baselines/README.md", "# baselines\n",
		".baselines/src/app/routes/[slug]/__screenshots__/kept.png.ref", keptRef,
		".baselines/src/app/routes/[slug]/__screenshots__/pruned.png.ref", prunedRef,
		"package.json", `{"scripts":{"test:browser":"vitest","screenshots:prune":"prune"}}`+"\n",
		"src/testing/browser/renderer.txt", "chromium 1\n",
	)
	f.env["QITS_CI_REPO_NAME"] = "qits-landing-app"

	f.runKind("screenshot-baselines", map[string]string{
		"npm": `case "$1 ${2:-}" in
  "ci --ignore-scripts") mkdir -p node_modules ;;
  "run test:browser")
    mkdir -p "src/app/routes/[slug]/__screenshots__" src/testing/browser/freezes
    printf '\x89PNG\r\n\x1a\nchanged' > "src/app/routes/[slug]/__screenshots__/new.png"
    printf '<html>ok</html>' > src/testing/browser/freezes/page.html
    echo '["/"]' > src/testing/browser/routes.json ;;
  "run --if-present")
    rm -f ".baselines/src/app/routes/[slug]/__screenshots__/pruned.png.ref" ;;
esac
`})

	commit := f.javaCommit("screenshot-baselines",
		".baselines/src/app/routes/[slug]/__screenshots__/new.png.ref",
		".baselines/src/app/routes/[slug]/__screenshots__/pruned.png.ref",
		".baselines/src/testing/browser/freezes/page.html.ref",
		"src/testing/browser/routes.json",
	)
	if fb.uploads != 2 {
		t.Fatalf("uploads=%d, want 2", fb.uploads)
	}
	if got := f.server("show", commit+":.baselines/src/app/routes/[slug]/__screenshots__/kept.png.ref") + "\n"; got != keptRef {
		t.Fatalf("skipped baseline ref was altered: %q", got)
	}
}

func TestCliTapesCheckOutputsIncludesBaselineRefs(t *testing.T) {
	k, _ := KindOf("cli-tapes")
	all := githost.Changes{Files: []githost.FileChange{
		{Path: ".baselines/tapes/recordings/a.gif.ref", NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("a", 40))},
		{Path: "tapes/golden/a.txt", NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("b", 40))},
		{Path: ".baselines/README.md", NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("c", 40))},
	}}
	in, err := Manifest(k, all)
	if err != nil {
		t.Fatal(err)
	}
	if in.References != "" || in.Digests != "" {
		t.Fatalf("cli-tapes compares its references in the manifest, yet carries them apart: %+v", in)
	}
	got := in.Manifest
	if !strings.Contains(got, ".baselines/tapes/recordings/a.gif.ref") || !strings.Contains(got, "tapes/golden/a.txt") || strings.Contains(got, ".baselines/README.md") {
		t.Fatalf("unexpected cli-tapes check manifest:\n%s", got)
	}
}

// The update run only lists what the app's check finds (qits-4746), so the
// app's screenshots:check runs after it, outside update mode, and fails the run.
func TestScreenshotBaselinesFailsOnTheAppsCheck(t *testing.T) {
	k, _ := KindOf("screenshot-baselines")
	bin, wt := t.TempDir(), t.TempDir()
	npm := `#!/bin/bash
set -eu
case "$*" in
  "run --if-present screenshots:check")
    [ -z "${UPDATE_SNAPSHOT:-}" ] || exit 0
    echo "1 state(s) no screenshot shows" >&2
    exit 7 ;;
esac
`
	for p, content := range map[string]string{
		filepath.Join(bin, "npm"):         npm,
		filepath.Join(wt, "package.json"): `{"scripts":{"test:browser":"vitest"}}`,
	} {
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", "set -eu\n"+k.Script)
	cmd.Dir = wt
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "QITS_DOMAIN=" + domain}
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 7 || !strings.Contains(string(out), "no screenshot shows") {
		t.Fatalf("err=%v\n%s", err, out)
	}
}

// seededRun is a screenshot run whose files are the ones the fold's references
// name: n screenshots and one freeze, and a freeze reference of a deleted spec.
func seededRun(t *testing.T, n int, orphan bool) (*fixture, map[string][]byte) {
	t.Helper()
	files := []string{
		".gitignore", "/src/**/__screenshots__/\n/src/testing/browser/freezes/\n",
		".baselines/README.md", "# baselines\n",
		"src/testing/browser/renderer.txt", "chromium 1\n",
	}
	blobs, rendered := map[string][]byte{}, map[string]string{"src/testing/browser/freezes/page.html": "<html>ok</html>"}
	for i := range n {
		rendered[fmt.Sprintf("src/app/__screenshots__/%02d.png", i)] = fmt.Sprintf("\x89PNG\r\n\x1a\n%d", i)
	}
	// Two files of one content are one blob.
	rendered["src/app/__screenshots__/twin.png"] = rendered["src/app/__screenshots__/00.png"]
	for p, content := range rendered {
		files = append(files, baselineRefPath(p), formatBaselineRef(shaHex([]byte(content)), int64(len(content))))
		blobs[shaHex([]byte(content))] = []byte(content)
	}
	if orphan {
		files = append(files, ".baselines/src/testing/browser/freezes/gone.html.ref", formatBaselineRef(shaHex([]byte("gone")), 4))
	}
	k, _ := KindOf("screenshot-baselines")
	f := newFixture(t, k.Name, k.Paths, files...)
	f.env["QITS_CI_REPO_NAME"] = "qits-landing-app"
	for p, content := range rendered {
		f.write(f.wt, p, content)
	}
	return f, blobs
}

// A new platform's store is empty and the fold's references name what the run
// rendered (qits-4843): nothing is committed, and every blob is uploaded, once.
func TestUnchangedBaselinesTheStoreLacksAreUploaded(t *testing.T) {
	fb := newFakeBaselineServer(t)
	f, blobs := seededRun(t, 30, false)
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if s := f.summary(); s.Commit != nil {
		t.Fatalf("an unchanged run committed: %+v", s)
	}
	if len(fb.blobs) != len(blobs) || fb.uploads != len(blobs) {
		t.Fatalf("%d uploads, %d blobs, want %d", fb.uploads, len(fb.blobs), len(blobs))
	}
	for id := range blobs {
		if fb.blobs[id] == nil {
			t.Fatalf("%s was not uploaded", id)
		}
	}
	if fb.meta[shaHex([]byte("<html>ok</html>"))]["path"] != "src/testing/browser/freezes/page.html" {
		t.Fatalf("%v", fb.meta)
	}
}

// A store that has them is asked for the sample, never for every file.
func TestUnchangedBaselinesTheStoreHasCostASampleAlone(t *testing.T) {
	fb := newFakeBaselineServer(t)
	f, blobs := seededRun(t, 30, false)
	fb.blobs = blobs
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if fb.heads != baselineSample || fb.uploads != 0 {
		t.Fatalf("heads=%d uploads=%d, want %d and 0", fb.heads, fb.uploads, baselineSample)
	}
}

// Before the first release the service says so, and every file is asked for: a
// sample would miss the one blob an interrupted run left out.
func TestBeforeTheFirstReleaseEveryBaselineIsAskedFor(t *testing.T) {
	fb := newFakeBaselineServer(t)
	f, blobs := seededRun(t, 30, false)
	lost := shaHex([]byte("<html>ok</html>"))
	for id, b := range blobs {
		if id != lost {
			fb.blobs[id] = b
		}
	}
	for k, v := range (Rules{Kind: "screenshot-baselines", AllBaselines: true}).Env() {
		if k == EnvAllBaselines {
			f.env[k] = v
		}
	}
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if fb.uploads != 1 || fb.blobs[lost] == nil || fb.heads != len(blobs) {
		t.Fatalf("heads=%d uploads=%d", fb.heads, fb.uploads)
	}
}

// A failed upload of an unchanged run fails the step: read as fresh, the
// release would end on the missing blob.
func TestAnUnchangedRunWhoseUploadFailsIsNotFresh(t *testing.T) {
	fb := newFakeBaselineServer(t)
	fb.failPut = http.StatusBadGateway
	f, _ := seededRun(t, 1, false)
	if code := f.publish(); code != ExitPushRefused || strings.Contains(f.stdout.String(), SummaryPrefix) {
		t.Fatalf("%d %s", code, f.stdout.String())
	}
}

// The reference of a freeze no run writes any more goes: no run could upload
// its blob to a new platform, and the release fetches every freeze.
func TestTheReferenceOfAFreezeNobodyWritesIsRemoved(t *testing.T) {
	fb := newFakeBaselineServer(t)
	f, blobs := seededRun(t, 1, true)
	fb.blobs = blobs
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.pushed("screenshot-baselines", ".baselines/src/testing/browser/freezes/gone.html.ref")

	// A run that wrote no freeze at all removes none.
	f, blobs = seededRun(t, 1, true)
	fb.blobs = blobs
	fb.blobs[shaHex([]byte("gone"))] = []byte("gone")
	if err := os.RemoveAll(filepath.Join(f.wt, "src/testing/browser/freezes")); err != nil {
		t.Fatal(err)
	}
	if code := f.publish(); code != 0 || f.summary().Commit != nil {
		t.Fatalf("%d %s %s", code, f.stdout.String(), f.stderr.String())
	}
}

// changedOnlyRun is seededRun as a run told to leave out unchanged files
// leaves it: no screenshot, and of the freezes the manifest alone, which names
// pages.
func changedOnlyRun(t *testing.T, fb *fakeBaselineServer, pages ...string) *fixture {
	t.Helper()
	f, blobs := seededRun(t, 30, true)
	fb.blobs = blobs
	fb.blobs[shaHex([]byte("gone"))] = []byte("gone")
	for _, dir := range []string{"src/app/__screenshots__", "src/testing/browser/freezes"} {
		if err := os.RemoveAll(filepath.Join(f.wt, dir)); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for _, p := range pages {
		names = append(names, `{"file":"`+p+`"}`)
	}
	f.write(f.wt, "src/testing/browser/freezes/manifest.json", `{"freezes":[`+strings.Join(names, ",")+`]}`)
	for k, v := range (Rules{Kind: "screenshot-baselines", ChangedOnly: true}).Env() {
		if k == EnvChangedOnly {
			f.env[k] = v
		}
	}
	return f
}

// A file the run left out as unchanged keeps its reference; the reference of a
// page the manifest no longer names goes (qits-5506).
func TestAnUnwrittenUnchangedBaselineKeepsItsReference(t *testing.T) {
	const manifest, gone = ".baselines/src/testing/browser/freezes/manifest.json.ref", ".baselines/src/testing/browser/freezes/gone.html.ref"
	fb := newFakeBaselineServer(t)
	f := changedOnlyRun(t, fb, "page.html", "gone.html")
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.pushed("screenshot-baselines", manifest)
	if fb.uploads != 1 {
		t.Fatalf("%d uploads, want the manifest's alone", fb.uploads)
	}

	f = changedOnlyRun(t, fb, "page.html")
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.pushed("screenshot-baselines", gone, manifest)
}

// A page the manifest names must be in the worktree or have a reference.
func TestAPageWithNeitherFileNorReferenceIsRefused(t *testing.T) {
	f := changedOnlyRun(t, newFakeBaselineServer(t), "page.html", "new.html")
	if code := f.publish(); code == 0 || !strings.Contains(f.stderr.String(), "names new.html, which has neither a file nor a reference") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f = changedOnlyRun(t, newFakeBaselineServer(t))
	f.write(f.wt, "src/testing/browser/freezes/manifest.json", "no json")
	if code := f.publish(); code == 0 || !strings.Contains(f.stderr.String(), "is no freeze manifest") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
}

// What the store lacks cannot come from a run that left it out.
func TestAStoreThatLacksWhatTheRunLeftOutFailsTheStep(t *testing.T) {
	fb := newFakeBaselineServer(t)
	f := changedOnlyRun(t, fb, "page.html", "gone.html")
	fb.blobs = map[string][]byte{}
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "regenerate --kind screenshot-baselines") || fb.uploads != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
}
