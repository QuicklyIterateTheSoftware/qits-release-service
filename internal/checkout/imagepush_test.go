package checkout_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// pushVolume is a request's volume with the layout of the release image
// img-0123456789abcdef in it, and a fake skopeo that records each push in
// seen; it answers the digest want.
type pushVolume struct {
	root, bin, seen, layout string
}

const pushLayoutOwner = "img-0123456789abcdef"

func newPushVolume(t *testing.T, answers string) pushVolume {
	t.Helper()
	v := pushVolume{root: t.TempDir(), bin: t.TempDir(), seen: t.TempDir()}
	v.layout = filepath.Join(v.root, checkout.ImageLayout(pushLayoutOwner))
	for p, body := range map[string]string{
		"oci-layout":          `{"imageLayoutVersion":"1.0.0"}`,
		"index.json":          `{"schemaVersion":2,"manifests":[]}`,
		"blobs/sha256/0123ab": "a layer",
	} {
		write(t, filepath.Join(v.layout, p), body)
	}
	// The request's git store, which the checkout made (qits-3510).
	write(t, filepath.Join(v.root, "git", "HEAD"), "ref: refs/heads/main\n")
	program(t, filepath.Join(v.bin, "sleep"), "#!/bin/bash\necho \"$1\" >> '"+v.seen+"/pauses'\n")
	program(t, filepath.Join(v.bin, "skopeo"), `#!/bin/bash
digestfile='' src=''
while [ $# -gt 0 ]; do
  case "$1" in
    --digestfile) digestfile=$2; shift ;;
    oci:*) src=${1#oci:} ;;
    docker://*) echo "$1" >> "`+v.seen+`/pushed" ;;
  esac
  shift
done
echo "$src" > "`+v.seen+`/src"
stat -c '%d %i' "$src/blobs/sha256/0123ab" > "`+v.seen+`/blob"
if [ -e "`+v.seen+`/nospace" ]; then
  echo 'time="2026-12-20T14:00:00Z" level=fatal msg="writing blob: write /var/tmp/container_images_storage123: no space left on device"'
  exit 1
fi
# The nth call fails with the text of the file fail.<n>, or of fail.
n=$(wc -l < "`+v.seen+`/pushed")
for f in "`+v.seen+`/fail.$n" "`+v.seen+`/fail"; do
  if [ -e "$f" ]; then cat "$f"; exit 1; fi
done
printf '%s' '`+answers+`' > "$digestfile"
`)
	return v
}

// program writes a program a test starts at once. No other test forks
// while it is open for writing: the child would hold it open, and its start
// would fail with "text file busy".
func program(t *testing.T, p, body string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	write(t, p, body)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// push runs ImagePushScript on v with path as its PATH.
func (v pushVolume) push(t *testing.T, path string) (string, int) {
	t.Helper()
	return v.pushUntil(t, path, 1200)
}

// pushUntil is push, with no new try from until seconds after its start.
func (v pushVolume) pushUntil(t *testing.T, path string, until int) (string, int) {
	t.Helper()
	auth := filepath.Join(t.TempDir(), "QITS_IMAGE_BUILD_REGISTRY_AUTH")
	write(t, auth, `{"auths":{"registry.qits.example.org":{"auth":"dG9rZW46c2VjcmV0"}}}`)
	cmd := exec.Command("bash", "-c", checkout.ImagePushScript)
	cmd.Env = []string{"PATH=" + path, "QITS_RELEASE_ROOT=" + v.root,
		"QITS_IMAGE_PUSH_LAYOUT=" + checkout.ImageLayout(pushLayoutOwner),
		"QITS_IMAGE_PUSH_NAMES=registry.qits.example.org/qits/x:1.0.0,registry.qits.example.org/qits/x:latest",
		"QITS_IMAGE_PUSH_DIGEST=" + fakeDigest,
		"QITS_IMAGE_PUSH_RETRY_UNTIL=" + strconv.Itoa(until),
		"QITS_IMAGE_BUILD_REGISTRY_AUTH_FILE=" + auth}
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// pushed are the names the fake skopeo pushed.
func (v pushVolume) pushed() []string {
	b, err := os.ReadFile(filepath.Join(v.seen, "pushed"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// qits-4259: the push lands the build's image under each of its names and
// answers the digest the build made.
func TestThePushLandsTheBuildsImageUnderEachName(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 0 || !strings.Contains(out, "QITS_IMAGE_DIGEST="+fakeDigest) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := v.pushed(); len(got) != 2 || got[0] != "docker://registry.qits.example.org/qits/x:1.0.0" || got[1] != "docker://registry.qits.example.org/qits/x:latest" {
		t.Fatalf("pushed %v", got)
	}
}

// qits-4259: a push that lands under another digest than the build made
// fails: the release never records an image it did not build.
func TestAPushUnderAnotherDigestFails(t *testing.T) {
	v := newPushVolume(t, "sha256:"+strings.Repeat("f", 64))
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 2 || strings.Contains(out, "QITS_IMAGE_DIGEST=") || !strings.Contains(out, "the build made "+fakeDigest) || len(v.pushed()) != 1 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// pauses are the seconds the push waited before each further try.
func (v pushVolume) pauses() []string {
	b, _ := os.ReadFile(filepath.Join(v.seen, "pauses"))
	return strings.Fields(string(b))
}

// Errors in the form skopeo 1.9.3 prints them (tried against a registry
// that answers so).
const (
	skopeoV1      = `time="2026-12-24T07:58:33Z" level=fatal msg="trying to reuse blob sha256:da0a at destination: can't talk to a V1 container registry"`
	skopeoTimeout = `time="2026-12-24T07:58:33Z" level=fatal msg="trying to reuse blob sha256:da0a at destination: pinging container registry registry.qits.example.org: Get \"https://registry.qits.example.org/v2/\": dial tcp 10.0.0.1:443: i/o timeout"`
	skopeo503     = `time="2026-12-24T07:58:33Z" level=fatal msg="writing blob: initiating layer upload to /v2/qits/x/blobs/uploads/ in registry.qits.example.org: received unexpected HTTP status: 503 Service Unavailable"`
)

// qits-5117: errors that pass are tried again, for each name anew; the log
// says each try with its error, and the digest is the build's.
func TestAPushTriesAPassingErrorAgain(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	for n, text := range map[string]string{"1": skopeoV1, "2": skopeo503, "4": skopeoTimeout} {
		write(t, filepath.Join(v.seen, "fail."+n), text+"\n")
	}
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 0 || strings.Count(out, "QITS_IMAGE_DIGEST="+fakeDigest) != 1 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	version, latest := "registry.qits.example.org/qits/x:1.0.0", "registry.qits.example.org/qits/x:latest"
	want := strings.Join([]string{
		skopeoV1, "qits-release: try 1 of 5 to push " + version + " failed with the error above; trying again in 5 s",
		skopeo503, "qits-release: try 2 of 5 to push " + version + " failed with the error above; trying again in 10 s",
		"qits-release: pushed " + version,
		skopeoTimeout, "qits-release: try 1 of 5 to push " + latest + " failed with the error above; trying again in 5 s",
		"qits-release: pushed " + latest,
	}, "\n")
	if !strings.Contains(out, want) {
		t.Fatalf("the log is\n%s\nwant in it\n%s", out, want)
	}
	if got := v.pauses(); !slices.Equal(got, []string{"5", "10", "5"}) || len(v.pushed()) != 5 {
		t.Fatalf("paused %v, pushed %v", got, v.pushed())
	}
}

// qits-5117: an error that stays fails the push after five tries, with the
// error as skopeo printed it, and pushes no further name.
func TestAPushGivesUpOnAnErrorThatStays(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	write(t, filepath.Join(v.seen, "fail"), skopeoTimeout+"\n")
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 1 || strings.Contains(out, "QITS_IMAGE_DIGEST=") || strings.Count(out, skopeoTimeout) != 5 ||
		!strings.HasSuffix(out, skopeoTimeout+"\nqits-release: registry.qits.example.org/qits/x:1.0.0 could not be pushed: skopeo exited with 1 on try 5 of 5; that was the last try\n") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := v.pauses(); !slices.Equal(got, []string{"5", "10", "20", "40"}) || len(v.pushed()) != 5 {
		t.Fatalf("paused %v, pushed %v", got, v.pushed())
	}
}

// qits-5117: no try begins once too little of the push's time is left.
func TestAPushStartsNoTryItHasNoTimeFor(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	write(t, filepath.Join(v.seen, "fail"), skopeo503+"\n")
	out, code := v.pushUntil(t, v.bin+":/usr/bin:/bin", 5)
	if code != 1 || !strings.Contains(out, skopeo503) || !strings.Contains(out, "on try 1 of 5; too little of the push's time is left") || len(v.pauses()) != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// qits-5117: what no later try can change is not tried again.
func TestAPushTriesNoLastingErrorAgain(t *testing.T) {
	for name, text := range map[string]string{
		"no sign-in":       "trying to reuse blob sha256:da0a at destination: checking whether a blob sha256:da0a exists in registry.qits.example.org/qits/x: unauthorized: authentication required",
		"a refused token":  "trying to reuse blob sha256:da0a at destination: unable to retrieve auth token: invalid username/password: unauthorized: the idp refused these credentials",
		"denied":           "writing blob: initiating layer upload to /v2/qits/x/blobs/uploads/ in registry.qits.example.org: denied: only a CI run publishes",
		"a bare 403":       "trying to reuse blob sha256:da0a at destination: failed to read from destination repository qits/x: 403 (Forbidden)",
		"an unknown name":  "writing blob: initiating layer upload to /v2/qits/x/blobs/uploads/ in registry.qits.example.org: name unknown: no such image repository",
		"a bad manifest":   "writing manifest: uploading manifest 1.0.0 to registry.qits.example.org/qits/x: manifest invalid: manifest invalid",
		"no layout":        "initializing source oci:/work/layout:: open /work/layout/index.json: no such file or directory",
		"no manifest":      "determining manifest MIME type for oci:/work/layout:: open /work/layout/blobs/sha256/45af: no such file or directory",
		"no layer":         "reading blob sha256:b1dd: open /work/layout/blobs/sha256/b1dd: no such file or directory",
		"a changed layer":  `writing blob: Patch \"https://registry.qits.example.org/v2/qits/x/blobs/uploads/1\": happened during read: Digest did not match, expected sha256:b1dd, got sha256:475d`,
		"a closed layer":   "reading blob sha256:b1dd: open /work/layout/blobs/sha256/b1dd: permission denied",
		"a refused digest": "writing blob: uploading layer to https://registry.qits.example.org/v2/qits/x/blobs/uploads/1: digest invalid: provided digest did not match uploaded content",
	} {
		t.Run(name, func(t *testing.T) {
			v := newPushVolume(t, fakeDigest)
			line := `time="2026-12-24T07:58:33Z" level=fatal msg="` + text + `"`
			write(t, filepath.Join(v.seen, "fail"), line+"\n")
			out, code := v.push(t, v.bin+":/usr/bin:/bin")
			if code != 1 || !strings.Contains(out, line+"\n") || !strings.Contains(out, "on try 1 of 5; another try would not change that") || len(v.pushed()) != 1 || len(v.pauses()) != 0 {
				t.Fatalf("(%d):\n%s", code, out)
			}
		})
	}
}

// qits-4259: a preparer without skopeo fails, and says so; nothing is
// pushed or recorded as pushed.
func TestAPushWithoutSkopeoFailsClearly(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	empty := t.TempDir()
	for _, tool := range []string{"bash", "cat", "comm", "cp", "find", "grep", "head", "mkdir", "mktemp", "rm", "sort"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skip(tool, "is not here")
		}
		if err := os.Symlink(p, filepath.Join(empty, tool)); err != nil {
			t.Fatal(err)
		}
	}
	out, code := v.push(t, empty)
	if code != 2 || !strings.Contains(out, "skopeo is not in this preparer's image") || strings.Contains(out, "QITS_IMAGE_DIGEST=") {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// qits-4259: the preparer shows every request's directory and holds other
// requests' secret files, so a push reads no layout through a link the
// repository's code planted: not on the way to the layout, not the layout
// itself, not in it. It refuses, and pushes nothing.
func TestThePushReadsNoLayoutThroughALink(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, v pushVolume, outside string){
		"a blob": func(t *testing.T, v pushVolume, outside string) {
			blob := filepath.Join(v.layout, "blobs", "sha256", "0123ab")
			if err := os.Remove(blob); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "token"), blob); err != nil {
				t.Fatal(err)
			}
		},
		"a directory in it": func(t *testing.T, v pushVolume, outside string) {
			blobs := filepath.Join(v.layout, "blobs")
			if err := os.RemoveAll(blobs); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, blobs); err != nil {
				t.Fatal(err)
			}
		},
		"the layout": func(t *testing.T, v pushVolume, outside string) {
			if err := os.RemoveAll(v.layout); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, v.layout); err != nil {
				t.Fatal(err)
			}
		},
		"its parent": func(t *testing.T, v pushVolume, outside string) {
			parent := filepath.Dir(v.layout)
			if err := os.Rename(parent, filepath.Join(outside, "images")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "images"), parent); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := newPushVolume(t, fakeDigest)
			outside := t.TempDir()
			write(t, filepath.Join(outside, "token"), "another request's token")
			plant(t, v, outside)
			out, code := v.push(t, v.bin+":/usr/bin:/bin")
			if code != 2 || !strings.Contains(out, "link") || strings.Contains(out, "QITS_IMAGE_DIGEST=") {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if got := v.pushed(); len(got) != 0 {
				t.Fatalf("pushed %v through a link", got)
			}
			// qits-4285: the push removes its layout, never what a link
			// leads to.
			if b, err := os.ReadFile(filepath.Join(outside, "token")); err != nil || string(b) != "another request's token" {
				t.Fatalf("the push touched what the link leads to: %q %v", b, err)
			}
			if name == "its parent" {
				if _, err := os.Stat(filepath.Join(outside, "images", pushLayoutOwner, "index.json")); err != nil {
					t.Fatalf("the push removed a layout through a link: %v", err)
				}
			}
		})
	}
}

// qits-4259: the push, when the registry refuses it, fails the image with
// what the push said, and its token is deleted.
func TestAFailedPushFailsTheImage(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	write(t, filepath.Join(dir, "push-fails"), "")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := ownBuilds(f)
	b := ownImage(f, r)
	var st checkout.ImageState
	f.until("the image is done", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "the registry is down") || !strings.Contains(st.Detail, "imgp-") {
		t.Fatalf("%+v", st)
	}
	// qits-4285: the image FAILED, and its layout left the volume.
	noLayoutLeft(t, tgt.Volume(b.WorkKey), ownerRefOf(t, f))
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live, want 0", f.creds.liveCount())
	}
}

// qits-4259: the service restarts while the preparer pushes an image. The
// restarted service finds the push in the preparer, follows it, and the
// image is built with its digest; nothing builds or pushes twice.
func TestARestartFollowsThePushInThePreparer(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	hold := filepath.Join(dir, "push-hold")
	write(t, hold, "")
	t.Cleanup(func() { _ = os.Remove(hold) })
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	sb := ownBuilds(f)
	f.until("the preparer pushes", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(builds(t, dir, "push-started")) == 1
	})
	f.restart()
	_ = os.Remove(hold)
	builtBy(t, f, ownBuilds(f), b)
	if n := len(ownRuns(tgt)); n != 1 {
		t.Fatalf("%d own builds ran, want 1", n)
	}
	if n := len(builds(t, dir, "skopeo-args")); n != 1 {
		t.Fatalf("skopeo ran %d times, want 1", n)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live, want 0", f.creds.liveCount())
	}
}

// When a preparer image push (imgp-*) exits, checkout's readStates notices it
// on the pass its step daemon's Exited wakes and fires OnReleaseProgress so ReleasePass
// marks the image BUILT and starts the next image or publish step immediately.
func TestOnReleaseProgressFiresWhenPreparerImagePushExits(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	hold := filepath.Join(dir, "push-hold")
	write(t, hold, "")
	t.Cleanup(func() { _ = os.Remove(hold) })
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	sb := ownBuilds(f)
	f.until("the preparer push is running", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(builds(t, dir, "push-started")) == 1
	})
	wakes := 0
	f.s.OnReleaseProgress = func() { wakes++ }
	f.pass()
	if wakes != 0 {
		t.Fatalf("OnReleaseProgress fired %d times while push is still running, want 0", wakes)
	}
	_ = os.Remove(hold)
	f.until("checkout sees the preparer push exit and wakes ReleasePass", func() bool {
		return wakes > 0
	})
	st, err := sb.Build(f.ctx, b)
	if err != nil || st.State != checkout.ImageBuilt {
		t.Fatalf("after wake = %+v %v", st, err)
	}
}

// withheld makes tgt refuse every log read of a preparer push, as the step
// daemon withholds the log of a step that took a secret once it restarted
// (target.ErrLogWithheld; under qits-system's commands, qwoeo-rr-30 and
// qprod-rr-40).
func withheld(tgt *targettest.Fake) {
	tgt.LogHook = func(execID string, page target.LogPage) (target.LogPage, error) {
		if strings.HasPrefix(execID, "imgp-") {
			return target.LogPage{}, fmt.Errorf("%w: %s", target.ErrLogWithheld, daemonproto.Withheld)
		}
		return page, nil
	}
}

// qits-4267: the step daemon restarts while the preparer pushes a large
// image, and withholds the push's log. The push exited 0, which it
// does only once it pushed the digest its build made: the image is BUILT
// with that digest, never FAILED for a digest it did not read.
func TestAPushWhoseLogIsWithheldRecordsTheBuildsDigest(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	withheld(tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	builtBy(t, f, ownBuilds(f), ownImage(f, r))
}

// qits-4267: a push that exits 0 and whose log reads to its end without a
// digest fails, and says so.
func TestAPushWhoseLogNamesNoDigestFails(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	tgt.LogHook = func(execID string, page target.LogPage) (target.LogPage, error) {
		if strings.HasPrefix(execID, "imgp-") {
			page.Text = strings.ReplaceAll(page.Text, "QITS_IMAGE_DIGEST=", "")
		}
		return page, nil
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	st := doneBy(t, f, ownBuilds(f), ownImage(f, r))
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "answered no digest: its log names no digest") {
		t.Fatalf("%+v", st)
	}
}

// qits-4267: a push that fails while its log is withheld says why the
// registry's answer is not there, never only its exit code.
func TestAFailedPushWhoseLogIsWithheldSaysWhy(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	write(t, filepath.Join(dir, "push-fails"), "")
	withheld(tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	st := doneBy(t, f, ownBuilds(f), ownImage(f, r))
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "exited with 1") ||
		!strings.Contains(st.Detail, "its log could not be read") || !strings.Contains(st.Detail, daemonproto.Withheld) {
		t.Fatalf("%+v", st)
	}
}

// doneBy asks sb for b until it is no longer building.
func doneBy(t *testing.T, f *fixture, sb *checkout.SystemImageBuilds, b checkout.ImageBuild) checkout.ImageState {
	t.Helper()
	var st checkout.ImageState
	f.until("the image is done", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	return st
}

// fakeCp is a cp on v's PATH that runs the real one, then does after with
// the snapshot's directory as $dest: what the request's container could do
// while the push snapshots its layout.
func (v pushVolume) fakeCp(t *testing.T, after string) {
	t.Helper()
	cp, err := exec.LookPath("cp")
	if err != nil {
		t.Skip("cp is not here")
	}
	write(t, filepath.Join(v.bin, "cp"), "#!/bin/bash\n"+`for dest; do :; done
`+cp+` "$@" || exit
`+after+"\n")
	if err := os.Chmod(filepath.Join(v.bin, "cp"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// qits-4285 criterion 1: the push reads a snapshot of the layout made of
// hard links in the request's git store, which the request's container
// cannot change: the very files the build wrote, not a copy of them.
func TestThePushCopiesNoLayout(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	var blob syscall.Stat_t
	if err := syscall.Stat(filepath.Join(v.layout, "blobs", "sha256", "0123ab"), &blob); err != nil {
		t.Fatal(err)
	}
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 0 || !strings.Contains(out, "QITS_IMAGE_DIGEST="+fakeDigest) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	seen, err := os.ReadFile(filepath.Join(v.seen, "blob"))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d %d", blob.Dev, blob.Ino); strings.TrimSpace(string(seen)) != want {
		t.Fatalf("skopeo read the blob as %s, want the build's own file %s: it was copied", seen, want)
	}
	src, _ := os.ReadFile(filepath.Join(v.seen, "src"))
	root, _ := filepath.EvalSymlinks(v.root)
	if !strings.HasPrefix(string(src), filepath.Join(root, "git", ".qits-image-push")+"/") {
		t.Fatalf("skopeo read %s, want a snapshot in the request's git store", src)
	}
}

// qits-4285 criterion 1: a directory of the layout swapped for a link
// while the snapshot is made makes cp link files from wherever it leads,
// another request's directory too. The snapshot then holds a file that is
// not the layout's own, and the push refuses it.
func TestThePushRefusesAFileThatIsNotTheLayoutsOwn(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "token"), "another request's token")
	ln, err := exec.LookPath("ln")
	if err != nil {
		t.Skip("ln is not here")
	}
	v.fakeCp(t, ln+` -f "`+filepath.Join(outside, "token")+`" "$dest/blobs/sha256/0123ab"`)
	out, code := v.push(t, v.bin+":/usr/bin:/bin")
	if code != 2 || !strings.Contains(out, "changed while it was snapshot") || strings.Contains(out, "QITS_IMAGE_DIGEST=") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := v.pushed(); len(got) != 0 {
		t.Fatalf("pushed %v from a file that is not the layout's", got)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "token")); err != nil || string(b) != "another request's token" {
		t.Fatalf("%q %v", b, err)
	}
}

// qits-4285 criterion 2: the layout leaves the volume once its push
// ended, pushed or not, and so does the push's snapshot and one an earlier
// push left. Another image's layout stays.
func TestAPushLeavesNoLayoutBehind(t *testing.T) {
	for name, c := range map[string]struct {
		answers string
		flag    string
		code    int
	}{
		"pushed":           {answers: fakeDigest},
		"another digest":   {answers: "sha256:" + strings.Repeat("f", 64), code: 2},
		"out of disk":      {answers: fakeDigest, flag: "nospace", code: 2},
		"a link in layout": {answers: fakeDigest, flag: "link", code: 2},
	} {
		t.Run(name, func(t *testing.T) {
			v := newPushVolume(t, c.answers)
			other := filepath.Join(v.root, checkout.ImageLayout("img-fedcba9876543210"), "index.json")
			write(t, other, "{}")
			write(t, filepath.Join(v.root, "git", ".qits-image-push", "push.stale", "layout", "blob"), "left")
			switch c.flag {
			case "nospace":
				write(t, filepath.Join(v.seen, "nospace"), "")
			case "link":
				if err := os.Symlink(filepath.Join(v.root, "git", "HEAD"), filepath.Join(v.layout, "blobs", "sha256", "abcd")); err != nil {
					t.Fatal(err)
				}
			}
			out, code := v.push(t, v.bin+":/usr/bin:/bin")
			if code != c.code {
				t.Fatalf("(%d), want %d:\n%s", code, c.code, out)
			}
			if _, err := os.Lstat(v.layout); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the layout is still there (%v):\n%s", err, out)
			}
			if left, _ := os.ReadDir(filepath.Join(v.root, "git", ".qits-image-push")); len(left) != 0 {
				t.Fatalf("snapshots left: %v", left)
			}
			if _, err := os.Stat(other); err != nil {
				t.Fatalf("another image's layout went: %v", err)
			}
			if _, err := os.Stat(filepath.Join(v.root, "git", "HEAD")); err != nil {
				t.Fatalf("the git store lost a file: %v", err)
			}
		})
	}
}

// qits-4285 criterion 4: a push that runs out of disk space fails naming
// the disk error, never "no digest", whether skopeo or the snapshot ran
// out of it.
func TestAPushThatRunsOutOfDiskNamesTheDiskError(t *testing.T) {
	t.Run("skopeo", func(t *testing.T) {
		v := newPushVolume(t, fakeDigest)
		write(t, filepath.Join(v.seen, "nospace"), "")
		out, code := v.push(t, v.bin+":/usr/bin:/bin")
		if code != 2 || !strings.Contains(out, "ran out of space") || !strings.Contains(out, "no space left on device") ||
			strings.Contains(out, "no digest") || strings.Contains(out, "QITS_IMAGE_DIGEST=") {
			t.Fatalf("(%d):\n%s", code, out)
		}
	})
	t.Run("the snapshot", func(t *testing.T) {
		v := newPushVolume(t, fakeDigest)
		write(t, filepath.Join(v.bin, "cp"), "#!/bin/bash\necho \"cp: cannot create hard link 'x/index.json' to './index.json': No space left on device\"\nexit 1\n")
		if err := os.Chmod(filepath.Join(v.bin, "cp"), 0o755); err != nil {
			t.Fatal(err)
		}
		out, code := v.push(t, v.bin+":/usr/bin:/bin")
		if code != 2 || !strings.Contains(out, "ran out of space") || !strings.Contains(out, "No space left on device") ||
			strings.Contains(out, "no digest") || len(v.pushed()) != 0 {
			t.Fatalf("(%d):\n%s", code, out)
		}
	})
}
