package requests

import (
	"testing"
	"time"
)

// at is 2026-12-16 at hh:mm:ss UTC.
func at(hh, mm, ss int) time.Time { return time.Date(2026, 12, 16, hh, mm, ss, 0, time.UTC) }

func instant(t time.Time) *string { s := t.Format(time.RFC3339Nano); return &s }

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
	v := View{ID: "qpubs-rr-9", State: Finalized, AttemptStartedAt: *instant(at(11, 27, 54)), MergedToMainAt: instant(at(12, 11, 54))}
	f := timingFacts{
		folded: map[string]time.Time{v.ID: at(11, 27, 56)},
		queued: map[string][]span{v.ID: {
			// The fold's checkout waits for a target with room.
			{at(11, 28, 0), at(11, 58, 0)},
			// The publish step waits for its turn.
			{at(12, 3, 0), at(12, 8, 0)},
		}},
		busy: map[string][]span{v.ID: {
			{at(11, 58, 0), at(12, 3, 0)},
			{at(12, 8, 0), at(12, 10, 0)},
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
	v := View{ID: "r", State: Finalized, AttemptStartedAt: *instant(at(10, 0, 0)), MergedToMainAt: instant(at(10, 20, 0))}
	f := timingFacts{
		queued: map[string][]span{v.ID: {{at(10, 5, 0), at(10, 15, 0)}, {at(10, 12, 0), at(10, 16, 0)}}},
		busy:   map[string][]span{v.ID: {{at(10, 4, 0), at(10, 10, 0)}}},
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
	v := View{ID: "r", State: Finalized, AttemptStartedAt: *instant(at(10, 0, 0)), MergedToMainAt: instant(at(10, 38, 0))}
	f := timingFacts{
		folded: map[string]time.Time{v.ID: at(10, 30, 0)},
		queued: map[string][]span{v.ID: {{at(10, 5, 0), at(10, 25, 0)}, {at(10, 31, 0), at(10, 33, 0)}}},
		busy:   map[string][]span{v.ID: {{at(10, 32, 0), at(10, 34, 0)}}},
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
	v.AttemptStartedAt = *instant(at(10, 36, 0))
	if got := secondsOf(t, releaseSeconds(v, f)); got != 2*60 {
		t.Fatalf("%ds, want %ds", got, 2*60)
	}
}

// qworo-rr-30 (2026-12-15): its publish phase was run again in the morning
// after it sat overnight; the night is in an earlier attempt.
func TestARerunAfterANightCountsFromTheRerun(t *testing.T) {
	v := View{ID: "qworo-rr-30", State: Finalized, AttemptStartedAt: "2026-12-15T21:47:32.852811Z", MergedToMainAt: instant(at(11, 12, 19)),
		ApprovalRequired: true, ApprovedAt: ptr("2026-12-15T23:20:36.316718Z"), BuildVerdict: &VerdictView{UpdatedAt: "2026-12-15T21:49:25.455592Z"}}
	f := timingFacts{folded: map[string]time.Time{v.ID: time.Date(2026, 12, 15, 21, 47, 33, 0, time.UTC)}, rerun: map[string]time.Time{v.ID: at(11, 9, 24)}}
	if got := secondsOf(t, releaseSeconds(v, f)); got != 175 {
		t.Fatalf("%ds, want 175s", got)
	}
}

// The wait for a person's approval is left out, as before, and not twice
// where a queue wait overlaps it.
func TestAnApprovalWaitIsLeftOut(t *testing.T) {
	v := View{ID: "r", State: Finalized, AttemptStartedAt: *instant(at(10, 0, 0)), MergedToMainAt: instant(at(11, 0, 0)),
		ApprovalRequired: true, ApprovedAt: instant(at(10, 40, 0)), BuildVerdict: &VerdictView{UpdatedAt: *instant(at(10, 10, 0))}}
	f := timingFacts{queued: map[string][]span{v.ID: {{at(10, 35, 0), at(10, 45, 0)}}}}
	// 10:10-10:45 left out.
	if got := secondsOf(t, releaseSeconds(v, f)); got != 25*60 {
		t.Fatalf("%ds, want %ds", got, 25*60)
	}
}

// A request whose attempt runs has no release time; a rejected one has
// the time until it was rejected.
func TestAReleaseTimeOnlyOnceTheAttemptEnded(t *testing.T) {
	v := View{ID: "r", State: Folded, AttemptStartedAt: *instant(at(10, 0, 0))}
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
