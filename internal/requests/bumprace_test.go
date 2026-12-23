package requests_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// emptyTree is a githost whose folds hold no file: every kind but the
// dependency bump is not applicable, and the bump only by the ask.
type emptyTree struct{}

func (emptyTree) File(context.Context, string, string, string) (string, error) {
	return "", githost.ErrNotFound
}
func (emptyTree) Tree(context.Context, string, string) ([]string, error) { return nil, nil }
func (emptyTree) Changes(context.Context, string, string, string) (githost.Changes, error) {
	return githost.Changes{}, nil
}
func (emptyTree) ChangesFrom(context.Context, string, string, string, int) (githost.Changes, error) {
	return githost.Changes{}, nil
}
func (emptyTree) Log(context.Context, string, string, string) (githost.Log, error) {
	return githost.Log{}, nil
}
func (emptyTree) ProjectRepositories(context.Context, string) ([]githost.Repository, error) {
	return nil, nil
}
func (emptyTree) TagList(context.Context, string) ([]githost.Tag, error) { return nil, nil }
func (emptyTree) Branch(context.Context, string, string) (githost.Branch, error) {
	return githost.Branch{}, githost.ErrNotFound
}

// pausing is a runner whose CheckedOutputs, which a decision reads after
// the fold's facts and before it writes its rows, says so on read and
// waits for resume: the moment of the race.
type pausing struct {
	read   chan struct{}
	resume chan struct{}
}

func (p pausing) RunAutomation(context.Context, string, string, string) (int64, error) { return 1, nil }
func (p pausing) Outcome(context.Context, string, string, int64) (auto.Outcome, error) {
	return auto.Outcome{}, nil
}
func (p pausing) Stop(context.Context, string, string) error { return nil }
func (p pausing) CheckedOutputs(context.Context, store.ReleaseRequest, string) ([]string, error) {
	p.read <- struct{}{}
	<-p.resume
	return nil, nil
}

// paused starts an automations pass that stops once it read a fold's facts;
// resume lets it write its rows and answers its error.
func paused(t *testing.T, s *requests.Service) (wait func(), resume func() error) {
	t.Helper()
	run := pausing{read: make(chan struct{}), resume: make(chan struct{})}
	a := &auto.Service{DB: s.DB, Githost: emptyTree{}, Runner: run, Folder: s, States: requests.GateStates, Domain: "wohlben.eu", GoModulePrefix: "qits.wohlben.eu",
		Events: s.Events, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan error, 1)
	go func() { done <- a.Pass(ctx) }()
	wait = func() {
		select {
		case <-run.read:
		case err := <-done:
			t.Fatalf("the pass decided no fold: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("the pass never read a fold")
		}
	}
	return wait, func() error {
		close(run.resume)
		return <-done
	}
}

const raceChanges = `[{"ecosystem":"docker","manifestPath":"Dockerfile","name":"qits/qits-release","to":"2026.1216.1",` +
	`"location":"arg:QITS_RELEASE_IMAGE"}]`

// owedAndKept says the request's bump is owed at its fold and the request
// is not withdrawn; then, once its bump wrote nothing, it is withdrawn as
// empty all the same.
func owedAndKept(t *testing.T, s *requests.Service, v requests.View) {
	t.Helper()
	q := store.New(s.DB)
	a, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "dependency-bump"})
	if err != nil {
		t.Fatal(err)
	}
	if a.State == auto.NotApplicable {
		t.Fatalf("the bump was decided not applicable: %q", text(a.Detail))
	}
	if got := evaluate(t, s, v); got.State == requests.Withdrawn {
		t.Fatalf("withdrawn with the bump owed: %q", text(got.Detail))
	}
	setState(t, q, a, auto.Fresh, nil)
	if got := evaluate(t, s, v); got.State != requests.Withdrawn || text(got.Detail) != requests.EmptyFoldReason {
		t.Fatalf("a bump that wrote nothing left %s %q", got.State, text(got.Detail))
	}
}

// A REQUEST AN ASK OPENS IS NEVER DECIDED WITHOUT ITS ASK (qits-3995): an
// automations pass that reads the request's fold the moment Open committed
// it, and writes its rows only after AskBump returned, still owes the bump a
// run. Before, the ask was stored after Open, the pass wrote "asked for no
// bump" after the ask looked for its row, and the request was withdrawn as
// an empty fold.
func TestAPassBetweenOpenAndAskStillRunsTheBump(t *testing.T) {
	defer requests.NoEmptyFoldGrace()()
	_, s, _, _ := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	var resume func() error
	s.AfterOpen(func(context.Context, string) {
		var wait func()
		wait, resume = paused(t, s)
		wait()
	})
	asked, err := s.AskBump(ctx, repo, "main", "", json.RawMessage(raceChanges), system)
	if err != nil {
		t.Fatal(err)
	}
	if asked.Placement.Outcome != requests.Created || resume == nil {
		t.Fatalf("%+v", asked.Placement)
	}
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	owedAndKept(t, s, asked.Request)
}

// An ask that joins a request whose fold a pass is deciding (qits-3995):
// the pass read the fold's facts before the ask, and writes its rows after
// it. The ask is read again under the repository's lock, so the bump is
// owed all the same.
func TestAnAskDuringADecisionRunsTheBump(t *testing.T) {
	defer requests.NoEmptyFoldGrace()()
	_, s, _, _ := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	v := open(t, s, "main").Request
	wait, resume := paused(t, s)
	wait()
	asked, err := s.AskBump(ctx, repo, "main", "", json.RawMessage(raceChanges), system)
	if err != nil {
		t.Fatal(err)
	}
	if asked.Placement.Outcome != requests.Present || asked.Request.ID != v.ID {
		t.Fatalf("%+v", asked.Placement)
	}
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	owedAndKept(t, s, v)
}
