package requests_test

import (
	"testing"
	"time"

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
	merged, err := time.Parse(time.RFC3339Nano, *v.MergedToMainAt)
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
	list, err := s.ListProject(ctx, v.ProjectID, "all")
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
