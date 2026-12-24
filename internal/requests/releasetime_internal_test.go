package requests

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// at is 2026-12-16 at hh:mm:ss UTC.
func at(hh, mm, ss int) time.Time { return time.Date(2026, 12, 16, hh, mm, ss, 0, time.UTC) }

func instant(t time.Time) apigen.Instant { return events.Raw(t) }

func closed(from, to time.Time) openSpan { return openSpan{From: from, To: &to} }

func opened(from time.Time) openSpan { return openSpan{From: from} }

func secondsOf(t *testing.T, got *int64) int64 {
	t.Helper()
	if got == nil {
		t.Fatal("no release time")
	}
	return *got
}

// qpubs-rr-9 (2026-12-16): created 11:27:54, on main 12:11:03, 43 minutes
// shown. About 35 minutes of that its steps waited in the queue for room or
// their turn; the rest, about 9 minutes, was step work and provisioning. Only
// those count.
func TestAReleaseTimeLeavesOutTheQueue(t *testing.T) {
	v := View{State: Finalized, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "qpubs-rr-9", AttemptStartedAt: instant(at(11, 27, 54)), MergedToMainAt: instant(at(12, 11, 54))}}
	f := timingFacts{
		folded: map[string]time.Time{v.ID: at(11, 27, 56)},
		queued: map[string][]openSpan{v.ID: {
			// The fold's checkout waits for a target with room.
			closed(at(11, 28, 0), at(11, 58, 0)),
			// The publish step waits for its turn.
			closed(at(12, 3, 0), at(12, 8, 0)),
		}},
		busy: map[string][]openSpan{v.ID: {
			closed(at(11, 58, 0), at(12, 3, 0)),
			closed(at(12, 8, 0), at(12, 10, 0)),
		}},
	}
	// 44 minutes from its fold, 35 of them in the queue.
	if got := secondsOf(t, releaseSeconds(v, f)); got != 44*60-2-35*60 {
		t.Fatalf("%ds, want %ds", got, 44*60-2-35*60)
	}
	// The same request as the card showed it, without the queue left out.
	if got := secondsOf(t, releaseSeconds(v, timingFacts{folded: f.folded})); got != 44*60-2 {
		t.Fatalf("%ds", got)
	}
}

// A step that waits in the queue while another step of the request works
// costs time: the request is not idle.
func TestAQueueWaitDuringWorkCounts(t *testing.T) {
	v := View{State: Finalized, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "r", AttemptStartedAt: instant(at(10, 0, 0)), MergedToMainAt: instant(at(10, 20, 0))}}
	f := timingFacts{
		queued: map[string][]openSpan{v.ID: {closed(at(10, 5, 0), at(10, 15, 0)), closed(at(10, 12, 0), at(10, 16, 0))}},
		busy:   map[string][]openSpan{v.ID: {closed(at(10, 4, 0), at(10, 10, 0))}},
	}
	// The waits cover 10:05-10:16; the build works 10:05-10:10: 6 minutes
	// are left out.
	if got := secondsOf(t, releaseSeconds(v, f)); got != 14*60 {
		t.Fatalf("%ds, want %ds", got, 14*60)
	}
}

// Every trigger starts the measurement again: of a request refolded at
// 10:30 (an automation's output, a push, main moved) only that attempt
// counts, and the first attempt's queue waits with it.
func TestOnlyTheLatestAttemptCounts(t *testing.T) {
	v := View{State: Finalized, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "r", AttemptStartedAt: instant(at(10, 0, 0)), MergedToMainAt: instant(at(10, 38, 0))}}
	f := timingFacts{
		folded: map[string]time.Time{v.ID: at(10, 30, 0)},
		queued: map[string][]openSpan{v.ID: {closed(at(10, 5, 0), at(10, 25, 0)), closed(at(10, 31, 0), at(10, 33, 0))}},
		busy:   map[string][]openSpan{v.ID: {closed(at(10, 32, 0), at(10, 34, 0))}},
	}
	if got := secondsOf(t, releaseSeconds(v, f)); got != 7*60 {
		t.Fatalf("%ds, want %ds", got, 7*60)
	}
	// A rerun after it starts it again too.
	f.rerun = map[string]time.Time{v.ID: at(10, 35, 0)}
	if got := secondsOf(t, releaseSeconds(v, f)); got != 3*60 {
		t.Fatalf("%ds, want %ds", got, 3*60)
	}
	// A retry moves the attempt's own start.
	v.AttemptStartedAt = instant(at(10, 36, 0))
	if got := secondsOf(t, releaseSeconds(v, f)); got != 2*60 {
		t.Fatalf("%ds, want %ds", got, 2*60)
	}
}

// qworo-rr-30 (2026-12-15): its publish phase was run again in the morning
// after it sat overnight; the night is in an earlier attempt.
func TestARerunAfterANightCountsFromTheRerun(t *testing.T) {
	v := View{State: Finalized, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "qworo-rr-30", AttemptStartedAt: apigen.Instant(`"2026-12-15T21:47:32.852811Z"`), MergedToMainAt: instant(at(11, 12, 19)),
		ApprovalRequired: true, ApprovedAt: apigen.Instant(`"2026-12-15T23:20:36.316718Z"`), BuildVerdict: &VerdictView{UpdatedAt: apigen.Instant(`"2026-12-15T21:49:25.455592Z"`)}}}
	f := timingFacts{folded: map[string]time.Time{v.ID: time.Date(2026, 12, 15, 21, 47, 33, 0, time.UTC)}, rerun: map[string]time.Time{v.ID: at(11, 9, 24)}}
	if got := secondsOf(t, releaseSeconds(v, f)); got != 175 {
		t.Fatalf("%ds, want 175s", got)
	}
}

// The wait for a person's approval is left out, as before, and not twice
// where a queue wait overlaps it.
func TestAnApprovalWaitIsLeftOut(t *testing.T) {
	v := View{State: Finalized, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "r", AttemptStartedAt: instant(at(10, 0, 0)), MergedToMainAt: instant(at(11, 0, 0)),
		ApprovalRequired: true, ApprovedAt: instant(at(10, 40, 0)), BuildVerdict: &VerdictView{UpdatedAt: instant(at(10, 10, 0))}}}
	f := timingFacts{queued: map[string][]openSpan{v.ID: {closed(at(10, 35, 0), at(10, 45, 0))}}}
	// 10:10-10:45 left out.
	if got := secondsOf(t, releaseSeconds(v, f)); got != 25*60 {
		t.Fatalf("%ds, want %ds", got, 25*60)
	}
}

// A request whose attempt runs has no release time; a rejected one has
// the time until it was rejected.
func TestAReleaseTimeOnlyOnceTheAttemptEnded(t *testing.T) {
	v := View{State: Folded, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "r", AttemptStartedAt: instant(at(10, 0, 0))}}
	if got := releaseSeconds(v, timingFacts{}); got != nil {
		t.Fatalf("a running attempt has %d", *got)
	}
	v.State = Released
	if got := releaseSeconds(v, timingFacts{}); got != nil {
		t.Fatalf("a request main has not taken has %d", *got)
	}
	v.State, v.AttemptFinishedAt = Rejected, instant(at(10, 4, 30))
	if got := secondsOf(t, releaseSeconds(v, timingFacts{})); got != 270 {
		t.Fatalf("%ds", got)
	}
	// A fold after the end (a push) starts an attempt that has not ended.
	if got := releaseSeconds(v, timingFacts{folded: map[string]time.Time{v.ID: at(10, 5, 0)}}); got != nil {
		t.Fatalf("%d", *got)
	}
}

func TestSpans(t *testing.T) {
	m := merged([]span{{at(1, 0, 0), at(2, 0, 0)}, {at(1, 30, 0), at(3, 0, 0)}, {at(5, 0, 0), at(5, 0, 0)}, {at(3, 0, 0), at(4, 0, 0)}})
	if len(m) != 1 || !m[0].From.Equal(at(1, 0, 0)) || !m[0].To.Equal(at(4, 0, 0)) {
		t.Fatalf("%v", m)
	}
	left := subtract([]span{{at(1, 0, 0), at(6, 0, 0)}}, []span{{at(0, 0, 0), at(2, 0, 0)}, {at(3, 0, 0), at(4, 0, 0)}, {at(5, 0, 0), at(7, 0, 0)}})
	if total(left) != 2*time.Hour || len(left) != 2 {
		t.Fatalf("%v", left)
	}
}

func TestLiveTimingAcrossWorkQueueApprovalAndDeploy(t *testing.T) {
	// Attempt started at 10:00:00.
	// 10:00:00..10:02:00 active (checkout step 10:00:05..10:01:55, 110s)
	// 10:02:00..10:05:00 queue wait (paused!)
	// 10:05:00..10:07:00 active (build step running from 10:05:00)
	v := View{State: Folded, ReleaseRequestDto: apigen.ReleaseRequestDto{ID: "r", AttemptStartedAt: instant(at(10, 0, 0))}}
	oldStart, oldEnd := at(9, 50, 0), at(9, 55, 0)
	step1Start, step1End := at(10, 0, 5), at(10, 1, 55)
	step2Start := at(10, 5, 0)
	steps := []store.TimingStepsOfRow{
		{ID: 1, RequestID: "r", Phase: "build", Step: "old", State: "SUCCEEDED", StartedAt: &oldStart, FinishedAt: &oldEnd},
		{ID: 2, RequestID: "r", Phase: "checkout", Step: "checkout", State: "SUCCEEDED", StartedAt: &step1Start, FinishedAt: &step1End},
		{ID: 3, RequestID: "r", Phase: "build", Step: "test", State: "RUNNING", StartedAt: &step2Start},
	}

	// While paused in an open queue wait at 10:04:00 (no busy step yet).
	paused := liveTiming(v, timingFacts{
		queued: map[string][]openSpan{"r": {opened(at(10, 2, 0))}},
		steps:  map[string][]store.TimingStepsOfRow{"r": steps[:2]},
	}, at(10, 4, 0))
	if paused.ElapsedSeconds == nil || *paused.ElapsedSeconds != 120 {
		t.Fatalf("paused elapsed=%v, want 120", paused.ElapsedSeconds)
	}
	if paused.ActiveStartedAt != nil {
		t.Fatalf("paused activeStartedAt=%s, want nil", paused.ActiveStartedAt)
	}
	if len(paused.Steps) != 1 || paused.Steps[0].StepRunID != 2 || *paused.Steps[0].DurationSeconds != 110 || paused.Steps[0].StartedAt != nil {
		t.Fatalf("paused steps=%+v", paused.Steps)
	}

	// Resumed at 10:05:00, observed at 10:06:30: elapsed=120, activeStartedAt=10:05:00.
	running := liveTiming(v, timingFacts{
		queued: map[string][]openSpan{"r": {closed(at(10, 2, 0), at(10, 5, 0))}},
		busy:   map[string][]openSpan{"r": {opened(at(10, 5, 0))}},
		steps:  map[string][]store.TimingStepsOfRow{"r": steps},
	}, at(10, 6, 30))
	if running.ElapsedSeconds == nil || *running.ElapsedSeconds != 120 {
		t.Fatalf("running elapsed=%v, want 120", running.ElapsedSeconds)
	}
	if running.ActiveStartedAt == nil || string(running.ActiveStartedAt) != string(instant(at(10, 5, 0))) {
		t.Fatalf("running activeStartedAt=%s, want %s", running.ActiveStartedAt, instant(at(10, 5, 0)))
	}
	if len(running.Steps) != 2 || running.Steps[1].StepRunID != 3 || running.Steps[1].DurationSeconds != nil || running.Steps[1].StartedAt == nil || string(running.Steps[1].StartedAt) != string(instant(at(10, 5, 0))) {
		t.Fatalf("running steps=%+v", running.Steps)
	}

	// Open queue wait on another step while step 3 is busy: NOT paused.
	overlapping := liveTiming(v, timingFacts{
		queued: map[string][]openSpan{"r": {closed(at(10, 2, 0), at(10, 5, 0)), opened(at(10, 6, 0))}},
		busy:   map[string][]openSpan{"r": {opened(at(10, 5, 0))}},
		steps:  map[string][]store.TimingStepsOfRow{"r": steps},
	}, at(10, 6, 30))
	if overlapping.ActiveStartedAt == nil || string(overlapping.ActiveStartedAt) != string(instant(at(10, 5, 0))) {
		t.Fatalf("overlapping activeStartedAt=%s, want %s", overlapping.ActiveStartedAt, instant(at(10, 5, 0)))
	}

	// Waiting on approval from 10:07:00, observed at 10:15:00: paused at 120+120=240s.
	vApproval := View{
		ID:               "r",
		State:            Folded,
		AttemptStartedAt: instant(at(10, 0, 0)),
		ApprovalRequired: true,
		BuildVerdict:     &VerdictView{State: VerdictGreen, UpdatedAt: instant(at(10, 7, 0))},
	}
	waitingApproval := liveTiming(vApproval, timingFacts{
		queued: map[string][]openSpan{"r": {closed(at(10, 2, 0), at(10, 5, 0))}},
	}, at(10, 15, 0))
	if waitingApproval.ElapsedSeconds == nil || *waitingApproval.ElapsedSeconds != 240 {
		t.Fatalf("approval wait elapsed=%v, want 240", waitingApproval.ElapsedSeconds)
	}
	if waitingApproval.ActiveStartedAt != nil {
		t.Fatalf("approval wait activeStartedAt=%s, want nil", waitingApproval.ActiveStartedAt)
	}

	// Approved at 10:20:00, now RELEASED and deploying at 10:21:00: elapsed=240, activeStartedAt=10:20:00.
	vDeploying := vApproval
	vDeploying.State = Released
	vDeploying.ApprovedAt = instant(at(10, 20, 0))
	deploying := liveTiming(vDeploying, timingFacts{
		queued: map[string][]openSpan{"r": {closed(at(10, 2, 0), at(10, 5, 0))}},
	}, at(10, 21, 0))
	if deploying.ElapsedSeconds == nil || *deploying.ElapsedSeconds != 240 {
		t.Fatalf("deploying elapsed=%v, want 240", deploying.ElapsedSeconds)
	}
	if deploying.ActiveStartedAt == nil || string(deploying.ActiveStartedAt) != string(instant(at(10, 20, 0))) {
		t.Fatalf("deploying activeStartedAt=%s, want %s", deploying.ActiveStartedAt, instant(at(10, 20, 0)))
	}

	// Deploy hold in RELEASED/DEPLOYING pauses the timer.
	vHeld := vDeploying
	vHeld.DeployHold = true
	vHeld.DeployHoldAt = instant(at(10, 20, 30))
	vHeld.Release = &ReleaseView{Stage: StageDeploying, UpdatedAt: instant(at(10, 20, 30))}
	held := liveTiming(vHeld, timingFacts{
		queued: map[string][]openSpan{"r": {closed(at(10, 2, 0), at(10, 5, 0))}},
	}, at(10, 25, 0))
	if held.ElapsedSeconds == nil || *held.ElapsedSeconds != 270 {
		t.Fatalf("deploy hold elapsed=%v, want 270", held.ElapsedSeconds)
	}
	if held.ActiveStartedAt != nil {
		t.Fatalf("deploy hold activeStartedAt=%s, want nil", held.ActiveStartedAt)
	}

	// QUEUED behind another request: paused at 0s.
	queuedReq := liveTiming(View{ID: "q", State: Queued, AttemptStartedAt: instant(at(10, 0, 0))}, timingFacts{}, at(10, 10, 0))
	if queuedReq.ElapsedSeconds == nil || *queuedReq.ElapsedSeconds != 0 || queuedReq.ActiveStartedAt != nil {
		t.Fatalf("queued request timing=%+v", queuedReq)
	}

	// Ended request: empty timing (ReleaseSeconds carries final duration).
	doneSec := int64(300)
	ended := liveTiming(View{ID: "d", State: Finalized, ReleaseSeconds: &doneSec}, timingFacts{}, at(10, 30, 0))
	if ended.ElapsedSeconds != nil || ended.ActiveStartedAt != nil || len(ended.Steps) != 0 {
		t.Fatalf("ended timing=%+v", ended)
	}

	// RELEASED with failed publish: live timer stops (empty TimingView) and
	// releaseSeconds freezes at the publish failure instant.
	vPubFail := View{
		ID:               "pf",
		State:            Released,
		AttemptStartedAt: instant(at(10, 0, 0)),
		Release:          &ReleaseView{Stage: StagePublishing, PublishState: ptr(PhaseFailed), UpdatedAt: instant(at(10, 6, 0))},
		Pipeline:         &PipelineView{Phases: []PhaseView{{Phase: PhasePublish, State: PipelineFailed, FinishedAt: instant(at(10, 4, 0))}}},
	}
	if got := secondsOf(t, releaseSeconds(vPubFail, timingFacts{})); got != 240 {
		t.Fatalf("publish-failed releaseSeconds=%d, want 240", got)
	}
	if pubFailTiming := liveTiming(vPubFail, timingFacts{}, at(10, 30, 0)); pubFailTiming.ElapsedSeconds != nil || pubFailTiming.ActiveStartedAt != nil || len(pubFailTiming.Steps) != 0 {
		t.Fatalf("publish-failed liveTiming=%+v, want empty", pubFailTiming)
	}

	// RELEASED with failed deploy: live timer stops and releaseSeconds freezes
	// at the release's UpdatedAt when pipeline FinishedAt is absent.
	vDepFail := View{
		ID:               "df",
		State:            Released,
		AttemptStartedAt: instant(at(10, 0, 0)),
		Release:          &ReleaseView{Stage: StageDeploying, DeployState: ptr(PhaseFailed), UpdatedAt: instant(at(10, 5, 0))},
	}
	if got := secondsOf(t, releaseSeconds(vDepFail, timingFacts{})); got != 300 {
		t.Fatalf("deploy-failed releaseSeconds=%d, want 300", got)
	}
	if depFailTiming := liveTiming(vDepFail, timingFacts{}, at(10, 30, 0)); depFailTiming.ElapsedSeconds != nil || depFailTiming.ActiveStartedAt != nil || len(depFailTiming.Steps) != 0 {
		t.Fatalf("deploy-failed liveTiming=%+v, want empty", depFailTiming)
	}
}

func TestPercentileSeconds(t *testing.T) {
	if got := percentileSeconds(nil, 0.95); got != nil {
		t.Fatalf("empty=%v", *got)
	}
	if got := secondsOf(t, percentileSeconds([]int64{180}, 0.95)); got != 180 {
		t.Fatalf("single=%d, want 180", got)
	}
	if got := secondsOf(t, percentileSeconds([]int64{200, 100}, 0.95)); got != 195 {
		t.Fatalf("pair=%d, want 195", got)
	}
	twenty := make([]int64, 20)
	for i := range twenty {
		twenty[i] = int64((i + 1) * 10)
	}
	// pos = 0.95 * 19 = 18.05 => 190 + 0.05*(200-190) = 190.5 => 191.
	if got := secondsOf(t, percentileSeconds(twenty, 0.95)); got != 191 {
		t.Fatalf("twenty=%d, want 191", got)
	}
}
