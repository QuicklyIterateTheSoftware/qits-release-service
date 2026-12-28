package requests_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// deployed hands the deployment listener one verdict.
// and runs the release pass that acts on it.
func deployed(t *testing.T, s *requests.Service, name string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	// The eventstream hands a tx of its own database, where none of this
	// service's tables are: a tx that sees none stands for it.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "set local search_path to pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeploymentsListener().Handle(ctx, tx, eventstream.Frame{ID: "d1", Name: name, Payload: string(raw)}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
}

// A tag that deploys waits for qits-deployments' verdict on its application
// (deployments.yml's application:) at its version. A failed deployment
// keeps the request RELEASED and retryable; an active one, even after a
// failure, merges the tag into main and finalizes the request; nothing
// counts after it. A variant's verdict, another
// version and a payload that does not decode change nothing.
func TestTheDeploymentVerdictFinalizes(t *testing.T) {
	l := (&requests.Service{}).DeploymentsListener()
	if l.ConsumerID != "release-deployments" || !slices.Equal(l.Names, []string{"DeploymentActive", "DeploymentFailed", "DeploymentSkipped"}) {
		t.Fatalf("%+v", l)
	}
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.Version == nil {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	version := *got.Version
	if got.State != requests.Released || got.Release.Stage != requests.StageDeploying || !strings.Contains(text(got.Release.DeployDetail), "qits-ci "+version) {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version, "variant": "blue"})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": "1.1.1"})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "other", "version": version})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"version": version})
	if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d2", Name: requests.NameDeploymentActive, Payload: "{"}); err != nil {
		t.Fatal(err)
	}
	if got = get(t, s, v.ID); got.Release.Stage != requests.StageDeploying || got.Release.DeployState == nil || *got.Release.DeployState != requests.PhasePending {
		t.Fatalf("%+v", got.Release)
	}
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "ROLLED_BACK", "detail": "health check failed\nmore"})
	if got = get(t, s, v.ID); got.State != requests.Failed || !got.Retryable || got.AttemptFinishedAt == nil || got.Timing.ActiveStartedAt != nil || text(got.Release.DeployDetail) != "ROLLED_BACK: health check failed" {
		t.Fatalf("%s %v fin=%v live=%v %+v", got.State, got.Retryable, got.AttemptFinishedAt, got.Timing.ActiveStartedAt, got.Release)
	}
	// Java's rule (ReleaseFinalization.java:474-481): a failure counts
	// while nothing went live, so a second one replaces the first.
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED", "detail": "again"})
	if got = get(t, s, v.ID); got.State != requests.Failed || text(got.Release.DeployDetail) != "FAILED: again" {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	// Java's rule (ReleaseFinalization.java:378-393, qits-1690): a redeploy
	// that went live after a failure clears it, and the tag merges. Any
	// environment counts (ReleaseFinalization.java:205-208): the event's
	// environment is not read.
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version, "environmentName": "prod"})
	if got = get(t, s, v.ID); got.State != requests.Finalized || got.MergedToMainAt == nil {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	merges := len(gh.Merges())
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version})
	if got = get(t, s, v.ID); got.State != requests.Finalized || *got.Release.DeployState != requests.PhasePassed || len(gh.Merges()) != merges {
		t.Fatalf("a replayed verdict counted: %s %+v", got.State, got.Release)
	}
}

// Without application: in deployments.yml, the repository's name is it.
func TestTheApplicationIsTheRepositoryByDefault(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "host: ci\n")
	v := toReady(t, s, gh)
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci-service", "version": *get(t, s, v.ID).Version})
	if got := get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A person or an admin agent can withdraw a RELEASED request whose deployment has not gone
// live (e.g. a release whose deployment spec was rejected before a verdict
// could arrive), superseding its release row so a queued READY request
// proceeds. Other callers and already-finalized releases are refused.
func TestAnAdminCanWithdrawAStuckDeployingRelease(t *testing.T) {
	t.Run("a person", func(t *testing.T) {
		withdrawsAStuckRelease(t, requests.Caller{Principal: "alice", CredentialType: "cli", Roles: []string{"qits:admin"}})
	})
	t.Run("an admin agent", func(t *testing.T) { withdrawsAStuckRelease(t, fox) })
}

func withdrawsAStuckRelease(t *testing.T, admin requests.Caller) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	first := toReady(t, s, gh)
	if got := get(t, s, first.ID); got.State != requests.Released || got.Release.Stage != requests.StageDeploying {
		t.Fatalf("first: %s %+v", got.State, got.Release)
	}
	// A second request reaches READY while the first is still DEPLOYING and waits on it.
	second := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, second, requests.VerdictGreen, "")
	second = evaluate(t, s, second)
	if got := get(t, s, second.ID); got.State != requests.Ready || got.Release == nil || got.Release.Stage != requests.StagePlanned {
		t.Fatalf("second waiting: %s %+v", got.State, got.Release)
	}
	// No service, ordinary agent or desk withdraws a RELEASED request.
	for _, c := range []requests.Caller{system, hen, desk} {
		if _, err := s.Withdraw(ctx, repo, first.ID, "stuck", c); err == nil {
			t.Fatalf("%s withdrew a RELEASED request", c.Principal)
		}
	}
	// An admin can withdraw it, superseding the stuck release row and unblocking the second request.
	w, err := s.Withdraw(ctx, repo, first.ID, "", admin)
	if err != nil || text(w.Detail) != "Withdrawn by "+admin.Principal {
		t.Fatalf("the withdrawal: %v %s", err, text(w.Detail))
	}
	if w.State != requests.Withdrawn || w.Release == nil || w.Release.Stage != requests.StageSuperseded {
		t.Fatalf("withdrawn: %s %+v", w.State, w.Release)
	}
	forceDue(t, s, second.ID)
	pass(t, s)
	got := get(t, s, second.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StageDeploying || got.Version == nil {
		t.Fatalf("second after unblock: %s %+v", got.State, got.Release)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": *got.Version})
	if fin := get(t, s, second.ID); fin.State != requests.Finalized {
		t.Fatalf("second finalized: %s %+v", fin.State, fin.Release)
	}
	// A finalized release cannot be withdrawn even by an admin.
	if _, err := s.Withdraw(ctx, repo, second.ID, "too late", admin); err == nil {
		t.Fatalf("expected the withdraw of FINALIZED to fail")
	}
}

// A READY request held by an earlier in-flight RELEASED request of its
// repository says so in its detail, naming the holder (qits-3954), and a
// gate re-evaluation preserves that hold detail. A pass that changes nothing
// leaves the detail and updatedAt alone and announces nothing. Once the
// holder's publish fails, it is red: the waiting READY request releases past
// it and marks the red holder OBSOLETE naming the successor (Java qits-1471).
func TestAHeldReadyRequestNamesItsHolder(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	first := toReady(t, s, gh)
	held := get(t, s, first.ID)
	if held.State != requests.Released || held.Release.Stage != requests.StagePublishing || held.Version == nil {
		t.Fatalf("first: %s %+v", held.State, held.Release)
	}
	version := *held.Version
	second := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, second, requests.VerdictGreen, "")
	second = evaluate(t, s, second)
	want := "Waiting for ci-rr-1 (RELEASED " + version + ") to finish publishing before this request can release."
	got := get(t, s, second.ID)
	if got.State != requests.Ready || got.Release == nil || got.Release.Stage != requests.StagePlanned || text(got.Detail) != want {
		t.Fatalf("second held: %s %q %+v", got.State, text(got.Detail), got.Release)
	}
	if got.QueuedBehind != nil {
		t.Fatalf("queuedBehind is the fold queue's, not the release's: %v", *got.QueuedBehind)
	}

	// Re-evaluating gates on a held READY request must preserve its hold detail.
	second = evaluate(t, s, second)
	if got = get(t, s, second.ID); got.State != requests.Ready || text(got.Detail) != want {
		t.Fatalf("evaluate wiped hold detail: %s %q", got.State, text(got.Detail))
	}

	// Nothing changed: no write of the request, no state announced.
	announced := func() int { return len(env.Bus.Of(events.NameStateChanged)) + len(env.Bus.Of(events.NameChanged)) }
	changes := announced()
	forceDue(t, s, second.ID)
	pass(t, s)
	if again := get(t, s, second.ID); string(again.UpdatedAt) != string(got.UpdatedAt) || text(again.Detail) != want ||
		announced() != changes {
		t.Fatalf("a pass that changed nothing churned: %s -> %s", got.UpdatedAt, again.UpdatedAt)
	}

	// The holder's publish fails: it moves to FAILED (red), so the waiting READY
	// request releases past it, clears its hold detail, and marks the red holder OBSOLETE.
	s.Publish = publishing{state: requests.PhaseFailed, detail: "the jar's version is not the stamp"}
	forceDue(t, s, first.ID)
	pass(t, s)
	if h := get(t, s, first.ID); h.State != requests.Failed || text(h.Release.PublishState) != requests.PhaseFailed {
		t.Fatalf("first publish: %s %+v", h.State, h.Release)
	}
	s.Publish = nil
	forceDue(t, s, second.ID)
	pass(t, s)
	if got = get(t, s, second.ID); got.State != requests.Released || got.Detail != nil || got.Version == nil {
		t.Fatalf("second after holder failed publish: %s %q %+v", got.State, text(got.Detail), got.Release)
	}
	if ob := get(t, s, first.ID); ob.State != requests.Obsolete || ob.SupersededByQualifiedID != second.QualifiedID || ob.Release.Stage != requests.StageSuperseded ||
		ob.AttemptFinishedAt == nil {
		t.Fatalf("first not marked OBSOLETE: %s sup=%v stage=%s fin=%v detail=%q",
			ob.State, ob.SupersededByQualifiedID, ob.Release.Stage, ob.AttemptFinishedAt, text(ob.Detail))
	}
}

// skipped is DeploymentSkipped as qits-deployments sends it.
func skipped(version, detail string) map[string]any {
	return map[string]any{"applicationName": "qits-ci", "version": version, "variant": "", "deploymentId": "d-1",
		"commitSha": "c0", "environmentId": "e-1", "environmentName": "dev", "projectId": "p1", "runId": "run-1",
		"finishedAt": "2026-12-24T10:00:00Z", "detail": detail}
}

// heard hands the listener one verdict and runs no release pass.
func heard(t *testing.T, s *requests.Service, name string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d1", Name: name, Payload: string(raw)}); err != nil {
		t.Fatal(err)
	}
}

// deployment reads what the request says of its deployment: the stored
// state, the gate, the pipeline's gate and the DEPLOY phase, each with its
// detail.
func deployment(t *testing.T, v requests.View) (stored, gate, phase string) {
	t.Helper()
	g, p := qualityGateOf(v, requests.KindDeployment), phaseOf(t, v, requests.PhaseDeploy)
	if g == nil || p == nil || text(g.Detail) != text(v.Release.DeployDetail) || text(p.Detail) != text(v.Release.DeployDetail) {
		t.Fatalf("gate %+v, phase %+v, release %+v", g, p, v.Release)
	}
	return text(v.Release.DeployState), g.State, p.State
}

// A release that is skipped, since its application is retired and nobody
// asked for it (qits-5142), takes its tag to main and finalizes as a live
// one does, but reads as not deployed: in the deploy state, the gate and
// the DEPLOY phase, whatever qits-deployments answers live. A variant's skip
// is not read.
func TestASkippedDeploymentFinalizes(t *testing.T) {
	for _, c := range []struct{ detail, want string }{
		{"the application qits-ci is retired, and nobody asked for this release\nmore", "Not deployed: the application qits-ci is retired, and nobody asked for this release"},
		{" \n", "Not deployed: qits-deployments skipped qits-ci VERSION and gave no reason."},
	} {
		_, s, gh := releasing(t)
		gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
		v := toReady(t, s, gh)
		version := *get(t, s, v.ID).Version
		variant := skipped(version, c.detail)
		variant["variant"] = "blue"
		deployed(t, s, requests.NameDeploymentSkipped, variant)
		if got := get(t, s, v.ID); got.State != requests.Released || text(got.Release.DeployState) != requests.PhasePending {
			t.Fatalf("a variant's skip counted: %s %+v", got.State, got.Release)
		}
		deployed(t, s, requests.NameDeploymentSkipped, skipped(version, c.detail))
		active := "ACTIVE"
		s.Deployments = &stubDeployments{rows: []requests.DeploymentRequestView{{ID: "dr-1", DeploymentStatus: &active}}}
		got := get(t, s, v.ID)
		if got.State != requests.Finalized || got.MergedToMainAt == nil || got.Release.Stage != requests.StageFinalized {
			t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
		}
		if want := strings.ReplaceAll(c.want, "VERSION", version); text(got.Release.DeployDetail) != want {
			t.Fatalf("%q, want %q", text(got.Release.DeployDetail), want)
		}
		if stored, gate, phase := deployment(t, got); stored != requests.PhaseSkipped || gate != requests.GateSkipped || phase != requests.PipelineSkipped {
			t.Fatalf("stored %s, gate %s, phase %s", stored, gate, phase)
		}
		if p := phaseOf(t, got, requests.PhaseDeploy); p.FinishedAt == nil {
			t.Fatalf("%+v", p)
		}
		merges := gh.Merges()
		if m := merges[len(merges)-1].Message; m != "Release "+version+" is not deployed; finalizing refs/heads/main" {
			t.Fatal(m)
		}
	}
}

// An ordinary live verdict reads as it did before there were skips.
func TestALiveDeploymentReadsAsBefore(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	version := *get(t, s, v.ID).Version
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	got := get(t, s, v.ID)
	if stored, gate, phase := deployment(t, got); got.State != requests.Finalized || stored != requests.PhasePassed ||
		gate != requests.GatePassed || phase != requests.PipelineSuccess ||
		text(got.Release.DeployDetail) != "Deployed: qits-ci "+version+" is active." {
		t.Fatalf("%s: stored %s, gate %s, phase %s, %+v", got.State, stored, gate, phase, got.Release)
	}
	merges := gh.Merges()
	if m := merges[len(merges)-1].Message; m != "Release "+version+" is deployed; finalizing refs/heads/main" {
		t.Fatal(m)
	}
}

// A skip is the last word, as a live verdict is: before the release pass
// acts on it, nothing overwrites it, a person cannot withdraw the request, a
// DEPLOY rerun changes nothing, and a successor does not count it as failed,
// whatever qits-deployments answers live. It also clears an earlier failure.
func TestASkipSettlesTheDeployment(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	version := *get(t, s, v.ID).Version
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED", "detail": "crashloop"})
	if got := get(t, s, v.ID); got.State != requests.Failed {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	heard(t, s, requests.NameDeploymentSkipped, skipped(version, "retired"))
	heard(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	heard(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED"})
	person := requests.Caller{Principal: "alice", CredentialType: "cli", Roles: []string{"qits:admin"}}
	_, err := s.Withdraw(ctx, repo, v.ID, "x", person)
	refusal(t, err, http.StatusConflict, "past its deployment")
	if _, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, v.ID); got.Release.Stage != requests.StageDeploying || text(got.Release.DeployState) != requests.PhaseSkipped ||
		text(got.Release.DeployDetail) != "Not deployed: retired" {
		t.Fatalf("%+v", got.Release)
	}
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Finalized || got.Retryable || text(got.Release.DeployState) != requests.PhaseSkipped {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}

	next := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, next, requests.VerdictGreen, "")
	evaluate(t, s, next)
	heard(t, s, requests.NameDeploymentSkipped, skipped(*get(t, s, next.ID).Version, "retired"))
	rolledBack := "ROLLED_BACK"
	s.Deployments = &stubDeployments{rows: []requests.DeploymentRequestView{{ID: "dr-1", DeploymentStatus: &rolledBack}}}
	open(t, s, branch(gh, "ticket/qits-3"))
	if got := get(t, s, next.ID); got.State != requests.Released {
		t.Fatalf("a skipped release was taken for a failed one: %s %s", got.State, text(got.Detail))
	}
}

// A tagged release whose publish phase hangs is ended by an admin's withdraw,
// as the warning of a container that is left says (qits-5338), and by no one
// else's.
func TestPersonCanWithdrawAPublishingRelease(t *testing.T) {
	_, s, gh := releasing(t)
	v := toReady(t, s, gh)
	if _, err := s.DB.Exec(ctx, "update release_release set stage = $1, publish_state = $2 where request_id = $3", requests.StagePublishing, requests.PhasePending, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_request set state = $1 where id = $2", requests.Released, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system); err == nil {
		t.Fatal("no admin withdrew a tagged release")
	}
	w, err := s.Withdraw(ctx, repo, "ci-rr-1", "", requests.Caller{Principal: "alice", CredentialType: "cli", Roles: []string{"qits:admin"}})
	if err != nil || w.State != requests.Withdrawn || w.Release == nil || w.Release.Stage != requests.StageSuperseded {
		t.Fatalf("%v %+v", err, w)
	}
}
