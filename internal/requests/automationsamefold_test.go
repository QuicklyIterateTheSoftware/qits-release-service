package requests_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// ending is the standing checkout, whose newest runs end unchanged once
// done is set, or as ends says. checked are the kinds QA checks.
type ending struct {
	*checkout.Service
	runs    map[string]int
	done    bool
	ends    func(kind string) auto.Outcome
	checked []string
}

func (r *ending) CheckedOutputs(context.Context, store.ReleaseRequest, string) ([]string, error) {
	return r.checked, nil
}

func (r *ending) RunAutomation(ctx context.Context, requestID, kind, sha string) (int64, error) {
	gen, err := r.Service.RunAutomation(ctx, requestID, kind, sha)
	if err == nil {
		r.runs[kind]++
	}
	return gen, err
}

func (r *ending) Outcome(ctx context.Context, requestID, kind string, generation int64) (auto.Outcome, error) {
	if r.ends != nil {
		return r.ends(kind), nil
	}
	if r.done {
		return auto.Outcome{Done: true, Summary: &auto.Summary{Kind: kind, Paths: []string{}}}, nil
	}
	return r.Service.Outcome(ctx, requestID, kind, generation)
}

// sameFold is a request on the one branch it folds, whose bump runs and
// whose CLI tapes wait for it. The githost leaves out contained sources, as
// the real one does, so the fold is the branch's own commit.
type sameFold struct {
	t    *testing.T
	s    *requests.Service
	fake *testkit.Githost
	gh   *midFold
	a    *auto.Service
	run  *ending
	v    requests.View
}

const outer, inner = "epic/qits-2", "ticket/qits-3"

func sameFolding(t *testing.T) *sameFold {
	t.Helper()
	f := folding(t, func(s *requests.Service) (requests.Asked, error) {
		return s.AskBump(ctx, repo, outer, "", json.RawMessage(raceChanges), system)
	})
	f.pass()
	f.are(auto.Running, auto.Waiting)
	return f
}

// folding is the request ask opens on outer, folded and not decided yet.
func folding(t *testing.T, ask func(*requests.Service) (requests.Asked, error)) *sameFold {
	t.Helper()
	_, s, fake := merging(t)
	s.Automations = requests.StoredAutomations{Service: s}
	fake.SetFile(repo, "Dockerfile", "ARG QITS_RELEASE_IMAGE=qits/qits-release:2026.1201.1\nFROM ${QITS_RELEASE_IMAGE}\n")
	fake.SetFile(repo, "tapes/prepare.sh", "true\n")
	fake.PushFiles(repo, outer, "Dockerfile")
	fake.Push(repo, inner)
	mergeInto(t, s, fake, inner, outer)
	gh := &midFold{Githost: s.Githost}
	s.Githost = gh
	asked, err := ask(s)
	if err != nil {
		t.Fatal(err)
	}
	f := &sameFold{t: t, s: s, fake: fake, gh: gh, v: asked.Request,
		run: &ending{Service: &checkout.Service{DB: s.DB, Events: s.Events}, runs: map[string]int{}}}
	f.a = &auto.Service{DB: s.DB, Githost: gh.Githost.(auto.Githost), Runner: f.run, Folder: s, States: requests.GateStates, Domain: "wohlben.eu",
		GoModulePrefix: "qits.wohlben.eu", Events: s.Events, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if f.v.State != requests.Folded || *f.v.MergedSha != fake.Head(repo, outer) {
		t.Fatalf("the request is %s at %s", f.v.State, text(f.v.MergedSha))
	}
	return f
}

func (f *sameFold) pass() {
	f.t.Helper()
	if err := f.a.Pass(ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sameFold) at(kind string) store.ReleaseAutomation {
	f.t.Helper()
	row, err := store.New(f.s.DB).GetAutomation(ctx, store.GetAutomationParams{RequestID: f.v.ID, Sha: *f.v.MergedSha, Kind: kind})
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *sameFold) are(bump, tapes string) {
	f.t.Helper()
	if b, c := f.at("dependency-bump"), f.at("cli-tapes"); b.State != bump || c.State != tapes {
		f.t.Fatalf("the bump is %s (%s), the tapes %s (%s); want %s and %s", b.State, text(b.Detail), c.State, text(c.Detail), bump, tapes)
	}
}

// landed fails unless the request is on the very fold it started with.
func (f *sameFold) landed() {
	f.t.Helper()
	if got := get(f.t, f.s, f.v.ID); got.State != requests.Folded || *got.MergedSha != *f.v.MergedSha {
		f.t.Fatalf("the request is %s at %s, not at %s again", got.State, text(got.MergedSha), *f.v.MergedSha)
	}
}

// moved folds the request again once outer moved.
func (f *sameFold) moved() {
	f.t.Helper()
	if err := f.s.BranchMoved(ctx, repo, outer); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.s.Fold(ctx, f.v.ID); err != nil {
		f.t.Fatal(err)
	}
}

// missing deletes outer: no fold lands.
func (f *sameFold) missing() {
	f.t.Helper()
	f.fake.Delete(repo, outer)
	f.moved()
	if got := get(f.t, f.s, f.v.ID); got.State != requests.SourceMissing {
		f.t.Fatal(got.State)
	}
}

// pushedBack pushes outer back as it was: the fold lands on the same commit.
func (f *sameFold) pushedBack() {
	f.t.Helper()
	f.back(*f.v.MergedSha)
	f.landed()
}

// back pushes outer back at sha and folds the request again.
func (f *sameFold) back(sha string) {
	f.t.Helper()
	if _, err := f.s.Githost.Merge(ctx, repo, githost.Merge{Target: "refs/heads/" + outer, Sources: []string{sha}}); err != nil {
		f.t.Fatal(err)
	}
	f.moved()
}

// goesOn fails unless the automations run once more and the gate passes.
func (f *sameFold) goesOn() {
	f.t.Helper()
	f.pass()
	f.are(auto.Running, auto.Waiting)
	f.pass()
	if f.run.runs["dependency-bump"] != 2 {
		f.t.Fatalf("the bump ran %d times", f.run.runs["dependency-bump"])
	}
	f.run.done = true
	for range 3 {
		f.pass()
	}
	f.are(auto.Fresh, auto.Fresh)
	if f.run.runs["dependency-bump"] != 2 || f.run.runs["cli-tapes"] != 1 {
		f.t.Fatalf("the runs are %v", f.run.runs)
	}
	g, err := f.s.Automations.Gate(ctx, store.ReleaseRequest{ID: f.v.ID}, *f.v.MergedSha)
	if err != nil || g.State != requests.GatePassed {
		f.t.Fatalf("%v: the gate is %s: %s", err, g.State, g.Detail)
	}
}

// passWhileJoining joins a branch the fold already contains, and passes the
// automations while that fold is being made.
func (f *sameFold) passWhileJoining() {
	f.t.Helper()
	f.gh.merging = func() { f.pass() }
	if _, err := f.s.Join(ctx, repo, f.v.ID, inner, "", system); err != nil {
		f.t.Fatal(err)
	}
	if f.gh.merging != nil {
		f.t.Fatal("the join made no fold")
	}
	f.landed()
	f.are(auto.Superseded, auto.Superseded)
}

// A joined branch the fold already contains folds the request to the same
// commit (qits-5288). A pass meanwhile found it PENDING and superseded its
// automations; the commit was decided already, so nothing owed them again
// and the request waited on them for good.
func TestAFoldToTheSameCommitDuringAPassGoesOn(t *testing.T) {
	f := sameFolding(t)
	f.passWhileJoining()
	f.goesOn()
}

// So does a branch that was missing and is pushed back as it was.
func TestAMissingBranchPushedBackGoesOn(t *testing.T) {
	f := sameFolding(t)
	f.missing()
	f.pass()
	f.are(auto.Superseded, auto.Superseded)
	f.pushedBack()
	f.goesOn()
}

// A fold a person waived ships without its automations: they stay ended.
func TestAWaivedFoldsAutomationsStayEnded(t *testing.T) {
	f := sameFolding(t)
	f.passWhileJoining()
	if err := store.New(f.s.DB).InsertWaiver(ctx, store.InsertWaiverParams{ID: "w", RequestID: f.v.ID, MergedSha: *f.v.MergedSha,
		Actor: "a person", Reason: "stuck", WaivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.are(auto.Superseded, auto.Superseded)
	if !strings.Contains(text(f.at("cli-tapes").Detail), "PENDING") {
		t.Fatal(text(f.at("cli-tapes").Detail))
	}
}
