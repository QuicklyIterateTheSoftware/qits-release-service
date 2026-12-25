package requests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// midFold is a githost that calls merging, once, when a fold asks it to
// merge: the request is stored PENDING then and its fold has not landed.
type midFold struct {
	requests.Githost
	merging func()
}

func (g *midFold) Merge(ctx context.Context, repoID string, m githost.Merge) (githost.MergeResult, error) {
	if f := g.merging; f != nil {
		g.merging = nil
		f()
	}
	return g.Githost.Merge(ctx, repoID, m)
}

// starting is the standing checkout, whose next start goes through start.
type starting struct {
	*checkout.Service
	start func(run func() (int64, error)) (int64, error)
}

func (r *starting) CheckedOutputs(context.Context, store.ReleaseRequest, string) ([]string, error) {
	return nil, nil
}

func (r *starting) RunAutomation(ctx context.Context, requestID, kind, sha string) (int64, error) {
	run := func() (int64, error) { return r.Service.RunAutomation(ctx, requestID, kind, sha) }
	if f := r.start; f != nil {
		r.start = nil
		return f(run)
	}
	return run()
}

// startedBy passes the automations of a request with two branches and an
// owed dependency bump, whose start goes through start. It answers what the
// pass logged, the request's first view and the services.
func startedBy(t *testing.T, start func(s *requests.Service, gh *midFold, v requests.View, run func() (int64, error)) (int64, error)) (string, requests.View, *requests.Service, *auto.Service) {
	t.Helper()
	_, s, fake, _ := gated(t)
	fake.SetFile(repo, "Dockerfile", "ARG QITS_RELEASE_IMAGE=qits/qits-release:2026.1201.1\nFROM ${QITS_RELEASE_IMAGE}\n")
	gh := &midFold{Githost: s.Githost}
	s.Githost = gh
	fake.PushFiles(repo, "ticket/qits-1", "Dockerfile")
	open(t, s, "ticket/qits-1")
	asked, err := s.AskBump(ctx, repo, branch(fake, "ticket/qits-2"), "", json.RawMessage(raceChanges), system)
	if err != nil {
		t.Fatal(err)
	}
	v := asked.Request
	if v.State != requests.Folded {
		t.Fatalf("the request is %s", v.State)
	}
	called := false
	run := &starting{Service: &checkout.Service{DB: s.DB, Events: s.Events}}
	run.start = func(r func() (int64, error)) (int64, error) {
		called = true
		return start(s, gh, v, r)
	}
	var log bytes.Buffer
	a := &auto.Service{DB: s.DB, Githost: gh.Githost.(auto.Githost), Runner: run, Folder: s, States: requests.GateStates, Domain: "wohlben.eu",
		GoModulePrefix: "qits.wohlben.eu", Events: s.Events, Log: slog.New(slog.NewTextHandler(&log, nil))}
	if err := a.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatalf("the pass started no automation:\n%s", log.String())
	}
	return log.String(), v, s, a
}

func bumpAt(t *testing.T, s *requests.Service, id, sha string) store.ReleaseAutomation {
	t.Helper()
	row, err := store.New(s.DB).GetAutomation(ctx, store.GetAutomationParams{RequestID: id, Sha: sha, Kind: "dependency-bump"})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// A request folded again while an automation starts is no fault (qits-5281,
// qlana-rr-154): the pass listed the bump at a landed fold, a branch moved
// out of the request, and the start found it PENDING. No ERROR is logged,
// and the next pass runs the bump at the new fold by itself.
func TestAFoldAgainWhileAnAutomationStartsIsNoError(t *testing.T) {
	var refused error
	var moved requests.View
	out, v, s, a := startedBy(t, func(s *requests.Service, gh *midFold, v requests.View, run func() (int64, error)) (gen int64, err error) {
		gh.merging = func() { gen, err = run() }
		m, moveErr := s.Move(ctx, repo, v.ID, "ticket/qits-2", "later", system)
		if moveErr != nil {
			t.Fatal(moveErr)
		}
		refused, moved = err, m.From
		return gen, err
	})
	if refused == nil || refused.Error() != v.QualifiedID+" is PENDING; an automation runs on a landed fold" {
		t.Fatalf("the start was answered %v", refused)
	}
	if strings.Contains(out, "level=ERROR") || strings.Contains(out, "level=WARN") {
		t.Fatalf("a request that folds again was logged as a fault:\n%s", out)
	}
	if strings.Count(out, "level=INFO") != 1 || !strings.Contains(out, "is PENDING") {
		t.Fatalf("the wait was not logged once at INFO:\n%s", out)
	}
	if moved.State != requests.Folded || *moved.MergedSha == *v.MergedSha {
		t.Fatalf("the request did not fold again: %s", moved.State)
	}
	if err := a.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if was, is := bumpAt(t, s, v.ID, *v.MergedSha), bumpAt(t, s, v.ID, *moved.MergedSha); was.State != auto.Superseded || is.State != auto.Running {
		t.Fatalf("the old fold's bump is %s, the new fold's %s", was.State, is.State)
	}
}

// The wait does not last: while the new fold has not landed, the next pass
// ends the listed row and starts nothing, so the refusal is logged once and
// not every pass (qits-5281).
func TestAFoldThatDoesNotLandIsRefusedOnce(t *testing.T) {
	log, v, s, a := startedBy(t, func(s *requests.Service, gh *midFold, v requests.View, run func() (int64, error)) (int64, error) {
		if _, err := s.DB.Exec(ctx, `update release_request set state = $1 where id = $2`, requests.Pending, v.ID); err != nil {
			t.Fatal(err)
		}
		return run()
	})
	if strings.Contains(log, "level=ERROR") || !strings.Contains(log, "is PENDING") {
		t.Fatalf("the refusal was logged as:\n%s", log)
	}
	var again bytes.Buffer
	a.Log = slog.New(slog.NewTextHandler(&again, nil))
	if err := a.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := bumpAt(t, s, v.ID, *v.MergedSha); got.State != auto.Superseded || again.Len() != 0 {
		t.Fatalf("the row is %s, the next pass logged:\n%s", got.State, again.String())
	}
}

// Any other failure to start an automation stays an ERROR (qits-5281), one
// with the refusal's very words too: its type tells it, never its text.
func TestAnyOtherFailureToStartAnAutomationIsAnError(t *testing.T) {
	for _, failure := range []string{"the database is gone", "ci-rr-1 is PENDING; an automation runs on a landed fold"} {
		out, _, _, _ := startedBy(t, func(*requests.Service, *midFold, requests.View, func() (int64, error)) (int64, error) {
			return 0, errors.New(failure)
		})
		if !strings.Contains(out, `level=ERROR msg="an automation could not be driven; the next pass tries again"`) || !strings.Contains(out, failure) {
			t.Fatalf("%q was not logged as an ERROR:\n%s", failure, out)
		}
	}
}
