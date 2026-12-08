package requests_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A withdrawn request deletes its fold and every automation branch it may
// have left on the githost, once: a ref that is not there counts, and a
// later sweep asks nothing more.
func TestWithdrawnRequestDeletesItsRefs(t *testing.T) {
	env, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Push(repo, "rel/ci-rr-1/auto/estate-pins")
	if _, err := env.Deps.DB.Exec(ctx, `insert into release_automation (id, request_id, sha, kind, state, trigger, created_at, updated_at)
		values ('a1', $1, $2, 'estate-pins', 'FRESH', 'FOLD', now(), now()), ('a2', $1, $2, 'cli-tapes', 'FRESH', 'FOLD', now(), now())`, r.ID, *r.MergedSha); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEndedRefs(ctx); err != nil || len(gh.Deleted()) != 0 {
		t.Fatalf("an open request's refs went: %v %v", err, gh.Deleted())
	}
	if _, err := s.Withdraw(ctx, repo, r.ID, "", system); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEndedRefs(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{repo + "/rel/ci-rr-1/fold", repo + "/rel/ci-rr-1/auto/estate-pins"}
	if got := gh.Deleted(); !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}
	if err := s.DeleteEndedRefs(ctx); err != nil || len(gh.Deleted()) != 2 {
		t.Fatalf("swept again: %v %v", err, gh.Deleted())
	}
}

// A githost that does not delete leaves the request owing it, and the next
// try waits; once due, a sweep deletes the refs.
func TestRefsTheGithostKeepsAreTriedAgain(t *testing.T) {
	env, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	if _, err := s.Withdraw(ctx, repo, r.ID, "", system); err != nil {
		t.Fatal(err)
	}
	gh.Answer(testkit.WriteDelete, http.StatusServiceUnavailable, map[string]string{"error": "down"})
	if err := s.DeleteEndedRefs(ctx); err != nil {
		t.Fatal(err)
	}
	var attempts int
	var due time.Time
	if err := env.Deps.DB.QueryRow(ctx, `select refs_attempts, refs_due_at from release_request where id = $1`, r.ID).Scan(&attempts, &due); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || time.Until(due) < 20*time.Second {
		t.Fatalf("attempts %d, due %v", attempts, due)
	}
	gh.Answer(testkit.WriteDelete, 0, nil)
	if err := s.DeleteEndedRefs(ctx); err != nil || len(gh.Deleted()) != 0 {
		t.Fatalf("not due yet, yet swept: %v %v", err, gh.Deleted())
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set refs_due_at = now() - interval '1 second' where id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEndedRefs(ctx); err != nil || !slices.Equal(gh.Deleted(), []string{repo + "/rel/ci-rr-1/fold"}) {
		t.Fatalf("not swept when due: %v %v", err, gh.Deleted())
	}
}

// The sweep stops at a database that does not answer.
func TestRefSweepNeedsTheDatabase(t *testing.T) {
	_, s, _ := setup(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.DeleteEndedRefs(cancelled); err == nil {
		t.Fatal("no error from a cancelled sweep")
	}
}
