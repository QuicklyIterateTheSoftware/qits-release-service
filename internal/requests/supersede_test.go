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
	if red.State != requests.Failed || red.Version == nil || red.AttemptFinishedAt == nil ||
		red.Timing.ActiveStartedAt != nil || text(red.Release.PublishState) != requests.PhaseFailed {
		t.Fatalf("first failed publish: %s ver=%v fin=%v live=%v %+v", red.State, red.Version, red.AttemptFinishedAt, red.Timing.ActiveStartedAt, red.Release)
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
	if !slices.Equal(obsoleteEvents, []string{requests.Failed + ">" + requests.Obsolete}) {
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
		if got := get(t, s, first.ID); got.State != requests.Failed || got.Version == nil ||
			got.AttemptFinishedAt == nil || got.Timing.ActiveStartedAt != nil ||
			text(got.Release.DeployState) != requests.PhaseFailed ||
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

// When a red RELEASED request is superseded at Open by a new request for a
// different branch, the superseded request's non-main branches and participants
// are carried onto the successor, their branch_delivery rows move onto the
// successor, and finalization of the successor ships and deletes both branches.
func TestSupersededRedReleaseCarriesBranchesAndParticipants(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	alice := requests.Caller{Principal: "alice", Roles: []string{"qits:system"}}
	bob := requests.Caller{Principal: "bob", Roles: []string{"qits:system"}}

	branchA := branch(gh, "ticket/qits-10")
	firstAsked, err := s.Open(ctx, repo, branchA, "", alice)
	if err != nil {
		t.Fatal(err)
	}
	first := firstAsked.Request
	verdict(t, s, first, requests.VerdictGreen, "")
	evaluate(t, s, first)
	s.Publish = publishing{state: requests.PhaseFailed, detail: "publish failed"}
	forceDue(t, s, first.ID)
	pass(t, s)

	branchB := branch(gh, "ticket/qits-20")
	secondAsked, err := s.Open(ctx, repo, branchB, "", bob)
	if err != nil {
		t.Fatal(err)
	}
	second := secondAsked.Request

	var names []string
	for _, src := range second.Sources {
		if src.Kind == "BRANCH" {
			names = append(names, src.Name)
		}
	}
	if !slices.Contains(names, branchA) || !slices.Contains(names, branchB) {
		t.Fatalf("successor missing carried branch: sources=%v", names)
	}
	if !slices.Contains(second.Participants, "alice") || !slices.Contains(second.Participants, "bob") {
		t.Fatalf("successor missing carried participant: participants=%v", second.Participants)
	}
	delivA, err := s.BranchDeliveries(ctx, branchA, repo, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(delivA.Deliveries) != 1 || text(delivA.Deliveries[0].RequestID) != second.ID || delivA.Deliveries[0].Step != requests.DeliveryMoved {
		t.Fatalf("carried branch delivery not moved to successor: %+v", delivA.Deliveries)
	}

	// Finalizing the successor delivers both branches as LIVE and deletes both.
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	verdict(t, s, second, requests.VerdictGreen, "")
	evaluate(t, s, second)
	if got := get(t, s, second.ID); got.State != requests.Finalized {
		t.Fatalf("second did not finalize: %s %q", got.State, text(got.Detail))
	}
	for _, b := range []string{branchA, branchB} {
		d, err := s.BranchDeliveries(ctx, b, repo, "p1")
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Deliveries) != 1 || d.Deliveries[0].Step != requests.DeliveryLive || text(d.Deliveries[0].RequestID) != second.ID {
			t.Fatalf("branch %s not LIVE on successor: %+v", b, d.Deliveries)
		}
		if gh.Head(repo, b) != "" {
			t.Fatalf("consumed branch %s was not deleted after successor finalized", b)
		}
	}
}

// An unfinalized in-flight RELEASED request's tag is folded into following open
// requests as an implicit RELEASED_TAG source and exposed in View.Sources; if
// that in-flight release later fails publish and the successor releases past it,
// its branches and participants are carried onto the successor as well.
func TestInFlightReleasedTagIsImplicitSource(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	alice := requests.Caller{Principal: "alice", Roles: []string{"qits:system"}}
	bob := requests.Caller{Principal: "bob", Roles: []string{"qits:system"}}

	branchA := branch(gh, "ticket/qits-30")
	firstAsked, err := s.Open(ctx, repo, branchA, "", alice)
	if err != nil {
		t.Fatal(err)
	}
	first := firstAsked.Request
	verdict(t, s, first, requests.VerdictGreen, "")
	evaluate(t, s, first)
	held := get(t, s, first.ID)
	if held.State != requests.Released || held.Version == nil {
		t.Fatalf("first: %s %+v", held.State, held.Release)
	}
	tagRef := "refs/tags/" + *held.Version

	// Open second while first is still publishing: first's tag is an implicit
	// RELEASED_TAG source in second's fold and View.Sources.
	branchB := branch(gh, "ticket/qits-40")
	secondAsked, err := s.Open(ctx, repo, branchB, "", bob)
	if err != nil {
		t.Fatal(err)
	}
	second := secondAsked.Request

	foundImplicit := false
	for _, src := range second.Sources {
		if src.Kind == "RELEASED_TAG" && src.Implicit && src.Name == *held.Version && src.Ref == tagRef {
			foundImplicit = true
		}
	}
	if !foundImplicit {
		t.Fatalf("expected implicit RELEASED_TAG %s in second.Sources: %+v", *held.Version, second.Sources)
	}
	merges := gh.Merges()
	lastMerge := merges[len(merges)-1]
	if !slices.Contains(lastMerge.Sources, tagRef) {
		t.Fatalf("fold merge did not include implicit tag %s: %v", tagRef, lastMerge.Sources)
	}

	// First fails publish -> second releases past it and carries branchA + alice.
	verdict(t, s, second, requests.VerdictGreen, "")
	evaluate(t, s, second)
	s.Publish = publishing{state: requests.PhaseFailed, detail: "publish failed"}
	forceDue(t, s, first.ID)
	pass(t, s)
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	forceDue(t, s, second.ID)
	pass(t, s)

	got := get(t, s, second.ID)
	if got.State != requests.Finalized {
		t.Fatalf("second did not finalize: %s %q", got.State, text(got.Detail))
	}
	if !slices.Contains(got.Participants, "alice") || !slices.Contains(got.Participants, "bob") {
		t.Fatalf("second missing carried participant after release-time supersede: %v", got.Participants)
	}
	for _, b := range []string{branchA, branchB} {
		d, err := s.BranchDeliveries(ctx, b, repo, "p1")
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Deliveries) != 1 || d.Deliveries[0].Step != requests.DeliveryLive || text(d.Deliveries[0].RequestID) != second.ID {
			t.Fatalf("branch %s not LIVE on successor: %+v", b, d.Deliveries)
		}
	}
}

// A post-tag FAILED request (state == FAILED, version != nil) is not open for
// gathering branches, moving sources, setting deploy holds, or refolding on
// pushes — but it can be rerun back to RELEASED (and finalize) or withdrawn
// by a person.
func TestPostTagFailedRequestDoesNotGatherOrRefold(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	b := branch(gh, "ticket/qits-50")
	first := open(t, s, b).Request
	verdict(t, s, first, requests.VerdictGreen, "")
	evaluate(t, s, first)
	s.Publish = publishing{state: requests.PhaseFailed, detail: "stage artifacts failed"}
	forceDue(t, s, first.ID)
	pass(t, s)

	failed := get(t, s, first.ID)
	if failed.State != requests.Failed || failed.Version == nil || failed.AttemptFinishedAt == nil || failed.Timing.ActiveStartedAt != nil {
		t.Fatalf("expected post-tag FAILED: state=%s ver=%v fin=%v live=%v", failed.State, failed.Version, failed.AttemptFinishedAt, failed.Timing.ActiveStartedAt)
	}
	foldSha := text(failed.MergedSha)

	// Join, SetSourcePriority, and SetDeployHold are refused on a post-tag FAILED request.
	other := branch(gh, "ticket/qits-51")
	if _, err := s.Join(ctx, repo, first.ID, other, "", system); err == nil {
		t.Fatalf("expected Join on post-tag FAILED request to fail")
	}
	if _, err := s.SetPriority(ctx, repo, first.ID, b, "HIGH", system); err == nil {
		t.Fatalf("expected SetPriority on post-tag FAILED request to fail")
	}
	yes := true
	if _, err := s.SetDeployHold(ctx, repo, first.ID, &yes, "hold", system); err == nil {
		t.Fatalf("expected SetDeployHold on post-tag FAILED request to fail")
	}

	// Pushing to the branch must NOT refold the tagged FAILED request.
	gh.Push(repo, b)
	if err := s.BranchMoved(ctx, repo, b); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	still := get(t, s, first.ID)
	if still.State != requests.Failed || text(still.MergedSha) != foldSha {
		t.Fatalf("post-tag FAILED request refolded on push: state=%s sha=%s (want %s)", still.State, text(still.MergedSha), foldSha)
	}

	// Rerunning PUBLISH moves it back to RELEASED and lets it finalize.
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	resumed, err := s.RerunPublish(ctx, repo, first.ID, system)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.State != requests.Released || resumed.AttemptFinishedAt != nil {
		t.Fatalf("after RerunPublish: state=%s fin=%v", resumed.State, resumed.AttemptFinishedAt)
	}
	forceDue(t, s, first.ID)
	pass(t, s)
	if fin := get(t, s, first.ID); fin.State != requests.Finalized {
		t.Fatalf("expected FINALIZED after publish rerun: %s %q", fin.State, text(fin.Detail))
	}
}
