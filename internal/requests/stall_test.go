package requests_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// stallSetup is setup with the stall thresholds of the defaults.
func stallSetup(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost) {
	t.Helper()
	env, s, gh := setup(t)
	s.StallPending, s.StallReady, s.StallReleased = 2*time.Hour, time.Hour, time.Hour
	return env, s, gh
}

// standIn puts request id in state since ago, its stay not announced.
func standIn(t *testing.T, env *testkit.Env, id, state string, ago time.Duration) {
	t.Helper()
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = $2, state_since = now() - $3::interval, stalled_at = null where id = $1`,
		id, state, ago.String()); err != nil {
		t.Fatal(err)
	}
}

// clock reads request id's state_since and stalled_at.
func clock(t *testing.T, env *testkit.Env, id string) (time.Time, *time.Time) {
	t.Helper()
	var since time.Time
	var stalled *time.Time
	if err := env.Deps.DB.QueryRow(ctx, `select state_since, stalled_at from release_request where id = $1`, id).Scan(&since, &stalled); err != nil {
		t.Fatal(err)
	}
	return since, stalled
}

func stalls(env *testkit.Env) []events.Stalled {
	var out []events.Stalled
	for _, e := range env.Bus.Of(events.NameStalled) {
		out = append(out, e.Payload.(events.Stalled))
	}
	return out
}

// A request READY for three hours is claimed and announced once; the next
// pass announces nothing.
func TestStallPassAnnouncesAStayOnce(t *testing.T) {
	env, s, gh := stallSetup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	standIn(t, env, r.ID, requests.Ready, 3*time.Hour)
	env.Bus.Reset()
	if err := s.StallPass(ctx); err != nil {
		t.Fatal(err)
	}
	got := env.Bus.Of(events.NameStalled)
	if len(got) != 1 {
		t.Fatalf("events: %v", env.Bus.Names())
	}
	e := got[0].Payload.(events.Stalled)
	since, stalled := clock(t, env, r.ID)
	if stalled == nil || !got[0].OccurredAt.Equal(*stalled) || e.StalledAt != events.Instant(*stalled) || e.Since != events.Instant(since) {
		t.Fatalf("at %v, stalled %v, %+v", got[0].OccurredAt, stalled, e)
	}
	if e.ReleaseRequestQualifiedID != "ci-rr-1" || e.State != requests.Ready || e.ProjectID != "" || e.ProjectSlug != "qits" ||
		e.RepoID != repo || e.RepoName == nil || *e.RepoName != "qits-ci-service" || e.BackingBranch != "rel/ci-rr-1/fold" || e.MergedSha == nil || *e.MergedSha != *r.MergedSha ||
		len(e.Branches) != 2 || e.Branches[0] != "main" || e.Branches[1] != "ticket/qits-1" {
		t.Fatalf("%+v", e)
	}
	if err := s.StallPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(stalls(env)); n != 1 {
		t.Fatalf("announced %d times", n)
	}
}

// Under its threshold a stay is not announced; PENDING and FOLDED share
// the longer one.
func TestStallPassWaitsForTheThreshold(t *testing.T) {
	env, s, gh := stallSetup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	standIn(t, env, r.ID, requests.Folded, 90*time.Minute)
	env.Bus.Reset()
	if err := s.StallPass(ctx); err != nil || len(stalls(env)) != 0 {
		t.Fatalf("FOLDED for 90m announced: %v %v", err, env.Bus.Names())
	}
	standIn(t, env, r.ID, requests.Folded, 150*time.Minute)
	if err := s.StallPass(ctx); err != nil || len(stalls(env)) != 1 || stalls(env)[0].State != requests.Folded {
		t.Fatalf("FOLDED for 150m: %v %+v", err, stalls(env))
	}
}

// A detail-only change keeps the clock and the announcement; a state move
// restarts the clock and clears it, so the new stay is announced anew.
func TestStateClockMovesWithTheStateOnly(t *testing.T) {
	env, s, gh := stallSetup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	standIn(t, env, r.ID, requests.Folded, 3*time.Hour)
	if err := s.StallPass(ctx); err != nil {
		t.Fatal(err)
	}
	since, stalled := clock(t, env, r.ID)
	if stalled == nil {
		t.Fatal("not claimed")
	}
	q := store.Open(env.Deps.DB)
	detail := "still waiting"
	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: r.ID, State: requests.Folded, Detail: &detail, UpdatedAt: at, AttemptStartedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{ID: r.ID, State: requests.Folded, Detail: &detail, MergedSha: r.MergedSha, UpdatedAt: at, AttemptStartedAt: at}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.SetRequestStateFrom(ctx, store.SetRequestStateFromParams{ID: r.ID, State: requests.Folded, Detail: &detail, UpdatedAt: at, AttemptStartedAt: at, FromState: requests.Folded}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if s2, st2 := clock(t, env, r.ID); !s2.Equal(since) || st2 == nil || !st2.Equal(*stalled) {
		t.Fatalf("a detail change moved the clock: %v→%v, %v→%v", since, s2, stalled, st2)
	}

	// A state move, by each writer.
	moves := []func(at time.Time) error{
		func(at time.Time) error {
			return q.SetRequestState(ctx, store.SetRequestStateParams{ID: r.ID, State: requests.Ready, UpdatedAt: at, AttemptStartedAt: at})
		},
		func(at time.Time) error {
			_, err := q.SetRequestStateFrom(ctx, store.SetRequestStateFromParams{ID: r.ID, State: requests.Ready, UpdatedAt: at, AttemptStartedAt: at, FromState: requests.Folded})
			return err
		},
		func(at time.Time) error {
			return q.UpdateRequest(ctx, store.UpdateRequestParams{ID: r.ID, State: requests.Ready, MergedSha: r.MergedSha, UpdatedAt: at, AttemptStartedAt: at})
		},
		// The same state on a new fold commit is a new stay too.
		func(at time.Time) error {
			sha := "0123456789abcdef0123456789abcdef01234567"
			return q.UpdateRequest(ctx, store.UpdateRequestParams{ID: r.ID, State: requests.Folded, MergedSha: &sha, UpdatedAt: at, AttemptStartedAt: at})
		},
	}
	for i, move := range moves {
		standIn(t, env, r.ID, requests.Folded, 3*time.Hour)
		if _, err := env.Deps.DB.Exec(ctx, `update release_request set stalled_at = now(), merged_sha = $2 where id = $1`, r.ID, *r.MergedSha); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Truncate(time.Microsecond)
		if err := move(at); err != nil {
			t.Fatalf("move %d: %v", i, err)
		}
		if s2, st2 := clock(t, env, r.ID); !s2.Equal(at) || st2 != nil {
			t.Fatalf("move %d: since %v (want %v), stalled %v", i, s2, at, st2)
		}
	}
}

// QUEUED, REJECTED and a RELEASED request that holds its deploy never
// stall, however long they stand.
func TestStallPassSkipsTheStatesThatWait(t *testing.T) {
	env, s, gh := stallSetup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	env.Bus.Reset()
	for _, state := range []string{requests.Queued, requests.Rejected, requests.Released} {
		standIn(t, env, r.ID, state, 100*time.Hour)
		if _, err := env.Deps.DB.Exec(ctx, `update release_request set deploy_hold = $2 where id = $1`, r.ID, state == requests.Released); err != nil {
			t.Fatal(err)
		}
		if err := s.StallPass(ctx); err != nil {
			t.Fatal(err)
		}
		if _, stalled := clock(t, env, r.ID); stalled != nil || len(stalls(env)) != 0 {
			t.Fatalf("%s claimed: %v %v", state, stalled, env.Bus.Names())
		}
	}
}

// A RELEASED request without a deploy hold stalls, and its detail is its
// newest release's when the request has none.
func TestStallOfAReleaseCarriesTheReleaseDetail(t *testing.T) {
	env, s, gh := stallSetup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	q := store.Open(env.Deps.DB)
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: *r.MergedSha, Mode: requests.ModeReal, Stage: "DEPLOYING",
		Version: "1.2.3", Tag: "1.2.3", Plan: []byte(`{}`), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_release set deploy_detail = 'waiting for the deployment' where id = $1`, rel.ID); err != nil {
		t.Fatal(err)
	}
	standIn(t, env, r.ID, requests.Released, 2*time.Hour)
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set detail = null, deploy_hold = false where id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	env.Bus.Reset()
	if err := s.StallPass(ctx); err != nil {
		t.Fatal(err)
	}
	got := stalls(env)
	if len(got) != 1 || got[0].State != requests.Released || got[0].Detail == nil || *got[0].Detail != "waiting for the deployment" {
		t.Fatalf("%+v", got)
	}
}

// A zero threshold turns its states' check off.
func TestStallThresholdZeroTurnsItOff(t *testing.T) {
	env, s, gh := stallSetup(t)
	s.StallReady = 0
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	standIn(t, env, r.ID, requests.Ready, 100*time.Hour)
	env.Bus.Reset()
	if err := s.StallPass(ctx); err != nil || len(stalls(env)) != 0 {
		t.Fatalf("READY with its check off: %v %v", err, env.Bus.Names())
	}
	s.StallPending, s.StallReleased = 0, 0
	standIn(t, env, r.ID, requests.Folded, 100*time.Hour)
	if err := s.StallPass(ctx); err != nil || len(stalls(env)) != 0 {
		t.Fatalf("every check off: %v %v", err, env.Bus.Names())
	}
	s.StallPending = time.Hour
	if err := s.StallPass(ctx); err != nil || len(stalls(env)) != 1 {
		t.Fatalf("FOLDED with its check on: %v %v", err, env.Bus.Names())
	}
}
