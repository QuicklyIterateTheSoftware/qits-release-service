package checkout_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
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
	write(t, filepath.Join(v.bin, "skopeo"), `#!/bin/bash
digestfile=''
while [ $# -gt 0 ]; do
  case "$1" in
    --digestfile) digestfile=$2; shift ;;
    docker://*) echo "$1" >> "`+v.seen+`/pushed" ;;
  esac
  shift
done
printf '%s' '`+answers+`' > "$digestfile"
`)
	if err := os.Chmod(filepath.Join(v.bin, "skopeo"), 0o755); err != nil {
		t.Fatal(err)
	}
	return v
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
	auth := filepath.Join(t.TempDir(), "QITS_IMAGE_BUILD_REGISTRY_AUTH")
	write(t, auth, `{"auths":{"registry.qits.example.org":{"auth":"dG9rZW46c2VjcmV0"}}}`)
	cmd := exec.Command("bash", "-c", checkout.ImagePushScript)
	cmd.Env = []string{"PATH=" + path, "QITS_RELEASE_ROOT=" + v.root,
		"QITS_IMAGE_PUSH_LAYOUT=" + checkout.ImageLayout(pushLayoutOwner),
		"QITS_IMAGE_PUSH_NAMES=registry.qits.example.org/qits/x:1.0.0,registry.qits.example.org/qits/x:latest",
		"QITS_IMAGE_PUSH_DIGEST=" + fakeDigest,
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
	if code != 2 || strings.Contains(out, "QITS_IMAGE_DIGEST=") || !strings.Contains(out, "the build made "+fakeDigest) {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// qits-4259: a preparer without skopeo fails, and says so; nothing is
// pushed or recorded as pushed.
func TestAPushWithoutSkopeoFailsClearly(t *testing.T) {
	v := newPushVolume(t, fakeDigest)
	empty := t.TempDir()
	for _, tool := range []string{"bash", "cat", "cp", "find", "mktemp", "rm"} {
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
// on the TargetExecChanged pass and fires OnReleaseProgress so ReleasePass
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

// withheld makes tgt refuse every log read of a preparer push, as
// qits-system withholds the log of a command that took a secret once its
// runner restarted (EXEC_LOG_WITHHELD; qwoeo-rr-30 and qprod-rr-40).
func withheld(tgt *targettest.Fake) {
	tgt.LogHook = func(execID string, page target.LogPage) (target.LogPage, error) {
		if strings.HasPrefix(execID, "imgp-") {
			return target.LogPage{}, errors.New("EXEC_LOG_WITHHELD: it was started with a secret this runner no longer holds (it restarted)")
		}
		return page, nil
	}
}

// qits-4267: the runner restarts while the preparer pushes a large image,
// and qits-system withholds the push's log. The push exited 0, which it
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
		!strings.Contains(st.Detail, "its log could not be read") || !strings.Contains(st.Detail, "EXEC_LOG_WITHHELD") {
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
