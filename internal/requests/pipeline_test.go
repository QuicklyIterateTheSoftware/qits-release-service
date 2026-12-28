package requests_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

type stubDeployments struct {
	calls int
	rows  []requests.DeploymentRequestView
	err   error
}

func (d *stubDeployments) ForRelease(_ context.Context, _, _ string) ([]requests.DeploymentRequestView, error) {
	d.calls++
	return d.rows, d.err
}

type blockingPublish struct {
	state, detail string
}

func (p blockingPublish) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (requests.PublishOutcome, error) {
	return requests.PublishOutcome{State: p.state, Detail: p.detail}, nil
}

func phaseOf(t *testing.T, v requests.View, name string) *requests.PhaseView {
	t.Helper()
	if v.Pipeline == nil {
		return nil
	}
	for i := range v.Pipeline.Phases {
		if v.Pipeline.Phases[i].Phase == name {
			return &v.Pipeline.Phases[i]
		}
	}
	return nil
}

func qualityGateOf(v requests.View, kind string) *requests.QualityGateView {
	for i := range v.QualityGates {
		if v.QualityGates[i].Kind == kind {
			return &v.QualityGates[i]
		}
	}
	return nil
}

// Default listings include RELEASED requests (still in flight) and the last
// RecentFinalizedLimit FINALIZED requests, while write paths still keep
// RELEASED out of OpenStates.
func TestListingIncludesReleasedAndRecentFinalized(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "archetype: oci\nartifacts:\n  - { type: docker, name: qits/app }\n")

	// Seed 12 FINALIZED requests (newest updated_at = #12).
	q := store.Open(env.Deps.DB)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("fin-%02d", i)
		qid := fmt.Sprintf("ci-rr-%d", i)
		ts := base.Add(time.Duration(i) * time.Minute)
		_, err := env.Deps.DB.Exec(ctx, `
			insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id, main_branch, fold_branch, state, created_at, updated_at)
			values ($1, 'p1', 'qits', $2, 'qits-ci-service', 'ci', $3, $4, 'main', $5, 'FINALIZED', $6, $6)`,
			id, repo, i, qid, "rel/"+qid+"/fold", ts)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Advance repo counter past seeded numbers so new requests get #13+.
	if err := q.EnsureCounter(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update repository_counter set last_number = 12 where repo_id = $1`, repo); err != nil {
		t.Fatal(err)
	}

	// Open a request, pass gates, and drive it into RELEASED (publishing pending).
	s.Publish = blockingPublish{state: requests.PhasePending, detail: "Publishing image."}
	r := toReady(t, s, gh)
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
	r = get(t, s, r.ID)
	if r.State != requests.Released {
		t.Fatalf("expected RELEASED, got %s", r.State)
	}

	// Default project list and repo list must include the RELEASED request plus
	// the 10 newest FINALIZED requests (11 total).
	proj, err := s.ListProject(ctx, "p1", requests.ProjectList{State: ""})
	if err != nil {
		t.Fatal(err)
	}
	repoList, err := s.List(ctx, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(proj) != 1+requests.RecentFinalizedLimit {
		t.Fatalf("ListProject default: got %d, want %d", len(proj), 1+requests.RecentFinalizedLimit)
	}
	if len(repoList) != 1+requests.RecentFinalizedLimit {
		t.Fatalf("List default: got %d, want %d", len(repoList), 1+requests.RecentFinalizedLimit)
	}
	foundReleased, foundOldestFin := false, false
	for _, row := range proj {
		if row.ID == r.ID {
			foundReleased = true
		}
		if row.ID == "fin-01" || row.ID == "fin-02" {
			foundOldestFin = true
		}
	}
	if !foundReleased {
		t.Fatal("RELEASED request missing from default ListProject")
	}
	if foundOldestFin {
		t.Fatal("oldest finalized requests beyond RecentFinalizedLimit should be excluded")
	}

	// Write path still treats RELEASED as unreleased-closed: opening a new
	// branch opens a fresh request rather than converging onto the RELEASED one.
	next := open(t, s, branch(gh, "ticket/qits-2")).Request
	if next.ID == r.ID {
		t.Fatal("new branch converged onto a RELEASED request")
	}
}

// QA is SKIPPED when the fold's recorded steps have no build step, and SUCCESS
// when build steps ran and passed.
func TestQAPhaseSkippedWithoutBuildSteps(t *testing.T) {
	env, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	q := store.Open(env.Deps.DB)
	w, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{
		RequestID: v.ID, Kind: "FOLD", Name: v.BackingBranch, Path: "fold", Branch: v.BackingBranch, UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertStepRun(ctx, store.InsertStepRunParams{
		RequestID: v.ID, WorktreeID: w.ID, Generation: 1, Position: 0, Phase: "checkout", Step: "checkout",
		Owner: "fold", Sha: *v.MergedSha, Digest: "d1", State: "SUCCEEDED", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)

	qa := phaseOf(t, v, requests.PhaseQA)
	if qa == nil || qa.State != requests.PipelineSkipped {
		t.Fatalf("expected QA SKIPPED with only checkout step, got %+v", qa)
	}

	// Adding a build step turns QA into SUCCESS.
	if _, err := q.InsertStepRun(ctx, store.InsertStepRunParams{
		RequestID: v.ID, WorktreeID: w.ID, Generation: 1, Position: 1, Phase: "build", Step: "build image",
		Owner: "fold", Sha: *v.MergedSha, Digest: "d2", State: "SUCCEEDED", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	v = get(t, s, v.ID)
	qa = phaseOf(t, v, requests.PhaseQA)
	if qa == nil || qa.State != requests.PipelineSuccess {
		t.Fatalf("expected QA SUCCESS once build step exists, got %+v", qa)
	}
}

// Publish and deploy phases + gates are populated on released/finalized
// requests, and single-request reads attach the deployment request id from
// qits-deployments while list reads make no deployment HTTP calls.
func TestPipelinePublishAndDeployLink(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "archetype: oci\nartifacts:\n  - { type: docker, name: qits/app }\n")
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-app\n")
	s.Publish = blockingPublish{state: requests.PhasePassed, detail: "Published qits/app."}

	depID := "00000000-0000-4000-8000-000000000099"
	active := "ACTIVE"
	decommissioned := "DECOMMISSIONED"
	startedAt := "2026-12-13T06:35:00Z"
	deps := &stubDeployments{
		rows: []requests.DeploymentRequestView{{
			ID:               depID,
			DeploymentStatus: &active,
			CreatedAt:        &startedAt,
		}},
	}
	s.Deployments = deps

	r := toReady(t, s, gh)
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
	// Request is RELEASED and waiting in DEPLOYING.
	deps.calls = 0
	r = get(t, s, r.ID)
	if r.State != requests.Released {
		t.Fatalf("expected RELEASED, got %s", r.State)
	}
	pub := phaseOf(t, r, requests.PhasePublish)
	if pub == nil || pub.State != requests.PipelineSuccess {
		t.Fatalf("expected PUBLISH SUCCESS, got %+v", pub)
	}
	if g := qualityGateOf(r, requests.KindPublish); g == nil || g.State != requests.GatePassed {
		t.Fatalf("expected publish gate PASSED, got %+v", g)
	}
	dep := phaseOf(t, r, requests.PhaseDeploy)
	if dep == nil || dep.RunID == nil || *dep.RunID != depID || dep.State != requests.PipelineSuccess {
		t.Fatalf("expected DEPLOY phase linked to %s, got %+v", depID, dep)
	}
	if deps.calls != 1 {
		t.Fatalf("expected 1 deployments call on Get, got %d", deps.calls)
	}

	// List read must NOT call qits-deployments, yet still reports the DEPLOY phase and gate.
	list, err := s.ListProject(ctx, "p1", requests.ProjectList{State: ""})
	if err != nil || len(list) != 1 {
		t.Fatalf("ListProject: %v %d", err, len(list))
	}
	if deps.calls != 1 {
		t.Fatalf("ListProject must not call qits-deployments, calls=%d", deps.calls)
	}
	if p := phaseOf(t, list[0], requests.PhaseDeploy); p == nil || p.State != requests.PipelineRunning || p.RunID != nil {
		t.Fatalf("expected DEPLOY RUNNING with no runId on list read, got %+v", p)
	}
	if g := qualityGateOf(list[0], requests.KindDeployment); g == nil || g.State != requests.GatePending {
		t.Fatalf("expected deployment gate PENDING, got %+v", g)
	}

	// DeploymentActive finalizes the request; a later DECOMMISSIONED deployment
	// still renders SUCCESS ("replaced by a later deployment") with the link.
	if err := s.DeploymentVerdict(ctx, store.Open(s.DB), "qits-app", *r.Version, requests.PhasePassed, "Deployed: qits-app is active."); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
	deps.rows[0].DeploymentStatus = &decommissioned
	finalized := get(t, s, r.ID)
	if finalized.State != requests.Finalized {
		t.Fatalf("expected FINALIZED, got %s", finalized.State)
	}
	dep = phaseOf(t, finalized, requests.PhaseDeploy)
	if dep == nil || dep.State != requests.PipelineSuccess || dep.RunID == nil || *dep.RunID != depID || dep.Detail == nil || *dep.Detail != "replaced by a later deployment" {
		t.Fatalf("expected replaced-deployment SUCCESS with link, got %+v", dep)
	}
}

// qits-5550: the DEPLOY phase of a version that qits-deployments refused is
// FAILED with the reason, also with a deploy hold, and names the request.
func TestTheDeployPhaseOfARefusedVersionIsFailed(t *testing.T) {
	for name, hold := range map[string]bool{"without a deploy hold": false, "with a deploy hold": true} {
		t.Run(name, func(t *testing.T) {
			_, s, gh := releasing(t)
			gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
			v := toReady(t, s, gh)
			row := refusedRow(t, hold, 0)
			s.Deployments = &stubDeployments{rows: []requests.DeploymentRequestView{row}}
			verdict := ended(get(t, s, v.ID), "DECLARATION_REFUSED", 0)
			verdict["detail"] = refusedWhy
			deployed(t, s, requests.NameDeploymentFailed, verdict)
			got := get(t, s, v.ID)
			p := phaseOf(t, got, requests.PhaseDeploy)
			if got.State != requests.Failed || p.State != requests.PipelineFailed || text(p.Detail) != "DECLARATION_REFUSED: "+refusedWhy ||
				text(p.RunID) != row.ID || string(p.StartedAt) != `"`+*row.CreatedAt+`"` {
				t.Fatalf("%s %q %s %s", p.State, text(p.Detail), text(p.RunID), p.StartedAt)
			}
		})
	}
}

// A declined request is settled and UNMET as a refused one is, but the decline
// itself is the answer, also before its verdict is heard here.
func TestTheDeployPhaseOfADeclinedVersionIsFailedAtOnce(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	row := goldenRow(t, "a-deployment-request-held-for-decline/declineDeploymentRequest", 0)
	s.Deployments = &stubDeployments{rows: []requests.DeploymentRequestView{row}}
	got := get(t, s, v.ID)
	if p := phaseOf(t, got, requests.PhaseDeploy); text(got.Release.DeployState) == requests.PhaseFailed || p.State != requests.PipelineFailed ||
		text(p.Detail) != text(row.GateDetail) || text(p.RunID) != row.ID {
		t.Fatalf("%s %q %s", p.State, text(p.Detail), text(p.RunID))
	}
}
