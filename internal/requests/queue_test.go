package requests_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// queuedPair opens ci-rr-1 on ticket/qits-1 and, past a freeze of one,
// ci-rr-2 queued behind it on ticket/qits-2.
func queuedPair(t *testing.T, s *requests.Service, gh *testkit.Githost) (active, queued requests.View) {
	t.Helper()
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	active = open(t, s, branch(gh, "ticket/qits-1")).Request
	queued = open(t, s, branch(gh, "ticket/qits-2")).Request
	if queued.State != requests.Queued || queued.QueuedBehind == nil || *queued.QueuedBehind != active.ID {
		t.Fatalf("not queued: %+v", queued)
	}
	return active, queued
}

// promoted says the request is the active one now: no longer queued, and
// its first fold landed (folded by the caller's path or by FoldOwed).
func promoted(t *testing.T, s *requests.Service, id string) {
	t.Helper()
	s.FoldOwed(ctx)
	v := get(t, s, id)
	if v.State == requests.Queued || v.QueuedBehind != nil || v.MergedSha == nil {
		t.Fatalf("%s was not promoted: %s %s behind %v", v.QualifiedID, v.State, text(v.Detail), v.QueuedBehindQualifiedID)
	}
}

// A request whose release goes out (RELEASED, its publish phase still
// waiting) frees the active slot: the queued request is promoted at once,
// and a new branch queues behind it instead of opening a request past it
// (qits-3770: qrels-rr-62 released past qrels-rr-61).
func TestAReleasedRequestPromotesTheQueue(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	a, q := queuedPair(t, s, gh)
	verdict(t, s, a, requests.VerdictGreen, "")
	if got := evaluate(t, s, a); got.State != requests.Released {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	promoted(t, s, q.ID)
	n := open(t, s, branch(gh, "ticket/qits-3"))
	if n.Request.QualifiedID != "ci-rr-3" || !n.Placement.Queued || text(n.Request.QueuedBehindQualifiedID) != "ci-rr-2" {
		t.Fatalf("a new branch went past the promoted request: %+v %+v", n.Placement, n.Request)
	}
}

// A request released through to FINALIZED leaves its queue promoted.
func TestAFinalizedRequestPromotesTheQueue(t *testing.T) {
	_, s, gh := releasing(t)
	a, q := queuedPair(t, s, gh)
	verdict(t, s, a, requests.VerdictGreen, "")
	if got := evaluate(t, s, a); got.State != requests.Finalized {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	promoted(t, s, q.ID)
}

// Every state that is not open promotes on the write that reaches it,
// also from RELEASED, where a queue stranded by an older build still waits.
func TestEveryConclusionPromotesTheQueue(t *testing.T) {
	for _, c := range []struct{ from, to string }{
		{requests.Folded, requests.Released},
		{requests.Released, requests.Finalized},
		{requests.Released, requests.Obsolete},
		{requests.Released, requests.Withdrawn},
		{requests.Folded, requests.Withdrawn},
	} {
		t.Run(c.from+">"+c.to, func(t *testing.T) {
			_, s, gh := setup(t)
			a, q := queuedPair(t, s, gh)
			if c.from != requests.Folded {
				strand(t, s, a.ID, c.from)
			}
			if err := s.MoveState(ctx, a.ID, c.from, c.to); err != nil {
				t.Fatal(err)
			}
			promoted(t, s, q.ID)
		})
	}
}

// strand writes a request's state behind the service's back, as the
// writes before qits-3770 left it: concluded, its queue still waiting.
func strand(t *testing.T, s *requests.Service, id, state string) {
	t.Helper()
	if _, err := s.DB.Exec(ctx, `update release_request set state = $2 where id = $1`, id, state); err != nil {
		t.Fatal(err)
	}
}

// A REJECTED request is open and keeps the active slot: its queue waits,
// a new branch joins the queued request, and withdrawing the rejected one
// promotes the queue.
func TestARejectedRequestKeepsItsQueue(t *testing.T) {
	_, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	a := open(t, s, branch(gh, "ticket/qits-1")).Request
	q := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, a, requests.VerdictRed, "STEP_FAILED")
	if got := evaluate(t, s, a); got.State != requests.Rejected {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	if err := s.PromoteStranded(ctx); err != nil {
		t.Fatal(err)
	}
	if v := get(t, s, q.ID); v.State != requests.Queued {
		t.Fatalf("promoted past a REJECTED request: %+v", v)
	}
	if j := open(t, s, branch(gh, "ticket/qits-3")); j.Request.ID != q.ID || !j.Placement.Queued {
		t.Fatalf("%+v", j)
	}
	if _, err := s.Withdraw(ctx, repo, a.QualifiedID, "", system); err != nil {
		t.Fatal(err)
	}
	promoted(t, s, q.ID)
}

// The folder's round, run at start-up and every interval, promotes a queue
// whose predecessor concluded without promoting it (qlana-rr-25 behind a
// FINALIZED qlana-rr-24).
func TestTheFolderPromotesAStrandedQueue(t *testing.T) {
	_, s, gh := setup(t)
	a, q := queuedPair(t, s, gh)
	strand(t, s, a.ID, requests.Finalized)
	if err := s.PromoteStranded(ctx); err != nil {
		t.Fatal(err)
	}
	promoted(t, s, q.ID)
	if err := s.PromoteStranded(ctx); err != nil {
		t.Fatalf("again: %v", err)
	}
	if v := get(t, s, q.ID); v.State == requests.Queued {
		t.Fatalf("%+v", v)
	}
}

// A new branch on a repository whose queue is stranded promotes it first
// and queues behind it, never opening a request past it.
func TestOpenPromotesAStrandedQueueFirst(t *testing.T) {
	_, s, gh := setup(t)
	a, q := queuedPair(t, s, gh)
	strand(t, s, a.ID, requests.Released)
	n := open(t, s, branch(gh, "ticket/qits-3"))
	if n.Request.QualifiedID != "ci-rr-3" || !n.Placement.Queued || text(n.Request.QueuedBehindQualifiedID) != q.QualifiedID {
		t.Fatalf("%+v %+v", n.Placement, n.Request)
	}
	promoted(t, s, q.ID)
}
