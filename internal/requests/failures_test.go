package requests_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// failOn makes the database refuse one kind of write on table, where the
// SQL condition when holds, until the test heals it.
func failOn(t *testing.T, pool *db.Pool, table, event, when string) (heal func()) {
	t.Helper()
	name := "fail_" + strings.ReplaceAll(table+"_"+strings.Fields(event)[0], " ", "_")
	stmts := []string{
		"create or replace function fail() returns trigger language plpgsql as $$ begin raise exception 'injected failure'; end $$",
		fmt.Sprintf("create trigger %s before %s on %s for each row when (%s) execute function fail()", name, event, table, when),
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := pool.Exec(ctx, fmt.Sprintf("drop trigger %s on %s", name, table)); err != nil {
			t.Fatal(err)
		}
	}
}

// frame is a githost event about a branch, as the bus hands it in.
func frame(name, repoID, branch string) eventstream.Frame {
	raw, _ := json.Marshal(map[string]any{"repoId": repoID, "branch": branch})
	return eventstream.Frame{ID: "e1", Name: name, Payload: string(raw)}
}

func injected(t *testing.T, err error) {
	t.Helper()
	var p *requests.Problem
	if err == nil || errors.As(err, &p) || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("got %v, want the injected failure", err)
	}
}

// A database that does not answer is an error for every read and write,
// never a refusal or an empty answer; the listener hands it back, so the
// event is handled again.
func TestADatabaseThatDoesNotAnswer(t *testing.T) {
	env, _, gh := setup(t)
	branch(gh, "ticket/qits-1")
	pool := testkit.Database(t)
	pool.Close()
	s := &requests.Service{DB: pool, Githost: env.Deps.Requests.Githost, Events: env.Deps.Requests.Events, Log: env.Deps.Log}
	calls := map[string]func() error{
		"open":        func() error { _, err := s.Open(ctx, repo, "ticket/qits-1", "", system); return err },
		"join":        func() error { _, err := s.Join(ctx, repo, "ci-rr-1", "ticket/qits-1", "", system); return err },
		"priority":    func() error { _, err := s.SetPriority(ctx, repo, "ci-rr-1", "main", "LOW", system); return err },
		"move":        func() error { _, err := s.Move(ctx, repo, "ci-rr-1", "main", "x", system); return err },
		"withdraw":    func() error { _, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system); return err },
		"get":         func() error { _, err := s.Get(ctx, repo, "ci-rr-1"); return err },
		"in project":  func() error { _, err := s.GetInProject(ctx, "p1", "ci-rr-1"); return err },
		"list":        func() error { _, err := s.List(ctx, repo, ""); return err },
		"list proj":   func() error { _, err := s.ListProject(ctx, "p1", requests.ProjectList{State: ""}); return err },
		"commits":     func() error { _, err := s.CommitsOf(ctx, repo, "ci-rr-1"); return err },
		"changes":     func() error { _, err := s.ChangesOf(ctx, repo, "ci-rr-1", 0); return err },
		"diff":        func() error { _, err := s.DiffOf(ctx, repo, "ci-rr-1", "a"); return err },
		"submodule":   func() error { _, err := s.SubmoduleOf(ctx, repo, "ci-rr-1", "c"); return err },
		"sub diff":    func() error { _, err := s.SubmoduleDiffOf(ctx, repo, "ci-rr-1", "c", "f"); return err },
		"fold":        func() error { _, err := s.Fold(ctx, "x"); return err },
		"moved":       func() error { return s.BranchMoved(ctx, repo, "main") },
		"deleted":     func() error { return s.BranchDeleted(ctx, repo, "ticket/qits-1") },
		"fold branch": func() error { return s.BranchDeleted(ctx, repo, "rel/ci-rr-1/fold") },
		"heard": func() error {
			return s.Listener().Handle(ctx, nil, frame(requests.NamePublishCommit, repo, "main"))
		},
	}
	for name, call := range calls {
		var p *requests.Problem
		if err := call(); err == nil || errors.As(err, &p) {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.FoldOwed(ctx) // logs, and does not stop the folder
}

// An open that fails part way writes nothing: no request, no number used.
func TestAFailedOpenWritesNothing(t *testing.T) {
	env, s, gh := setup(t)
	heal := failOn(t, env.Deps.DB, "release_request_participant", "insert", "true")
	_, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", system)
	injected(t, err)
	if l, _ := s.List(ctx, repo, "all"); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
	heal()
	heal = failOn(t, env.Deps.DB, "release_request_source", "insert", "new.branch <> 'main'")
	_, err = s.Open(ctx, repo, "ticket/qits-1", "", system)
	injected(t, err)
	heal()
	heal = failOn(t, env.Deps.DB, "repository_counter", "update of freeze_threshold", "true")
	_, err = s.Open(ctx, repo, "ticket/qits-1", "", system)
	injected(t, err)
	heal()
	if a := open(t, s, "ticket/qits-1"); a.Request.QualifiedID != "ci-rr-1" {
		t.Fatalf("a number was used: %+v", a.Request)
	}
	// A failed join leaves the request as it was.
	heal = failOn(t, env.Deps.DB, "release_request_source", "insert", "true")
	_, err = s.Open(ctx, repo, branch(gh, "ticket/qits-2"), "", system)
	injected(t, err)
	_, err = s.Join(ctx, repo, "ci-rr-1", "ticket/qits-2", "", system)
	injected(t, err)
	heal()
	if r, _ := s.Get(ctx, repo, "ci-rr-1"); !slices.Equal(sources(r), []string{"main", "ticket/qits-1"}) || r.State != requests.Folded {
		t.Fatalf("%+v", r)
	}
}

// A fold whose outcome cannot be recorded leaves the request as it was,
// still owing the fold; the next round folds it.
func TestAFoldThatCannotBeRecordedStaysOwed(t *testing.T) {
	env, s, gh := setup(t)
	for _, c := range []struct{ table, event, when string }{
		{"release_request_fold", "insert", "true"},
		{"release_request_source", "update of head_sha", "true"},
		{"release_request", "update of state", "new.state = 'FOLDED'"},
	} {
		t.Run(c.table, func(t *testing.T) {
			heal := failOn(t, env.Deps.DB, c.table, c.event, c.when)
			b := branch(gh, "ticket/qits-"+c.table)
			a, err := s.Open(ctx, repo, b, "", system)
			if err != nil {
				t.Fatal(err)
			}
			if a.Request.State != requests.Pending {
				t.Fatalf("%+v", a.Request)
			}
			if _, err := s.Fold(ctx, a.Request.ID); err == nil {
				t.Fatal("no error")
			}
			heal()
			s.FoldOwed(ctx)
			if r, _ := s.Get(ctx, repo, a.Request.ID); r.State != requests.Folded {
				t.Fatalf("%+v", r)
			}
			_, _ = s.Withdraw(ctx, repo, a.Request.ID, "", system)
		})
	}
}

// A move that fails part way leaves the source where it was, and mints
// nothing.
func TestAFailedMoveMovesNothing(t *testing.T) {
	env, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	for _, c := range []struct{ table, event string }{
		{"release_request_source_move", "insert"},
		{"release_request_source", "delete"},
		{"release_request", "insert"},
	} {
		heal := failOn(t, env.Deps.DB, c.table, c.event, "true")
		_, err := s.Move(ctx, repo, "ci-rr-1", "ticket/qits-2", "later", system)
		injected(t, err)
		heal()
	}
	l, _ := s.List(ctx, repo, "all")
	if len(l) != 1 || !slices.Equal(sources(l[0]), []string{"main", "ticket/qits-1", "ticket/qits-2"}) || len(l[0].SourceMoves) != 0 {
		t.Fatalf("%+v", l)
	}
}

// A withdraw that cannot activate the queued request withdraws nothing.
func TestAFailedWithdrawKeepsTheQueue(t *testing.T) {
	env, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	heal := failOn(t, env.Deps.DB, "release_request", "update of state", "old.state = 'QUEUED'")
	_, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system)
	injected(t, err)
	heal()
	if r, _ := s.Get(ctx, repo, "ci-rr-1"); r.State != requests.Folded || r.QueuedNextQualifiedID == nil {
		t.Fatalf("%+v", r)
	}
	if r, _ := s.Get(ctx, repo, "ci-rr-2"); r.State != requests.Queued {
		t.Fatalf("%+v", r)
	}
}

// A deletion the database cannot apply goes back to the listener, which
// hands the event in again; nothing is half done.
func TestAFailedDeletionIsHeardAgain(t *testing.T) {
	env, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	heal := failOn(t, env.Deps.DB, "release_request_source", "delete", "true")
	injected(t, s.Listener().Handle(ctx, nil, frame(requests.NameDeleteBranch, repo, "ticket/qits-2")))
	heal()
	heal = failOn(t, env.Deps.DB, "release_request", "update of state", "new.state = 'PENDING'")
	injected(t, s.BranchDeleted(ctx, repo, "ticket/qits-2"))
	heal()
	heal = failOn(t, env.Deps.DB, "release_request", "update of state", "new.state = 'WITHDRAWN'")
	_, err := s.Move(ctx, repo, "ci-rr-1", "ticket/qits-2", "later", system) // ci-rr-2 holds qits-2 alone
	if err != nil {
		t.Fatal(err)
	}
	injected(t, s.BranchDeleted(ctx, repo, "ticket/qits-2"))
	heal()
	if r, _ := s.Get(ctx, repo, "ci-rr-2"); !slices.Contains(sources(r), "ticket/qits-2") || r.State != requests.Queued {
		t.Fatalf("%+v", r)
	}
	if err := s.BranchDeleted(ctx, repo, "ticket/qits-2"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get(ctx, repo, "ci-rr-2"); r.State != requests.Withdrawn {
		t.Fatalf("heard again: %+v", r)
	}
	if ids, _ := store.New(env.Deps.DB).ListOwedFolds(ctx, requests.FoldStates); len(ids) != 0 {
		t.Fatalf("%v", ids)
	}
}
