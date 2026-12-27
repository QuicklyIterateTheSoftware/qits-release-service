package checkout_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// qits-3958: a release image asks for what it learned it needs, not its
// declared worst case. A java-service's image declares NativeImageBuildMB
// (10000) and, cached, builds in about 1 GiB. Before it measured a build of
// its own it learns from its fold's "build image", which builds the same
// Dockerfile; a run out of memory of its own raises that.
func TestAReleaseImageAsksWhatItsBuildLearned(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(2)
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "archetype: java-service\nartifacts:\n  - { type: docker, name: qits/x }\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	b := &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilding, Detail: "lease 7"}}
	f.s.Builds = b
	asked := func() checkout.ImageBuild {
		t.Helper()
		b.builds = nil
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		if len(b.builds) != 1 || b.builds[0].DeclaredMB != checkout.NativeImageBuildMB {
			t.Fatalf("%+v, want one build declaring %d MB", b.builds, checkout.NativeImageBuildMB)
		}
		return b.builds[0]
	}
	if got := asked(); got.MemoryMB != checkout.NativeImageBuildMB {
		t.Fatalf("with no history it asks its declared %d MB: %d", checkout.NativeImageBuildMB, got.MemoryMB)
	}
	insert := func(phase, step, owner string, peak, limit int32, oom bool) {
		t.Helper()
		if err := f.q.InsertStepMemory(f.ctx, store.InsertStepMemoryParams{RepoID: r.RepoID, Phase: phase, Step: step,
			Owner: owner, PeakMb: peak, LimitMb: limit, OomKilled: oom}); err != nil {
			t.Fatal(err)
		}
	}
	for _, peak := range []int32{1080, 1100, 1050} {
		insert("build", "build image", "archetype", peak, 2000, false)
	}
	if got := asked(); got.MemoryMB != 1408 {
		t.Fatalf("after its build image's 1100 MB peaks it asks 1408 MB, not %d", got.MemoryMB)
	}
	// Its own build ran out of memory under that: the figure rises, still
	// well under what it declares.
	insert(checkout.ImageMemoryPhase, "image qits/x", "platform", 1408, 1408, true)
	raised := asked().MemoryMB
	if raised <= 1408 || raised >= checkout.NativeImageBuildMB/2 {
		t.Fatalf("the run out of memory raises the figure above 1408 MB: %d", raised)
	}
	// Its own cached build does not lower it.
	insert(checkout.ImageMemoryPhase, "image qits/x", "platform", 700, 10000, false)
	if got := asked().MemoryMB; got != raised {
		t.Fatalf("its own build's peak and the run out of memory ask %d MB, want %d", got, raised)
	}
	// qits-4369: nor do ten of them once the run out of memory is forgotten:
	// it still asks what its build image learned.
	for range checkout.LearnWindow {
		insert(checkout.ImageMemoryPhase, "image qits/x", "platform", 180, 1408, false)
	}
	if got := asked().MemoryMB; got != 1408 {
		t.Fatalf("after ten cached 180 MB builds it asks its build image's 1408 MB, not %d", got)
	}
}

// qits-3958: a release image's own build that runs out of memory under the
// figure it learned runs once more at the one it declares, under a new
// command id that carries it, and is built. The run out of memory is
// recorded under the image, at the figure it ran under; the run again at
// the declared figure teaches nothing.
func TestAReleaseImageOutOfMemoryUnderItsLearnedFigureRunsAgainAtItsDeclaredOne(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	if err := os.WriteFile(filepath.Join(dir, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	builtBy(t, f, ownBuilds(f), b)
	runs := ownRuns(tgt)
	if len(runs) != 2 || !strings.HasSuffix(runs[0].ExecID, "-1408") ||
		!strings.HasSuffix(runs[1].ExecID, "-"+strconv.Itoa(checkout.NativeImageBuildMB)) {
		t.Fatalf("%+v, want a run at 1408 MB, then one at %d MB", runs, checkout.NativeImageBuildMB)
	}
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d leases on the shared builder, want none", n)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live, want 0", f.creds.liveCount())
	}
	got, err := f.q.ListStepMemory(f.ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: checkout.ImageMemoryPhase,
		Step: "image qits/x", Owner: "platform", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].OomKilled || got[0].LimitMb != 1408 {
		t.Fatalf("%+v, want the one run out of memory at 1408 MB", got)
	}
	if checkout.Learned(checkout.NativeImageBuildMB, got) != checkout.NativeImageBuildMB {
		t.Fatal("an image that only ran out of memory knows no peak")
	}
}

// qits-4034: a release image's own build that ran out of memory under its
// learned figure, then built at its declared one with a peak of 7900 MB,
// records that peak as a raise: its next build asks it plus the margin,
// not a quarter more than the figure it ran out of memory under.
func TestAReleaseImageRunAgainAtItsDeclaredFigureRaisesWhatItAsks(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	list := func() []store.ListStepMemoryRow {
		t.Helper()
		got, err := f.q.ListStepMemory(f.ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: checkout.ImageMemoryPhase,
			Step: "image qits/x", Owner: "platform", Limit: checkout.LearnWindow})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Three earlier builds peaked at about 1100 MB: it learned 1408 MB.
	for _, peak := range []int32{1080, 1100, 1050} {
		if err := f.q.InsertStepMemory(f.ctx, store.InsertStepMemoryParams{RepoID: r.RepoID, Phase: checkout.ImageMemoryPhase,
			Step: "image qits/x", Owner: "platform", PeakMb: peak, LimitMb: 1408}); err != nil {
			t.Fatal(err)
		}
	}
	if got := checkout.Learned(checkout.NativeImageBuildMB, list()); got != 1408 {
		t.Fatalf("its builds' 1100 MB peaks ask 1408 MB: %d", got)
	}
	b := ownImage(f, r)
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	if err := os.WriteFile(filepath.Join(dir, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// 8000 MiB, 7900 MiB less the cache.
	if err := os.WriteFile(filepath.Join(dir, "memory-once"), []byte("8388608000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	builtBy(t, f, ownBuilds(f), b)
	if runs := ownRuns(tgt); len(runs) != 2 || !strings.HasSuffix(runs[1].ExecID, "-"+strconv.Itoa(checkout.NativeImageBuildMB)) {
		t.Fatalf("%+v, want a run at 1408 MB, then one at %d MB", runs, checkout.NativeImageBuildMB)
	}
	got := list()
	if len(got) != 5 || !got[0].Raise || got[0].PeakMb != 7900 || got[0].LimitMb != int32(checkout.NativeImageBuildMB) ||
		!got[1].OomKilled || got[1].LimitMb != 1408 {
		t.Fatalf("%+v, want the raise at its 7900 MB peak, then the run out of memory at 1408 MB", got)
	}
	if asks := checkout.Learned(checkout.NativeImageBuildMB, got); asks != 9920 {
		t.Fatalf("its next build asks its 7900 MB peak and a quarter more, 9920 MB: %d", asks)
	}
}

// qits-3958: a release image built at the figure it asks is measured: its
// peak is recorded under the image.
func TestAReleaseImageBuiltInItsContainerRecordsItsPeak(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	// 700 MiB, 600 MiB less the cache.
	if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte("734003200\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.MemoryMB, b.DeclaredMB = checkout.NativeImageBuildMB, checkout.NativeImageBuildMB
	builtBy(t, f, ownBuilds(f), b)
	got, err := f.q.ListStepMemory(f.ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: checkout.ImageMemoryPhase,
		Step: "image qits/x", Owner: "platform", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].OomKilled || got[0].PeakMb != 600 || got[0].LimitMb != int32(checkout.NativeImageBuildMB) {
		t.Fatalf("%+v, want a 600 MB peak under %d MB", got, checkout.NativeImageBuildMB)
	}
}

// qits-5462: a release image that built though the kernel killed a process of
// its container is built, not built again, and the kill is recorded.
func TestAReleaseImageBuiltAfterAKillIsNotBuiltAgain(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	if err := os.WriteFile(filepath.Join(dir, "kill-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	builtBy(t, f, ownBuilds(f), b)
	if runs := ownRuns(tgt); len(runs) != 1 {
		t.Fatalf("%+v, want the one run at 1408 MB", runs)
	}
	got, err := f.q.ListStepMemory(f.ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: checkout.ImageMemoryPhase,
		Step: "image qits/x", Owner: "platform", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].OomKilled || got[0].Raise || got[0].LimitMb != 1408 {
		t.Fatalf("%+v, want the one run that lost a process at 1408 MB", got)
	}
}

// qits-3958: a release image whose request's container has no builder of
// its own takes the shared builder at the figure it declares: nothing
// measures it there.
func TestAReleaseImageOnTheSharedBuilderAsksItsDeclaredFigure(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, true, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	sb := ownBuilds(f)
	f.until("the build takes the shared builder", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(f.imageLeases()) == 1
	})
	if l := f.imageLeases()[0]; l.MemoryMB != checkout.NativeImageBuildMB {
		t.Fatalf("the shared builder was asked for %d MB, want the declared %d", l.MemoryMB, checkout.NativeImageBuildMB)
	}
	if runs := ownRuns(tgt); len(runs) != 1 || !strings.HasSuffix(runs[0].ExecID, "-1408") {
		t.Fatalf("%+v, want the own build at the 1408 MB it learned", runs)
	}
}
