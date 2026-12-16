package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// ownRuns are the own image builds the target was given, in order.
func ownRuns(tgt *targettest.Fake) []targettest.Ran {
	var out []targettest.Ran
	for _, ran := range tgt.Ran() {
		if strings.Contains(ran.Script, checkout.OwnBuildScript) {
			out = append(out, ran)
		}
	}
	return out
}

// recoverFixture is a fold that is ready, whose release image's own build
// runs and waits until release is called.
func recoverFixture(t *testing.T) (*fixture, *targettest.Fake, store.ReleaseRequest, checkout.ImageBuild, targettest.Ran, func()) {
	t.Helper()
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	hold := filepath.Join(dir, "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release := func() { _ = os.Remove(hold) }
	t.Cleanup(release)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	sb := ownBuilds(f)
	f.until("the image's own build runs", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(ownRuns(tgt)) == 1 && len(builds(t, dir, "started")) == 1
	})
	return f, tgt, r, b, ownRuns(tgt)[0], release
}

func ownBuilds(f *fixture) *checkout.SystemImageBuilds {
	return &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB}
}

// builtBy asks sb for b until it is done, and wants it BUILT.
func builtBy(t *testing.T, f *fixture, sb *checkout.SystemImageBuilds, b checkout.ImageBuild) {
	t.Helper()
	var st checkout.ImageState
	f.until("the image is built", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageBuilt || st.Digest != fakeDigest {
		t.Fatalf("%+v, want BUILT %s", st, fakeDigest)
	}
}

// qits-3959: the service restarts while an image's own build runs, and the
// runner lost its command (qbuio-rr-63). The restarted service finds no
// such command and asks the build again; it is built.
func TestARestartWithTheOwnBuildLostRunsItAgain(t *testing.T) {
	f, tgt, _, b, first, release := recoverFixture(t)
	f.restart()
	f.s.OwnImageBuilds(true, nil)
	tgt.Forget(first.ContainerID, first.ExecID)
	release()
	builtBy(t, f, ownBuilds(f), b)
	runs := ownRuns(tgt)
	if len(runs) != 2 {
		t.Fatalf("%d own builds ran, want 2", len(runs))
	}
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d leases on the shared builder, want none", n)
	}
}

// qits-3959: a restart while the own build still runs follows it to its
// end; it is not started twice.
func TestARestartFollowsTheOwnBuildStillRunning(t *testing.T) {
	f, tgt, _, b, _, release := recoverFixture(t)
	f.restart()
	f.s.OwnImageBuilds(true, nil)
	sb := ownBuilds(f)
	for range 5 {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		f.pass()
	}
	if n := len(ownRuns(tgt)); n != 1 {
		t.Fatalf("%d own builds ran, want the one still running followed", n)
	}
	release()
	builtBy(t, f, sb, b)
	if n := len(ownRuns(tgt)); n != 1 {
		t.Fatalf("%d own builds ran, want 1", n)
	}
}

// qits-3959: the request's container goes while the own build runs. The
// build is asked again, in the request's next container, and is built.
func TestAnOwnBuildWhoseContainerWentRunsAgainInTheNextOne(t *testing.T) {
	f, tgt, _, b, first, release := recoverFixture(t)
	tgt.Lose(first.ContainerID)
	release()
	builtBy(t, f, ownBuilds(f), b)
	runs := ownRuns(tgt)
	if len(runs) != 2 || runs[1].ContainerID == first.ContainerID {
		t.Fatalf("%+v, want a second run in a new container", runs)
	}
}

// qits-3959: an own build whose command ended with no result in a container
// that still runs is asked again under a new command id: no id runs twice.
func TestAnOwnBuildThatEndedWithoutAResultRunsAgainUnderANewID(t *testing.T) {
	f, tgt, _, b, first, release := recoverFixture(t)
	if err := tgt.Cancel(f.ctx, first.ContainerID, first.ExecID); err != nil {
		t.Fatal(err)
	}
	release()
	f.restart()
	f.s.OwnImageBuilds(true, nil)
	builtBy(t, f, ownBuilds(f), b)
	runs := ownRuns(tgt)
	if len(runs) != 2 || runs[1].ExecID == first.ExecID || runs[1].ExecID != first.ExecID+"-2" {
		t.Fatalf("%+v, want a second run under %s-2", runs, first.ExecID)
	}
	row, err := f.q.GetImageBuild(f.ctx, ownerRefOf(t, f))
	if err != nil || row.LeaseID == nil || *row.LeaseID != runs[1].ExecID {
		t.Fatalf("%+v %v", row, err)
	}
}

// qits-3959: a rerun of the publish phase drops the stored build that
// waits; it is asked again from the start and is built.
func TestForgettingTheImageBuildsAsksThemAgain(t *testing.T) {
	f, tgt, r, b, first, release := recoverFixture(t)
	f.s.Builds = ownBuilds(f)
	if err := f.s.ForgetImageBuilds(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := f.q.GetImageBuild(f.ctx, "img-"+strings.Split(first.ExecID, "-")[1]); err == nil {
		t.Fatal("the stored build stayed")
	}
	builtBy(t, f, ownBuilds(f), b)
	if n := len(ownRuns(tgt)); n != 2 {
		t.Fatalf("%d own builds ran, want 2", n)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live, want 0", f.creds.liveCount())
	}
}

// qits-3959 (qbuio-rr-63): a request container with no builder of its own
// sends a release image built from git to the shared builder. A qits-system
// that refuses a repository on an image build gets the worktree build, as
// when the shared builder is asked at once; no pass fails.
func TestAnOwnBuildWithoutABuilderFromGitFallsBackToTheWorktreeOnTheSharedBuilder(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, true, 0)
	f.sys.refuseGit = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	// The fetch from git answers at once: the build then finds no builder.
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, kv := range tgt.Env {
		if strings.HasPrefix(kv, "PATH=") {
			tgt.Env[i] = "PATH=" + shim + ":" + strings.TrimPrefix(kv, "PATH=")
		}
	}
	b := ownImage(f, r)
	b.GitURL, b.RepoName, b.Sha = "https://githost.example.org/git/p/x", "x", strings.Repeat("a", 40)
	sb := ownBuilds(f)
	f.until("the build takes the shared builder", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(f.imageLeases()) == 1
	})
	l := f.imageLeases()[0]
	if l.Repository != "" || l.ImageBuild.Worktree != "fold" || l.Env[checkout.GitURLEnv] != "" {
		t.Fatalf("%+v %+v", l, l.ImageBuild)
	}
	// A restart while the shared builder builds follows its lease.
	f.restart()
	f.s.OwnImageBuilds(true, nil)
	sb = ownBuilds(f)
	if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
		t.Fatalf("%+v %v", st, err)
	}
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	var st checkout.ImageState
	f.until("the image is built", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageBuilt || len(f.imageLeases()) != 1 {
		t.Fatalf("%+v, %d leases", st, len(f.imageLeases()))
	}
}
