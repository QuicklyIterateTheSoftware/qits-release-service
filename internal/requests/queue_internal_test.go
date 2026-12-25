package requests

import (
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

var base = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func viewIDs(views []View) []string {
	var out []string
	for _, v := range views {
		out = append(out, v.ID)
	}
	return out
}

// The lists answer what builds now, then what runs next in the
// scheduler's order, then what waits (those with live steps first, then the
// oldest), then the ended ones, newest first: never by update time alone.
func TestQueueOrder(t *testing.T) {
	v := func(id string, group queue.Group, live bool, rank, created, updated int) View {
		return View{ReleaseRequestDto: apigen.ReleaseRequestDto{ID: id, Queue: queue.Place{Group: group}}, live: live, rank: rank,
			created: base.Add(time.Duration(created) * time.Minute), updated: base.Add(time.Duration(updated) * time.Minute)}
	}
	views := []View{
		v("done-old", queue.Finished, false, 0, 0, 10),
		v("waits-young", queue.Waiting, false, 0, 50, 99),
		v("next-2", queue.Next, true, 3, 40, 98),
		v("done-new", queue.Finished, false, 0, 1, 20),
		v("waits-old", queue.Waiting, false, 0, 5, 97),
		v("waits-live", queue.Waiting, true, 4, 60, 96),
		v("running-2", queue.Running, true, 1, 30, 95),
		v("next-1", queue.Next, true, 2, 45, 94),
		v("running-1", queue.Running, true, 0, 35, 93),
	}
	queueOrder(views)
	want := []string{"running-1", "running-2", "next-1", "next-2", "waits-live", "waits-old", "waits-young", "done-new", "done-old"}
	if got := viewIDs(views); !slices.Equal(got, want) {
		t.Errorf("order %v\nwant  %v", got, want)
	}
}

// A request with no live step is placed by its state; an ended one is
// FINISHED and has no reason.
func TestPlaceOf(t *testing.T) {
	sum := queue.Summary{Place: queue.Place{Group: queue.Next, Position: ptr(int32(2)), Reason: ptr("build/test: Waiting")}}
	if p := placeOf(View{State: Folded}, queue.Facts{}, sum, true); p.Group != queue.Next || *p.Position != 2 {
		t.Errorf("live: %+v", p)
	}
	if p := placeOf(View{State: Finalized}, queue.Facts{}, sum, true); p.Group != queue.Finished || p.Reason != nil {
		t.Errorf("ended: %+v", p)
	}
	if p := placeOf(View{State: Released}, queue.Facts{}, queue.Summary{}, false); p.Group != queue.Waiting || *p.Reason == "" {
		t.Errorf("released: %+v", p)
	}
	imgFacts := queue.Facts{
		ImageBuild: &store.ReleaseImageBuild{Name: "qits/app", State: "BUILDING", LeaseID: ptr("imgr-0123456789abcdef-4000"), UpdatedAt: base},
	}
	publishing := View{State: Released, Release: &ReleaseView{Stage: StagePublishing, PublishState: ptr(PhasePending)}}
	if p := placeOf(publishing, imgFacts, queue.Summary{Place: queue.Place{Group: queue.Waiting, Reason: ptr("publish/publish artifacts: Waiting")}}, true); p.Group != queue.Running || p.Reason != nil {
		t.Errorf("publishing with active image build: %+v", p)
	}
	failedPub := View{State: Released, Release: &ReleaseView{Stage: StagePublishing, PublishState: ptr(PhaseFailed)}}
	if p := placeOf(failedPub, imgFacts, queue.Summary{}, false); p.Group != queue.Waiting {
		t.Errorf("failed publish must not show RUNNING: %+v", p)
	}
}

// A request that waits for a push is STOPPED, although its build steps are
// still queued, and says why itself (qits-4976: qprgs-rr-142 read as waiting
// for its turn).
func TestAStoppedRequestDoesNotWait(t *testing.T) {
	row := queue.Row{Step: store.ReleaseStepRun{ID: 7, Phase: "build", Step: "test", State: "QUEUED"}}
	waiting := queue.Summary{Place: queue.Place{Group: queue.Waiting, Reason: ptr("build/test: Waits for its turn in the pipeline.")}, Step: &row}
	rejected := View{State: Rejected, Detail: ptr("An automation failed.")}
	if p := placeOf(rejected, queue.Facts{}, waiting, true); p.Group != queue.Stopped || *p.Reason != "Rejected: An automation failed." {
		t.Errorf("rejected: %+v", p)
	}
	if p := placementOf(rejected, queue.Facts{}, waiting, true); p.Step != nil || p.Wait.String() != apigen.ReleasePlacementDtoWaitPush.String() || *p.Detail != "Rejected: An automation failed." {
		t.Errorf("rejected: %+v", p)
	}
	if p := placeOf(rejected, queue.Facts{}, queue.Summary{}, false); p.Group != queue.Stopped {
		t.Errorf("no live step: %+v", p)
	}
	next := queue.Summary{Place: queue.Place{Group: queue.Next, Position: ptr(int32(1))}, Step: &row}
	if p := placeOf(rejected, queue.Facts{}, next, true); p.Group != queue.Next {
		t.Errorf("a step asks for its lease: %+v", p)
	}
	if p := placeOf(View{State: Failed, Retryable: true}, queue.Facts{}, queue.Summary{}, false); p.Group != queue.Waiting {
		t.Errorf("tried again: %+v", p)
	}
}

// The QA phase of a fold whose automations failed is FAILED: no build follows.
func TestQAFailsWithItsAutomations(t *testing.T) {
	r := store.ReleaseRequest{MergedSha: ptr("abc")}
	for state, want := range map[string]string{GateFailed: PipelineFailed, GatePending: PipelinePending} {
		v := &View{QualityGates: []QualityGateView{{Kind: KindAutomations, State: state, Detail: ptr("why")}}}
		if p := qaPhase(r, v, nil); p.State != want || *p.Detail != "why" {
			t.Errorf("%s: %+v", state, p)
		}
	}
}

// The QA phase of a red build ends with its build steps: the report step
// that runs after the verdict does not move its end (qits-5225).
func TestARedQAPhaseEndsBeforeItsReportStep(t *testing.T) {
	r := store.ReleaseRequest{MergedSha: ptr("abc")}
	from := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	failed, reported := from.Add(time.Minute), from.Add(time.Hour)
	runs := []store.ReleaseStepRun{
		{ID: 1, WorktreeID: 1, Generation: 1, Sha: "abc", Phase: "build", Step: "build", Owner: "repository", State: "FAILED", StartedAt: &from, FinishedAt: &failed},
		{ID: 2, WorktreeID: 1, Generation: 1, Sha: "abc", Phase: "build", Step: "submit reports", Owner: "platform", State: "RUNNING", StartedAt: &failed},
	}
	red := &View{BuildVerdict: &VerdictView{State: VerdictRed, StepRunID: ptr(int64(1))}}
	running := qaPhase(r, red, runs)
	runs[1].State, runs[1].FinishedAt = "SUCCEEDED", &reported
	for _, p := range []PhaseView{running, qaPhase(r, red, runs)} {
		if p.State != PipelineFailed || string(p.FinishedAt) != string(events.Raw(failed)) {
			t.Errorf("%+v", p)
		}
	}
	// The report step's own failure is the verdict's: it counts.
	red.BuildVerdict.StepRunID = ptr(int64(2))
	if p := qaPhase(r, red, runs); string(p.FinishedAt) != string(events.Raw(reported)) {
		t.Errorf("%+v", p)
	}
}

func TestWaitReason(t *testing.T) {
	red := &VerdictView{State: VerdictRed, Reason: ptr("MEMORY")}
	for _, c := range []struct {
		name string
		v    View
		want string
	}{
		{"queued", View{State: Queued, QueuedBehindQualifiedID: ptr("x-rr-2")}, "Queued behind x-rr-2: it folds when that request ends or takes no more branches."},
		{"queued, unnamed", View{State: Queued}, "Queued behind another request of its repository."},
		{"pending", View{State: Pending}, "Waits for its fold."},
		{"conflicted", View{State: Conflicted, Detail: ptr("ticket/a conflicts in a.go.")}, "Its sources do not fold: ticket/a conflicts in a.go."},
		{"missing", View{State: SourceMissing}, "A source is missing: a branch is not in the githost."},
		{"red", View{State: Rejected, BuildVerdict: red}, "Rejected: its build failed: MEMORY. A push or a rerun builds it again."},
		{"declined", View{State: Rejected, Detail: ptr("Declined by ann.")}, "Rejected: Declined by ann."},
		{"failed, retried", View{State: Failed, Retryable: true}, "The release failed and is tried again: a later pass tries again."},
		{"failed", View{State: Failed, Detail: ptr("The tag was refused.")}, "The release failed: The tag was refused."},
		{"ready", View{State: Ready}, "Ready: waits for its release, behind an earlier ready request of its repository if there is one."},
		{"released", View{State: Released}, "Released: waits for its deploy and for main to take its tag."},
		{"released, publish failed", View{State: Released, Release: &ReleaseView{PublishState: ptr(PhaseFailed)}}, "Released: publish failed. Rerun PUBLISH or open a successor to supersede it."},
		{"released, image missing", View{State: Released, Release: &ReleaseView{DeployState: ptr(PhaseFailed), DeployDetail: ptr("IMAGE_MISSING: [no such image]")}}, "Released: deploy failed, its image is missing. Rerun PUBLISH or open a successor to supersede it."},
		{"released, deploy failed", View{State: Released, Release: &ReleaseView{DeployState: ptr(PhaseFailed)}}, "Released: deploy failed. Rerun DEPLOY or open a successor to supersede it."},
		{"approval", View{State: Folded, ApprovalRequired: true, ApprovalState: ptr(ApprovalWaiting)}, "Waits for approval by a person."},
		{"gate", View{State: Folded, QualityGates: []QualityGateView{{Label: "Automations", State: GatePassed},
			{Label: "Upstream", State: GatePending, Detail: ptr("x-rr-9 of app-b is in flight.")}}}, "Waits for Upstream: x-rr-9 of app-b is in flight."},
		{"gate failed", View{State: Folded, QualityGates: []QualityGateView{{Label: "Build", State: GateFailed}}}, "Gate Build failed."},
		{"folded", View{State: Folded}, "Waits for its next step."},
	} {
		if got := waitReason(c.v); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Each wait of a request with no live step says its kind (qits-3961).
func TestWaitKinds(t *testing.T) {
	for _, c := range []struct {
		v    View
		want string
	}{
		{View{State: Queued}, apigen.ReleasePlacementDtoWaitRequest.String()},
		{View{State: Pending}, apigen.ReleasePlacementDtoWaitFold.String()},
		{View{State: Conflicted}, apigen.ReleasePlacementDtoWaitSources.String()},
		{View{State: Rejected}, apigen.ReleasePlacementDtoWaitPush.String()},
		{View{State: Failed, Retryable: true}, apigen.ReleasePlacementDtoWaitRetry.String()},
		{View{State: Ready}, apigen.ReleasePlacementDtoWaitRelease.String()},
		{View{State: Released}, apigen.ReleasePlacementDtoWaitDeploy.String()},
		{View{State: Folded, ApprovalRequired: true}, apigen.ReleasePlacementDtoWaitApproval.String()},
		{View{State: Folded, QualityGates: []QualityGateView{{Kind: KindUpstream, State: GatePending}}}, apigen.ReleasePlacementDtoWaitUpstream.String()},
		{View{State: Folded, QualityGates: []QualityGateView{{Kind: KindBuild, State: GatePending}}}, apigen.ReleasePlacementDtoWaitBuild.String()},
		{View{State: Folded, QualityGates: []QualityGateView{{Kind: KindAutomations, State: GatePending}}}, apigen.ReleasePlacementDtoWaitGate.String()},
		{View{State: Folded}, apigen.ReleasePlacementDtoWaitTurn.String()},
	} {
		if got := waitOf(c.v); got.Kind != c.want || got.Detail != waitReason(c.v) {
			t.Errorf("%s: %+v, want kind %s", c.v.State, got, c.want)
		}
	}
	if placementOf(View{State: Finalized}, queue.Facts{}, queue.Summary{}, false) != queue.Ended() {
		t.Error("an ended request has a placement")
	}
}

// The queue reads priorities as this package ranks them.
func TestQueuePrioritiesAreTheRequests(t *testing.T) {
	if Priorities[queue.DefaultPriority] != DefaultPriority {
		t.Fatalf("queue's default priority %d is %s, not %s", queue.DefaultPriority, Priorities[queue.DefaultPriority], DefaultPriority)
	}
}
