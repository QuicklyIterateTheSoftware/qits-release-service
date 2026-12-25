package checkout_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// ownLogs makes tgt answer the log of a release image's own build through
// read, and every other log as it is.
func ownLogs(tgt *targettest.Fake, read func(page target.LogPage) (target.LogPage, error)) {
	tgt.LogHook = func(execID string, page target.LogPage) (target.LogPage, error) {
		if strings.HasPrefix(execID, "imgr-") {
			return read(page)
		}
		return page, nil
	}
}

// ownUnread is a request ready to build its image in its own container,
// with a runner that does not answer the build's log while away says so.
func ownUnread(t *testing.T, away func() bool) (f *fixture, tgt *targettest.Fake, dir string, b checkout.ImageBuild) {
	t.Helper()
	f = newFixture(t)
	tgt = ownPipeline(t, f)
	dir = fakeBuilder(t, tgt, false, 0)
	ownLogs(tgt, func(page target.LogPage) (target.LogPage, error) {
		if away() {
			return target.LogPage{}, targetGone
		}
		return page, nil
	})
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	return f, tgt, dir, ownImage(f, r)
}

// untilUnread asks sb for b until it is built and its log is waited for.
func untilUnread(f *fixture, sb *checkout.SystemImageBuilds, b checkout.ImageBuild) {
	f.t.Helper()
	f.until("the build's log is waited for", func() bool {
		st, err := sb.Build(f.ctx, b)
		if err != nil || st.State != checkout.ImageBuilding {
			f.t.Fatalf("%+v %v", st, err)
		}
		return strings.Contains(st.Detail, "is built and not pushed yet") && strings.Contains(st.Detail, "TARGET_UNAVAILABLE")
	})
}

// qits-5285 (qidgs-rr-78): an image's own build exits 0 while its runner is
// away, so its log, which names the layout to push, cannot be read. It is
// not decided until the log is read; then the image is pushed once.
func TestAnOwnBuildWhoseLogComesBackIsPushedOnce(t *testing.T) {
	away := true
	f, tgt, dir, b := ownUnread(t, func() bool { return away })
	sb := ownBuilds(f)
	untilUnread(f, sb, b)
	if n := len(builds(t, dir, "skopeo-args")); n != 0 {
		t.Fatalf("skopeo ran %d times before the log was read", n)
	}
	away = false
	builtBy(t, f, sb, b)
	if n, own := len(builds(t, dir, "skopeo-args")), len(ownRuns(tgt)); n != 1 || own != 1 {
		t.Fatalf("%d pushes and %d own builds, want 1 and 1", n, own)
	}
}

// qits-5285: a build whose log never comes back fails at the bound, which
// a restart does not start again, and says why. The next publish, a new
// generation, builds the image again and pushes it.
func TestAnOwnBuildWhoseLogNeverComesFailsAndIsBuiltAgain(t *testing.T) {
	away := true
	f, tgt, dir, b := ownUnread(t, func() bool { return away })
	c := f.clock()
	builder := func() *checkout.SystemImageBuilds {
		sb := ownBuilds(f)
		sb.Now = c.now
		return sb
	}
	untilUnread(f, builder(), b)
	c.add(20 * time.Minute)
	st, err := builder().Build(f.ctx, b)
	if err != nil || st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "not pushed") || !strings.Contains(st.Detail, "TARGET_UNAVAILABLE") {
		t.Fatalf("%+v %v", st, err)
	}
	if n := len(builds(t, dir, "skopeo-args")); n != 0 {
		t.Fatalf("skopeo ran %d times", n)
	}
	away = false
	b.Generation = 2
	builtBy(t, f, builder(), b)
	if n, own := len(builds(t, dir, "skopeo-args")), len(ownRuns(tgt)); n != 1 || own != 2 {
		t.Fatalf("%d pushes and %d own builds, want 1 and 2", n, own)
	}
}

// qits-5285: an own build whose log is read and names no layout is never
// BUILT: nothing pushed its image.
func TestAnOwnBuildThatNamesNoLayoutFails(t *testing.T) {
	f, tgt, dir, b := ownUnread(t, func() bool { return false })
	ownLogs(tgt, func(page target.LogPage) (target.LogPage, error) {
		page.Text = strings.ReplaceAll(page.Text, "QITS_IMAGE_LAYOUT=", "")
		return page, nil
	})
	st := doneBy(t, f, ownBuilds(f), b)
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "names no image layout to push") || len(builds(t, dir, "skopeo-args")) != 0 {
		t.Fatalf("%+v", st)
	}
}

// qits-5285: the record of qidgs-rr-78 says BUILT with no digest, for an
// image nothing pushed. A later generation does not take it for a pushed
// image: it builds and pushes.
func TestABuiltImageWithNoDigestIsBuiltAgain(t *testing.T) {
	f, _, dir, b := ownUnread(t, func() bool { return false })
	if err := f.q.FinishImageBuild(f.ctx, store.FinishImageBuildParams{OwnerRef: checkout.ImageBuildOwnerRef(b),
		RequestID: b.RequestID, Version: b.Version, Generation: b.Generation, Name: b.Name, State: checkout.ImageBuilt}); err != nil {
		t.Fatal(err)
	}
	b.Generation = 2
	sb := ownBuilds(f)
	if st, err := sb.Stored(f.ctx, b); err != nil || st.State != "" {
		t.Fatalf("%+v %v", st, err)
	}
	builtBy(t, f, sb, b)
	if n := len(builds(t, dir, "skopeo-args")); n != 1 {
		t.Fatalf("%d pushes, want 1", n)
	}
}
