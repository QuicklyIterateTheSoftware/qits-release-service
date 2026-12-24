package checkout_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// lendSteps installs a package once per run of its keyed dependency step,
// builds a file stamped with the fold, and publishes only from a tree that
// holds the package and nothing built.
const lendSteps = `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      mkdir -p node_modules/x && echo x > node_modules/x/index.js
      echo run >> /workspace/cache/fetches
build:
  - name: build
    memory: 100
    script: mkdir -p out && echo fold > out/app
publish:
  - name: publish package
    memory: 100
    script: test -f node_modules/x/index.js && test ! -e out && cat VERSION
`

// lendable is a request whose fold, with files, is built and done.
func (f *fixture) lendable(files map[string]string) (store.ReleaseRequest, string) {
	f.t.Helper()
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = f.t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(f.t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		f.t.Fatal(err)
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release-steps.yml", lendSteps)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/x.go", "package x\n")
	for p, content := range files {
		f.repo.Commit(r.FoldBranch, p, content)
	}
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	sha := f.fold(r, requests.Folded, map[string]string{"VERSION": "fold\n"})
	f.until("the fold is built", f.foldIs(r.ID, checkout.Ready))
	return f.request(r.ID), sha
}

// tagRelease releases r's fold at sha with a plan that edits edits, as the
// release driver leaves it once the tag is out.
func (f *fixture) tagRelease(r store.ReleaseRequest, fold, sha string, edits ...string) (store.ReleaseRequest, store.ReleaseRelease) {
	f.t.Helper()
	rel := f.released(r, fold, false)
	var p release.Plan
	for _, e := range edits {
		p.Edits = append(p.Edits, release.Edit{Path: e})
	}
	rel.Plan, _ = json.Marshal(p)
	rel.ReleaseSha = &sha
	if _, err := f.s.DB.Exec(f.ctx, "update release_release set plan = $1, release_sha = $2 where id = $3", rel.Plan, sha, rel.ID); err != nil {
		f.t.Fatal(err)
	}
	gitserver.Git(f.t, f.repo.Bare(), "tag", "-f", relVersion, sha)
	if _, err := f.s.DB.Exec(f.ctx, "update release_request set state = 'RELEASED', version = $1 where id = $2", relVersion, r.ID); err != nil {
		f.t.Fatal(err)
	}
	return f.request(r.ID), rel
}

// fetches counts the runs of the dependency step's script on the volume.
func (f *fixture) fetches() int {
	b, _ := os.ReadFile(filepath.Join(f.sys.volume, "cache/fetches"))
	return strings.Count(string(b), "run")
}

// relined owes the request's worktrees a lining up with its fold (line).
func (f *fixture) relined(id string) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(f.ctx, "update release_volume set synced_sha = null where request_id = $1", id); err != nil {
		f.t.Fatal(err)
	}
	f.pass()
}

func (f *fixture) passes(r store.ReleaseRequest, rel store.ReleaseRelease) {
	f.t.Helper()
	if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
		f.t.Fatalf("%+v\n%s", out, f.describe())
	}
}

// preparation are the states of the release's steps the fold prepared.
func (f *fixture) preparation(id string) map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for _, name := range []string{"check lockfile origins", "check go module origins", "fetch"} {
		s := f.step(id, apigen.ReleaseWorktreeKindRelease.String(), name)
		out[name] = s.State.String()
		if s.State.String() == apigen.ReleaseStepStateSkipped.String() && (s.StartedAt != nil || s.LeaseID != nil || !strings.HasPrefix(detail(s.Detail), checkout.KeptNote)) {
			f.t.Fatalf("%s was not kept: %+v", name, s)
		}
	}
	return out
}

func (f *fixture) wantPrepared(id, state string) {
	f.t.Helper()
	for name, got := range f.preparation(id) {
		if got != state {
			f.t.Fatalf("%s is %s, not %s\n%s", name, got, state, f.describe())
		}
	}
}

// The whole way of a fold that needs an approval (qits-4251): it is built in
// one pipeline and waits; approved, its release runs in the fold's
// directory, moved in place, and nothing is prepared again: no checkout, no
// submodule, no dependency step, no check the fold passed. Only the
// migration check runs, as it compares with main on a release alone. A rerun
// of the publish phase keeps the preparation again.
func TestAnApprovedReleaseRunsInItsFoldsWorktree(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	foldTree := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	f.s.Gates.(*gates).approval = true // built, and waiting for a person
	f.pass()
	if pipes, _ := f.s.Pipelines(f.ctx, r.ID); len(pipes) != 1 || f.fetches() != 1 {
		t.Fatalf("%d pipelines, %d fetches", len(pipes), f.fetches())
	}
	f.s.Gates.(*gates).approval = false // approved
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	leases := len(f.sys.leaseList())
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePending {
		t.Fatalf("%+v %v", out, err)
	}
	f.passes(r, rel)

	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
	if w.Path != dsl.FoldWorktree || w.Generation != 1 || w.Sha == nil || *w.Sha != *rel.ReleaseSha {
		t.Fatalf("the release's worktree: %+v", w)
	}
	if now := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); now.State.String() != checkout.Lent || now.Generation != foldTree.Generation || *now.WantedSha != fold {
		t.Fatalf("the lent worktree moved: %+v", now)
	}
	if head := gitserver.Git(t, filepath.Join(f.sys.volume, "fold"), "rev-parse", "HEAD"); head != *rel.ReleaseSha {
		t.Fatalf("the directory is at %s", head)
	}
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), "check migration versions"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if f.fetches() != 1 {
		t.Fatalf("%d fetches", f.fetches())
	}
	for _, l := range f.sys.leaseList()[leases:] {
		text := l.Env["QITS_RELEASE_STEP"]
		if strings.Contains(text, "prologue: checkout/checkout ") || strings.Contains(text, "prologue: dependencies/") || strings.Contains(text, "origins ---") {
			t.Fatalf("prepared again after the approval: %.200s", text)
		}
	}
	pipes, err := f.s.Pipelines(f.ctx, r.ID)
	if err != nil || len(pipes) != 1 || pipes[0].FoldSha != fold || pipes[0].Jobs[len(pipes[0].Jobs)-1].Kind.String() != apigen.ReleaseWorktreeKindRelease.String() {
		t.Fatalf("%+v %v", pipes, err)
	}

	// A QA rerun does not take the directory of a tagged release.
	if err := f.s.Rerun(f.ctx, r.ID); !errors.Is(err, checkout.ErrNotRerunnable) || !strings.Contains(err.Error(), "lent to the release") {
		t.Fatal(err)
	}
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
	if now := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); now.Generation != 2 || now.Path != dsl.FoldWorktree || f.fetches() != 1 {
		t.Fatalf("%+v, %d fetches", now, f.fetches())
	}
}

// The same through the pipeline runner: the container that built the fold
// ends while the approval is not given (qits-4250), and the new one of the
// release finds the fold's directory prepared.
func TestAReleaseFindsItsFoldPreparedInANewContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	c := f.clock()
	r, fold := f.lendable(nil)
	tgt.Env = f.sys.stepEnv() // lendable's shim answers the publish step
	f.s.Gates.(*gates).approval = true
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	if ends := f.containerEnds(r.ID); len(ends) != 1 {
		t.Fatalf("ends: %q", ends)
	}
	f.s.Gates.(*gates).approval = false
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
	if cs := requestContainers(tgt); len(cs) != 2 || f.fetches() != 1 {
		t.Fatalf("%d containers, %d fetches", len(cs), f.fetches())
	}
}

// A fold's one pipeline through the pipeline runner, end to end (qits-4251):
// built and waiting for an approval; approved, its release keeps the
// preparation; the volume lost before the publish, the release prepares
// again in the same pipeline; a new fold before the tag supersedes the
// release's steps, takes the directory and has a pipeline of its own. Every
// step's event names its pipeline and job.
func TestAFoldsPipelineThroughApprovalLossAndANewFold(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	c := f.clock()
	r, fold := f.lendable(nil)
	tgt.Env = f.sys.stepEnv()
	one := func(when string, kind string) checkout.PipelineView {
		t.Helper()
		pipes := f.pipelines(r.ID)
		if len(pipes) != 1 || pipes[0].FoldSha != fold || pipes[0].Jobs[len(pipes[0].Jobs)-1].Kind.String() != kind {
			t.Fatalf("%s: %+v", when, pipes)
		}
		return pipes[0]
	}

	f.s.Gates.(*gates).approval = true
	f.pass()
	waiting := one("waiting for the approval", apigen.ReleaseWorktreeKindFold.String())

	f.s.Gates.(*gates).approval = false
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	f.exec("update release_request set state = 'READY', version = null where id = $1", r.ID) // not tagged yet
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	f.until("the release is planned", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).Generation == 1 && len(f.pipelines(r.ID)[0].Jobs) > len(waiting.Jobs)
	})
	approved := one("approved", apigen.ReleaseWorktreeKindRelease.String())
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())

	f.loseNode(r.ID)
	c.add(time.Minute)
	f.until("held on target-2", f.heldOnTarget2(r.ID))
	f.until("the release prepared again", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).Generation > 1 && f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), "fetch").State.String() == apigen.ReleaseStepStateSucceeded.String()
	})
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSucceeded.String())
	if lost := one("on the new volume", apigen.ReleaseWorktreeKindRelease.String()); len(lost.Jobs) <= len(approved.Jobs) {
		t.Fatalf("no job added: %+v", lost.Jobs)
	}

	sha := f.fold(r, requests.Folded, map[string]string{"golib/y.go": "package x\n"})
	f.until("the new fold is built", func() bool {
		w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
		return w.State.String() == checkout.Ready && *w.WantedSha == sha
	})
	left := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
	pipes := f.pipelines(r.ID)
	if left.State.String() != checkout.Left || len(pipes) != 2 || pipes[0].FoldSha != sha || pipes[1].FoldSha != fold {
		t.Fatalf("%+v %+v", left, pipes)
	}
	for _, j := range pipes[0].Jobs {
		if j.Kind.String() != apigen.ReleaseWorktreeKindFold.String() {
			t.Fatalf("the new fold's job: %+v", j)
		}
	}
	jobs := map[int64]int64{}
	for _, p := range pipes {
		for _, j := range p.Jobs {
			jobs[j.ID] = p.ID
		}
	}
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	kinds := map[int64]bool{}
	for _, e := range f.bus.events {
		if !strings.HasSuffix(e.Name, events.NameStepChanged) {
			continue
		}
		raw, _ := json.Marshal(e.Payload)
		var p events.StepChanged
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if p.JobID == nil || p.PipelineID == nil || jobs[*p.JobID] != *p.PipelineID {
			t.Fatalf("event %s names no pipeline and job of %v", raw, jobs)
		}
		kinds[p.WorktreeID] = true
	}
	if !kinds[left.ID] || !kinds[f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).ID] {
		t.Fatalf("events of the worktrees %v alone", kinds)
	}
}

// A release tagged on its fold keeps the preparation too, and publishes
// none of the fold's build output although its commit is the same.
func TestAReleaseTaggedOnItsFoldKeepsThePreparation(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
}

// What the release commit changes decides whether the preparation is kept.
func TestWhatAReleaseCommitChangesDecides(t *testing.T) {
	lock := func(version, dep string) string {
		return `{"name":"x","version":"` + version + `","lockfileVersion":3,"packages":{"":{"name":"x","version":"` + version +
			`"},"node_modules/a":{"version":"` + dep + `"}}}` + "\n"
	}
	for _, c := range []struct {
		name, path, was, now string
		planned              bool
		want                 string
	}{
		{"a file the plan does not edit", "README.md", "a\n", "b\n", false, apigen.ReleaseStepStateSucceeded.String()},
		{"a go.mod", "golib/go.mod", "", "module qits.example.org/qits-x\n\ngo 1.26\n", true, apigen.ReleaseStepStateSucceeded.String()},
		{"the version in the lockfile", "package-lock.json", lock("1.0.0", "1.0.0"), lock("2.0.0", "1.0.0"), true, apigen.ReleaseStepStateSkipped.String()},
		{"a package in the lockfile", "package-lock.json", lock("1.0.0", "1.0.0"), lock("2.0.0", "1.0.1"), true, apigen.ReleaseStepStateSucceeded.String()},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "-"), func(t *testing.T) {
			f := newFixture(t)
			files := map[string]string{}
			if c.was != "" {
				files[c.path] = c.was
			}
			r, fold := f.lendable(files)
			var edits []string
			if c.planned {
				edits = []string{c.path}
			}
			r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, c.path, c.now), edits...)
			f.passes(r, rel)
			f.wantPrepared(r.ID, c.want)
		})
	}
}

// A volume lost before the release holds nothing the fold prepared: the
// release prepares everything on the new one, in the same directory.
func TestAReleaseOnANewVolumePreparesAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	f.sys.lose(f.view(r.ID).Volume.WorkKey)
	c.add(time.Minute)
	f.until("held on target-2", f.heldOnTarget2(r.ID))
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSucceeded.String())
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Path != dsl.FoldWorktree {
		t.Fatalf("%+v", w)
	}
}

// A new fold before the tag takes the directory back: the release's steps
// are superseded, and the fold's worktree moves on once none of them runs.
// So does a QA rerun. At the same fold it stays lent.
func TestANewFoldTakesTheDirectoryBack(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	untag := func(state string) {
		t.Helper()
		if _, err := f.s.DB.Exec(f.ctx, "update release_request set state = $1, version = null where id = $2", state, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	lend := func() {
		t.Helper()
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Lent {
			t.Fatalf("%+v", w)
		}
	}
	untag(requests.Ready)
	lend()
	// The worktrees are lined up while the request is READY at the same
	// fold: the lent one stays where the release moved it.
	generation := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation
	f.relined(r.ID)
	if v := f.view(r.ID).Volume; v.SyncedSha == nil || *v.SyncedSha != fold {
		t.Fatalf("the worktrees were not lined up: %+v", v)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Lent || w.Generation != generation || f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).State.String() == checkout.Left {
		t.Fatalf("the lent worktree was moved: %+v", w)
	}
	f.until("a step of the release", func() bool {
		return len(f.steps(r.ID)) > 0 && f.steps(r.ID)[0].WorktreeID == f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).ID
	})
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.State.String() != checkout.Left {
		t.Fatalf("%+v", w)
	}
	f.until("the fold is built again", f.foldIs(r.ID, checkout.Ready))
	lend()
	f.pass()

	sha := f.fold(r, requests.Folded, map[string]string{"golib/y.go": "package x\n"})
	f.until("the new fold is built", func() bool {
		w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
		return w.State.String() == checkout.Ready && *w.WantedSha == sha
	})
	left := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
	for _, s := range f.steps(r.ID) {
		if s.WorktreeID == left.ID && (s.State.String() == apigen.ReleaseStepStateQueued.String() || s.State.String() == apigen.ReleaseStepStateRunning.String()) {
			t.Fatalf("%+v", s)
		}
	}
	pipes, _ := f.s.Pipelines(f.ctx, r.ID)
	if left.State.String() != checkout.Left || len(pipes) != 2 || pipes[0].FoldSha != sha {
		t.Fatalf("%+v %+v", left, pipes)
	}
	if head := gitserver.Git(t, filepath.Join(f.sys.volume, "fold"), "rev-parse", "HEAD"); head != sha {
		t.Fatalf("the directory is at %s", head)
	}
}

// No step of a worktree starts while another of its directory still runs one.
func TestTwoWorktreesOfOneDirectoryTakeTurns(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	run := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	set := func(state string) {
		t.Helper()
		if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = $1, lease_id = null, owner_ref = 'gone' where id = $2", state, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	set(apigen.ReleaseStepStateRunning.String())
	hold, err := checkout.SharedHold(f.s, f.ctx, store.ReleaseWorktree{ID: f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).ID, RequestID: r.ID, Path: w.Path})
	if err != nil || !strings.Contains(hold, "build/build") {
		t.Fatalf("%q %v", hold, err)
	}
	set(apigen.ReleaseStepStateSucceeded.String())
	f.passes(r, rel)
}

// An image of the release is built from the directory the release runs in.
func TestAReleaseImageIsBuiltInTheFoldsDirectory(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	f.setState(r.ID, requests.Folded, nil) // built before it was released
	f.until("the fold is built", f.foldIs(r.ID, checkout.Ready))
	f.setState(r.ID, requests.Released, nil)
	id := f.untilImageLease(r, rel, "")
	var worktrees []string
	for _, l := range f.sys.leaseList() {
		if l.ImageBuild != nil {
			worktrees = append(worktrees, l.ImageBuild.Worktree+l.Env[checkout.ReleaseWorktreeEnv])
		}
	}
	if len(worktrees) != 1 || worktrees[0] != "fold" {
		t.Fatalf("%q", worktrees)
	}
	code0 := 0
	f.sys.set(id, "EXITED", &code0, false)
	f.passes(r, rel)
}

// exec runs one statement on the service's database.
func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// plannedByTheOldBinary makes the release's newest move what a binary before
// qits-4251 leaves of a lent release: the ordinary checkout in place of the
// move, and the steps after it still to run over what the fold built.
func (f *fixture) plannedByTheOldBinary(id string) {
	f.t.Helper()
	w := f.worktree(id, apigen.ReleaseWorktreeKindRelease.String())
	f.exec(`update release_step_run s set step = 'checkout', digest = o.digest from release_step_run o
		where s.worktree_id = $1 and s.step = $2 and o.request_id = $3 and o.step = 'checkout'`, w.ID, dsl.ReleaseMoveStepName, id)
	f.exec("update release_step_run set state = 'QUEUED', finished_at = null, exit_code = null, lease_id = null where worktree_id = $1 and phase = 'publish'", w.ID)
	f.exec("update release_worktree set state = 'IN_BUILD' where id = $1", w.ID)
	out := filepath.Join(f.sys.volume, "fold/out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "app"), []byte("fold\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// Nothing of a lent release runs but after its move in place: one a binary
// before qits-4251 planned with the ordinary checkout is planned again, not
// built over the fold's output.
func TestALentReleaseWithoutItsMoveIsPlannedAgain(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	f.passes(r, rel)
	f.plannedByTheOldBinary(r.ID)
	f.passes(r, rel)
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Generation != 2 {
		t.Fatalf("%+v\n%s", w, f.describe())
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.ReleaseMoveStepName); s.State.String() != apigen.ReleaseStepStateSucceeded.String() || s.Generation != 2 {
		t.Fatalf("%+v", s)
	}
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
}

// A deploy that changes what the checkout, the submodules' steps and the
// release's move do (qits-4252) meets a tagged release in its fold's
// directory at any point. What waits is planned again once and does what
// it does now; what the older version ended counts, and a release that
// published is left alone.
func TestATaggedReleaseOutlivesADeployThatChangesTheCheckout(t *testing.T) {
	const checkouts = "(step in ('checkout', 'move to the release commit') or step like 'submodule %')"
	for _, at := range []string{"before the release is planned", "before its move", "after its move", "after it published"} {
		t.Run(strings.ReplaceAll(at, " ", "-"), func(t *testing.T) {
			f := newFixture(t)
			webui := f.sibling("repo-webui", "webui")
			pin := webui.Commit("main", "package.json", "{}\n")
			f.repo.Commit("main", ".gitmodules", gitmodules("service/webui", "webui"))
			f.repo.Gitlink("main", "service/webui", pin)
			r, fold := f.lendable(nil)
			r, rel := f.tagRelease(r, fold, fold)
			state := func(step string) string {
				for _, w := range f.view(r.ID).Worktrees {
					for _, s := range f.steps(r.ID) {
						if w.Kind.String() == apigen.ReleaseWorktreeKindRelease.String() && s.WorktreeID == w.ID && s.Generation == w.Generation && s.Step == step {
							return s.State.String()
						}
					}
				}
				return ""
			}
			reach := func(step string, states ...string) {
				t.Helper()
				for range 500 {
					if slices.Contains(states, state(step)) {
						return
					}
					if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
						t.Fatalf("%+v %v", out, err)
					}
					if !slices.Contains(states, state(step)) {
						f.pass()
						time.Sleep(5 * time.Millisecond)
					}
				}
				t.Fatalf("%s never reached %v\n%s", step, states, f.describe())
			}
			generation, submodule := int64(1), apigen.ReleaseStepStateSkipped.String()
			switch at {
			case "before the release is planned":
				submodule = apigen.ReleaseStepStateSucceeded.String() // the fold's did something else
			case "before its move":
				// As a pass that ended right after the plan leaves it.
				f.passes(r, rel)
				w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
				f.exec("update release_step_run set state = 'QUEUED', started_at = null, finished_at = null, exit_code = null, lease_id = null where worktree_id = $1 and state = 'SUCCEEDED'", w.ID)
				f.exec("update release_worktree set state = $1 where id = $2", checkout.InCheckout, w.ID)
				generation, submodule = 2, apigen.ReleaseStepStateSucceeded.String()
			case "after its move":
				reach(dsl.ReleaseMoveStepName, apigen.ReleaseStepStateSucceeded.String())
			case "after it published":
				f.passes(r, rel)
			}
			f.exec("update release_step_run set digest = 'older' where " + checkouts)
			releases := f.s.Releases
			f.restart()
			f.s.Releases = releases
			f.passes(r, rel)
			if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Generation != generation || w.State.String() != checkout.Ready {
				t.Fatalf("%+v\n%s", w, f.describe())
			}
			if got := state("submodule service/webui"); got != submodule {
				t.Errorf("the submodule's step is %s, not %s\n%s", got, submodule, f.describe())
			}
			if got := state(dsl.ReleaseMoveStepName); got != apigen.ReleaseStepStateSucceeded.String() {
				t.Errorf("the move is %s", got)
			}
			published := 0
			for _, s := range f.steps(r.ID) {
				if s.Step == dsl.PublishArtifactsStep && s.State.String() == apigen.ReleaseStepStateSucceeded.String() {
					published++
				}
			}
			if published != 1 {
				t.Errorf("published %d times\n%s", published, f.describe())
			}
		})
	}
}

// Nor is an image of it built.
func TestNoImageIsBuiltBeforeTheMove(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	f.setState(r.ID, requests.Folded, nil)
	f.until("the fold is built", f.foldIs(r.ID, checkout.Ready))
	f.setState(r.ID, requests.Released, nil)
	first := f.untilImageLease(r, rel, "")
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
	f.exec(`update release_step_run s set step = 'checkout', digest = o.digest from release_step_run o
		where s.worktree_id = $1 and s.step = $2 and o.request_id = $3 and o.step = 'checkout'`, w.ID, dsl.ReleaseMoveStepName, r.ID)
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "planned again") {
		t.Fatalf("%+v %v", out, err)
	}
	f.untilImageLease(r, rel, first)
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Generation != 2 {
		t.Fatalf("%+v\n%s", w, f.describe())
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.ReleaseMoveStepName); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

// A tagged release that left takes its fold's row though the fold is not
// done, as a rollback and a roll-forward leave it: once no step of the fold
// runs. It prepares again what the fold's newest move did not.
func TestATaggedReleaseTakesAFoldThatIsNotDone(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	f.passes(r, rel)
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	f.exec("update release_worktree set state = 'WAITING', generation = generation + 1 where id = $1", w.ID)
	run := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.exec("update release_step_run set state = 'RUNNING' where id = $1", run.ID)
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "waits for the fold's worktree") {
		t.Fatalf("taken while a step of the fold runs: %+v %v", out, err)
	}
	f.exec("update release_step_run set state = 'SUCCEEDED' where id = $1", run.ID)
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSucceeded.String())
	if now := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); now.State.String() != checkout.Lent {
		t.Fatalf("%+v", now)
	}
}

// What a release kept from its fold is on its node: the request is not
// moved off it as if nothing had passed.
func TestKeptStepsCountAsPassedForAMove(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if kept, err := checkout.MoveKept(f.s, f.ctx, r.ID); err != nil || kept != "dependencies/fetch in "+relVersion {
		t.Fatalf("%q %v\n%s", kept, err, f.describe())
	}
}

// A fold whose worktree is not done lends nothing: the release has a
// worktree of its own and prepares it.
func TestAReleaseWhoseFoldCannotBeLentHasItsOwnWorktree(t *testing.T) {
	f := newFixture(t)
	r, fold := f.lendable(nil)
	r, rel := f.tagRelease(r, fold, fold)
	f.exec("update release_worktree set state = 'FAILED' where id = $1", f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).ID)
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSucceeded.String())
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Path != dsl.ReleaseWorktree(relVersion) {
		t.Fatalf("%+v", w)
	}
	if now := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); now.State.String() != checkout.Failed {
		t.Fatalf("%+v", now)
	}
}

// A release keeps its fold's submodules, nested ones too. One the build
// broke is checked out again by its own step: the move says so, and the
// release is planned with nothing kept.
func TestAReleaseKeepsItsFoldsSubmodules(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "as-checked-out", true: "broken"}[broken], func(t *testing.T) {
			f := newFixture(t)
			lib := f.sibling("repo-lib", "lib")
			libPin := lib.Commit("main", "lib.txt", "lib\n")
			webui := f.sibling("repo-webui", "webui")
			webui.Commit("main", ".gitmodules", gitmodules("vendor/lib", "lib"))
			pin := webui.Gitlink("main", "vendor/lib", libPin)
			f.repo.Commit("main", ".gitmodules", gitmodules("service/webui", "webui"))
			f.repo.Gitlink("main", "service/webui", pin)
			r, fold := f.lendable(nil)
			inner := filepath.Join(f.sys.volume, "fold/service/webui/vendor/lib")
			if broken {
				if err := os.RemoveAll(filepath.Join(inner, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(inner, "lib.txt"), []byte("changed"), 0o644); err != nil {
				t.Fatal(err)
			}
			r, rel := f.tagRelease(r, fold, fold)
			f.passes(r, rel)
			state, generation := apigen.ReleaseStepStateSkipped.String(), int64(1)
			if broken {
				state, generation = apigen.ReleaseStepStateSucceeded.String(), 2
			}
			for _, name := range []string{"submodule service/webui", "submodule service/webui/vendor/lib"} {
				if s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), name); s.State.String() != state {
					t.Fatalf("%s: %+v\n%s", name, s, f.describe())
				}
			}
			f.wantPrepared(r.ID, state)
			if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); int64(w.Generation) != generation {
				t.Fatalf("%+v", w)
			}
			if b, _ := os.ReadFile(filepath.Join(inner, "lib.txt")); string(b) != "lib\n" {
				t.Fatalf("%q", b)
			}
		})
	}
}

// A release that waits for memory in the lent directory moves to another
// node on command, prepares there, and publishes from the same path.
func TestAWaitingLentReleaseMovesToAnotherNode(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 4)
	c := f.clock()
	r, fold := f.lendable(nil)
	tgt.Env = f.sys.stepEnv()
	r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, "VERSION", relVersion+"\n"), "VERSION")
	tgt.Take(3950)
	f.until("the release waits for memory", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, s := range f.steps(r.ID) {
			if s.Step == dsl.ReleaseMoveStepName {
				return s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "memory")
			}
		}
		return false
	})
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Path != dsl.FoldWorktree {
		t.Fatalf("%+v", w)
	}
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", true, names{}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	f.until("held on the laptop", f.heldOnTarget2(r.ID))
	f.passes(r, rel)
	f.wantPrepared(r.ID, apigen.ReleaseStepStateSucceeded.String())
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Path != dsl.FoldWorktree {
		t.Fatalf("%+v", w)
	}
}

// An npm package and a Maven module are staged from the lent directory:
// their publish step builds there, and the stage step reads it through the
// name rel/<version>.
func TestPackagesAreStagedFromTheLentDirectory(t *testing.T) {
	steps := func(build string) string {
		return strings.Replace(lendSteps, "&& cat VERSION", "&& "+build, 1)
	}
	for _, c := range []struct {
		name, staged string
		files        map[string]string
	}{
		{"npm", "a1.tgz", map[string]string{
			".config/qits/release.yml":       "artifacts:\n  - { type: npm, name: \"@qits/ui\", path: dist }\n",
			".config/qits/release-steps.yml": steps("mkdir -p dist && echo tarball > dist/qits-ui-$QITS_VERSION.tgz"),
			"package.json":                   `{"name":"@qits/ui","version":"1.0.0"}`,
		}},
		{"maven", "a1.jar", map[string]string{
			".config/qits/release.yml":       "artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:lib\", path: lib }\n",
			".config/qits/release-steps.yml": steps("mkdir -p lib/target && echo jar > lib/target/lib-$QITS_VERSION.jar"),
			"lib/pom.xml": "<project><modelVersion>4.0.0</modelVersion><groupId>eu.wohlben.qits</groupId>" +
				"<artifactId>lib</artifactId><version>" + relVersion + "</version></project>\n",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			r, fold := f.lendable(c.files)
			r, rel := f.tagRelease(r, fold, fold)
			f.until("staged", func() bool {
				out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
				if err != nil || out.State == requests.PhaseFailed || out.State == requests.PhaseBlocked {
					t.Fatalf("%+v %v\n%s", out, err, f.describe())
				}
				_, err = os.Stat(filepath.Join(f.sys.volume, "state/release", relVersion, c.staged))
				return err == nil
			})
			if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.Path != dsl.FoldWorktree {
				t.Fatalf("%+v", w)
			}
			f.wantPrepared(r.ID, apigen.ReleaseStepStateSkipped.String())
		})
	}
}
