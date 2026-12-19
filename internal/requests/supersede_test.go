package requests_test

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Opening a new active request on a repository whose earlier RELEASED request
// failed publish marks the red release OBSOLETE with supersededBy immediately
// (Java qits-1471), preserves the shared branch's delivery row under the
// successor, and lets the successor release without waiting for manual withdrawal.
func TestOpenSupersedesRedPublishFailedRelease(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	b := branch(gh, "epic/qits-2397")
	first := open(t, s, b).Request
	verdict(t, s, first, requests.VerdictGreen, "")
	evaluate(t, s, first)
	if got := get(t, s, first.ID); got.State != requests.Released || got.Release.Stage != requests.StagePublishing {
		t.Fatalf("first: %s %+v", got.State, got.Release)
	}
	s.Publish = publishing{state: requests.PhaseFailed, detail: "ci-slot check-tools.sh exited 1"}
	forceDue(t, s, first.ID)
	pass(t, s)
	red := get(t, s, first.ID)
	if red.State != requests.Released || text(red.Release.PublishState) != requests.PhaseFailed {
		t.Fatalf("first failed publish: %s %+v", red.State, red.Release)
	}
	if !strings.Contains(text(red.Queue.Reason), "publish failed") {
		t.Fatalf("queue reason should name publish failure: %q", text(red.Queue.Reason))
	}

	// Push a fix to the same branch and open a successor request.
	gh.Push(repo, b)
	env.Bus.Reset()
	second := open(t, s, b).Request
	if second.ID == first.ID {
		t.Fatalf("expected a new request, got %s", second.ID)
	}

	// The red earlier release is immediately OBSOLETE naming the successor.
	ob := get(t, s, first.ID)
	if ob.State != requests.Obsolete || text(ob.SupersededBy) != second.ID ||
		text(ob.SupersededByQualifiedID) != second.QualifiedID ||
		ob.Release.Stage != requests.StageSuperseded || ob.Queue.Group != queue.Finished ||
		ob.AttemptFinishedAt == nil || !strings.Contains(text(ob.Detail), second.QualifiedID) {
		t.Fatalf("first not obsolete: state=%s sup=%v/%v stage=%s group=%s fin=%v detail=%q",
			ob.State, ob.SupersededBy, ob.SupersededByQualifiedID, ob.Release.Stage, ob.Queue.Group, ob.AttemptFinishedAt, text(ob.Detail))
	}
	var obsoleteEvents []string
	for _, ev := range env.Bus.Of(events.NameStateChanged) {
		p := ev.Payload.(events.StateChanged)
		if p.ReleaseRequestID == first.ID {
			obsoleteEvents = append(obsoleteEvents, p.PreviousState+">"+p.State)
		}
	}
	if !slices.Equal(obsoleteEvents, []string{requests.Released + ">" + requests.Obsolete}) {
		t.Fatalf("obsolete events: %v", obsoleteEvents)
	}

	// Branch delivery for the shared branch belongs to the successor, not clobbered to WITHDRAWN.
	deliv, err := s.BranchDeliveries(ctx, b, repo, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(deliv.Deliveries) != 1 || text(deliv.Deliveries[0].RequestID) != second.ID || deliv.Deliveries[0].Step != requests.DeliveryJoined {
		t.Fatalf("shared branch delivery clobbered: %+v", deliv.Deliveries)
	}

	// The successor passes QA and releases without being blocked by the obsolete release.
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	verdict(t, s, second, requests.VerdictGreen, "")
	evaluate(t, s, second)
	if got := get(t, s, second.ID); got.State != requests.Finalized {
		t.Fatalf("second did not finalize: %s %q %+v", got.State, text(got.Detail), got.Release)
	}
}

// A RELEASED request whose deployment failed (either via DeploymentFailed event
// or via qits-deployments live status) is red: a successor supersedes it as
// OBSOLETE instead of waiting behind it.
func TestRedDeployFailedReleaseIsSuperseded(t *testing.T) {
	t.Run("recorded deploy failure", func(t *testing.T) {
		_, s, gh := releasing(t)
		gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
		first := toReady(t, s, gh)
		ver := *get(t, s, first.ID).Version
		deployed(t, s, requests.NameDeploymentFailed, map[string]any{
			"applicationName": "qits-ci", "version": ver, "status": "FAILED", "detail": "crashloop",
		})
		if got := get(t, s, first.ID); got.State != requests.Released || text(got.Release.DeployState) != requests.PhaseFailed ||
			!strings.Contains(text(got.Queue.Reason), "deploy failed") {
			t.Fatalf("first failed deploy: %s %q %+v", got.State, text(got.Queue.Reason), got.Release)
		}

		// Opening a successor immediately marks the deploy-failed release OBSOLETE.
		second := open(t, s, branch(gh, "ticket/qits-2")).Request
		if ob := get(t, s, first.ID); ob.State != requests.Obsolete || text(ob.SupersededBy) != second.ID ||
			text(ob.SupersededByQualifiedID) != second.QualifiedID || ob.Release.Stage != requests.StageSuperseded {
			t.Fatalf("first not obsolete: %s sup=%v/%v stage=%s", ob.State, ob.SupersededBy, ob.SupersededByQualifiedID, ob.Release.Stage)
		}
		verdict(t, s, second, requests.VerdictGreen, "")
		evaluate(t, s, second)
		if got := get(t, s, second.ID); got.State != requests.Released || got.Release.Stage != requests.StageDeploying {
			t.Fatalf("second did not release: %s %+v", got.State, got.Release)
		}
	})

	t.Run("live rolled-back deployment status", func(t *testing.T) {
		_, s, gh := releasing(t)
		gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
		first := toReady(t, s, gh)
		if got := get(t, s, first.ID); got.State != requests.Released || got.Release.Stage != requests.StageDeploying {
			t.Fatalf("first: %s %+v", got.State, got.Release)
		}
		// Second opens while first is still deploying -> first stays RELEASED.
		second := open(t, s, branch(gh, "ticket/qits-2")).Request
		if h := get(t, s, first.ID); h.State != requests.Released {
			t.Fatalf("in-flight release was prematurely ended: %s", h.State)
		}
		// qits-deployments now reports ROLLED_BACK before an event arrived here.
		rolledBack := "ROLLED_BACK"
		s.Deployments = &stubDeployments{rows: []requests.DeploymentRequestView{{ID: "dr-1", DeploymentStatus: &rolledBack}}}
		verdict(t, s, second, requests.VerdictGreen, "")
		evaluate(t, s, second)
		if got := get(t, s, second.ID); got.State != requests.Released || got.Release.Stage != requests.StageDeploying {
			t.Fatalf("second did not release past rolled-back first: %s %q %+v", got.State, text(got.Detail), got.Release)
		}
		if ob := get(t, s, first.ID); ob.State != requests.Obsolete || text(ob.SupersededBy) != second.ID ||
			ob.Release.Stage != requests.StageSuperseded {
			t.Fatalf("first not obsolete: %s sup=%v stage=%s", ob.State, ob.SupersededBy, ob.Release.Stage)
		}
	})
}
