package requests_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A request carries its release time once main took it, measured from its
// latest trigger (qits-3996): its newest fold that landed, or its newest
// rerun, which a DEPLOY rerun records.
func TestTheReleaseTimeStartsAtTheLatestTrigger(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if v.ReleaseSeconds != nil {
		t.Fatalf("an open request has a release time: %d", *v.ReleaseSeconds)
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.ReleaseSeconds != nil {
		t.Fatalf("a request main has not taken has a release time: %d", *v.ReleaseSeconds)
	}
	version := *get(t, s, v.ID).Version
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED"})
	if _, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller); err != nil {
		t.Fatal(err)
	}
	reruns, err := store.New(s.DB).RerunsOf(ctx, []string{v.ID})
	if err != nil || len(reruns) != 1 {
		t.Fatalf("the rerun is not recorded: %v %v", reruns, err)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	v = get(t, s, v.ID)
	if v.State != requests.Finalized || v.ReleaseSeconds == nil {
		t.Fatalf("%s %v", v.State, v.ReleaseSeconds)
	}
	merged, err := time.Parse(time.RFC3339Nano, written(v.MergedToMainAt))
	if err != nil {
		t.Fatal(err)
	}
	// Two hours since it opened, one since its fold, ten minutes since the
	// rerun: ten minutes count.
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`update release_request set attempt_started_at = $2 where id = $1`, v.ID, merged.Add(-2*time.Hour))
	exec(`update release_request_fold set started_at = $2 where request_id = $1`, v.ID, merged.Add(-time.Hour))
	exec(`update release_rerun set at = $2 where request_id = $1`, v.ID, merged.Add(-10*time.Minute))
	if got := get(t, s, v.ID).ReleaseSeconds; got == nil || *got != 600 {
		t.Fatalf("%v, want 600", got)
	}
	// Without the rerun, from the fold.
	exec(`delete from release_rerun where request_id = $1`, v.ID)
	if got := get(t, s, v.ID).ReleaseSeconds; got == nil || *got != 3600 {
		t.Fatalf("%v, want 3600", got)
	}
	// The list answers it too.
	list, err := s.ListProject(ctx, v.ProjectID, requests.ProjectList{State: "all"})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range list {
		if l.ID == v.ID && (l.ReleaseSeconds == nil || *l.ReleaseSeconds != 3600) {
			t.Fatalf("listed: %v", l.ReleaseSeconds)
		}
	}
	// An unprovisioned volume queue wait (step_run_id null, qits-4151) is
	// subtracted from the release time just like a step queue wait.
	q := store.New(s.DB)
	if err := q.OpenVolumeQueueWait(ctx, store.OpenVolumeQueueWaitParams{RequestID: v.ID, StartedAt: merged.Add(-45 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := q.CloseVolumeQueueWait(ctx, store.CloseVolumeQueueWaitParams{RequestID: v.ID, At: merged.Add(-25 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, v.ID).ReleaseSeconds; got == nil || *got != 2400 {
		t.Fatalf("with 20m volume queue wait: %v, want 2400", got)
	}
}

// Historical p95 release duration per repository and live in-progress timing
// (qits-4160).
func TestHistoricalP95AndLiveTiming(t *testing.T) {
	env, s, _ := setup(t)
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	insertFinalized := func(id, repoID string, n int, startOffset, dur time.Duration, queueWait time.Duration) {
		t.Helper()
		fold := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		start := base.Add(startOffset)
		merged := start.Add(dur)
		qid := repoID + "-rr-" + id
		exec(`insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
			main_branch, fold_branch, state, merged_sha, version, created_at, updated_at, attempt_started_at)
			values ($1, 'p1', 'p1', $2, $2, 'x', $3, $4, 'main', $5, 'FINALIZED', $6, $7, $8, $9, $8)`,
			id, repoID, n, qid, "rel/"+qid+"/fold", fold, "2026.1210."+id, start, merged)
		exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, merged_at, created_at, updated_at)
			values ($1, $2, $3, $4, $5, $5, '{}', $6, $7, $6)`,
			id, fold, requests.ModeReal, requests.StageFinalized, "2026.1210."+id, merged, start)
		if queueWait > 0 {
			exec(`insert into release_queue_wait (request_id, step_run_id, started_at, ended_at) values ($1, null, $2, $3)`,
				id, start.Add(10*time.Second), start.Add(10*time.Second+queueWait))
		}
	}
	// Two finalized releases for repo-a: 100s active (160s wall - 60s queue wait) and 200s active.
	// Continuous p95 of [100, 200] = 100 + 0.95*(200-100) = 195s.
	insertFinalized("1", "repo-a", 1, 0, 160*time.Second, 60*time.Second)
	insertFinalized("2", "repo-a", 2, 10*time.Minute, 200*time.Second, 0)
	// Another repository's finalized release must not affect repo-a's p95.
	insertFinalized("3", "repo-b", 1, 0, 900*time.Second, 0)

	// Open FOLDED request for repo-a, started at base+20m, with a completed step and an active step.
	openStart := base.Add(20 * time.Minute)
	fold := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	exec(`insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
		main_branch, fold_branch, state, merged_sha, created_at, updated_at, attempt_started_at)
		values ('open-a', 'p1', 'p1', 'repo-a', 'repo-a', 'x', 3, 'repo-a-rr-3', 'main', 'rel/repo-a-rr-3/fold', 'FOLDED', $1, $2, $2, $2)`,
		fold, openStart)
	exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state, updated_at)
		values (901, 'open-a', 'FOLD', 'rel/repo-a-rr-3/fold', 'fold', 'rel/repo-a-rr-3/fold', $1, 1, 1, $1, 'READY', $2)`,
		fold, openStart)
	exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, granted_at, started_at, finished_at, created_at, updated_at)
		values
		(910, 'open-a', 901, 1, 1, 'checkout', 'checkout', 'archetype', $1, 'd1', 'SUCCEEDED', $2, $2, $3, $2, $3),
		(911, 'open-a', 901, 1, 2, 'build', 'test', 'archetype', $1, 'd2', 'RUNNING', $4, $4, null, $4, $4)`,
		fold, openStart.Add(5*time.Second), openStart.Add(25*time.Second), openStart.Add(55*time.Second))
	// 30s queue wait between step 910 (ended +25s) and step 911 (started +55s).
	exec(`insert into release_queue_wait (request_id, step_run_id, started_at, ended_at) values ('open-a', 911, $1, $2)`,
		openStart.Add(25*time.Second), openStart.Add(55*time.Second))

	last, err := s.LastReleases(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	byRepo := map[string]requests.View{}
	for _, v := range last {
		byRepo[v.RepoID] = v
	}
	gotA := byRepo["repo-a"]
	if gotA.ID != "open-a" {
		t.Fatalf("repo-a last release=%s, want open-a", gotA.ID)
	}
	if gotA.ReleaseSeconds != nil {
		t.Fatalf("open releaseSeconds=%d, want nil", *gotA.ReleaseSeconds)
	}
	if gotA.P95ReleaseSeconds == nil || *gotA.P95ReleaseSeconds != 195 {
		t.Fatalf("repo-a p95=%v, want 195", gotA.P95ReleaseSeconds)
	}
	if gotA.Timing.ElapsedSeconds == nil || *gotA.Timing.ElapsedSeconds != 25 {
		t.Fatalf("open-a elapsedSeconds=%v, want 25", gotA.Timing.ElapsedSeconds)
	}
	wantActive := openStart.Add(55 * time.Second).Format(time.RFC3339Nano)
	if gotA.Timing.ActiveStartedAt == nil || written(gotA.Timing.ActiveStartedAt) != wantActive {
		t.Fatalf("open-a activeStartedAt=%v, want %s", gotA.Timing.ActiveStartedAt, wantActive)
	}
	if len(gotA.Timing.Steps) != 2 {
		t.Fatalf("open-a steps=%+v, want 2", gotA.Timing.Steps)
	}
	if gotA.Timing.Steps[0].DurationSeconds == nil || *gotA.Timing.Steps[0].DurationSeconds != 20 || gotA.Timing.Steps[0].StartedAt != nil {
		t.Fatalf("step 0=%+v", gotA.Timing.Steps[0])
	}
	if gotA.Timing.Steps[1].DurationSeconds != nil || gotA.Timing.Steps[1].StartedAt == nil || written(gotA.Timing.Steps[1].StartedAt) != wantActive {
		t.Fatalf("step 1=%+v", gotA.Timing.Steps[1])
	}

	gotB := byRepo["repo-b"]
	if gotB.P95ReleaseSeconds == nil || *gotB.P95ReleaseSeconds != 900 {
		t.Fatalf("repo-b p95=%v, want 900", gotB.P95ReleaseSeconds)
	}
	if gotB.Timing.ElapsedSeconds != nil || gotB.Timing.ActiveStartedAt != nil || len(gotB.Timing.Steps) != 0 {
		t.Fatalf("finalized repo-b timing=%+v, want empty", gotB.Timing)
	}

	// An open unprovisioned volume queue wait (with no busy step) pauses live timing.
	exec(`update release_step_run set state = 'SUCCEEDED', finished_at = $1 where id = 911`, openStart.Add(85*time.Second))
	q := store.New(env.Deps.DB)
	if err := q.OpenVolumeQueueWait(ctx, store.OpenVolumeQueueWaitParams{RequestID: "open-a", StartedAt: openStart.Add(85 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	pausedA, err := s.Get(ctx, "repo-a", "open-a")
	if err != nil {
		t.Fatal(err)
	}
	if pausedA.Timing.ElapsedSeconds == nil || *pausedA.Timing.ElapsedSeconds != 55 {
		t.Fatalf("paused elapsed=%v, want 55 (25s + 30s)", pausedA.Timing.ElapsedSeconds)
	}
	if pausedA.Timing.ActiveStartedAt != nil {
		t.Fatalf("paused activeStartedAt=%v, want nil", pausedA.Timing.ActiveStartedAt)
	}

	// Faulty historical releases marked timing_valid = false are excluded from
	// both p95ReleaseSeconds and releaseSeconds.
	exec(`update release_request set timing_valid = false where id = '2'`)
	afterInvalid, err := s.Get(ctx, "repo-a", "open-a")
	if err != nil {
		t.Fatal(err)
	}
	if afterInvalid.P95ReleaseSeconds == nil || *afterInvalid.P95ReleaseSeconds != 100 {
		t.Fatalf("p95 after excluding id=2: %v, want 100", afterInvalid.P95ReleaseSeconds)
	}
	invalidRow, err := s.Get(ctx, "repo-a", "2")
	if err != nil {
		t.Fatal(err)
	}
	if invalidRow.ReleaseSeconds != nil {
		t.Fatalf("invalid row releaseSeconds=%d, want nil", *invalidRow.ReleaseSeconds)
	}
}

// written is an instant of an answer without its quotes.
func written(at apigen.Instant) string { return strings.Trim(string(at), `"`) }
