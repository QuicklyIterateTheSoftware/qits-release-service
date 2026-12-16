package requests

import (
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The release time of a request (qits-3996, owner rule 2026-12-16): how long
// its latest attempt took, from its latest trigger until main took its
// release, or until the attempt ended.
//
// Every trigger starts the measurement again: a fold that landed a commit
// (a new fold or a refold), a rerun of a phase, a retry. Inside the attempt
// all step work and all provisioning count: the volume, the checkout, the
// preparer, the container's start and growth, the image builds, the gates.
// Two waits are left out: the time it waited in the queue for its turn or
// for room while no step of it held a lease, and the time it waited for a
// person's approval.

// span is a time from From until To.
type span struct{ From, To time.Time }

// releaseTiming is what one request's release time is read from.
type releaseTiming struct {
	// Start is when the attempt started (its latest trigger), Finish when it
	// ended; a zero Finish: it still runs.
	Start, Finish time.Time
	// Queued are its steps' waits in the queue; Busy the spans its steps
	// held a lease. A queue wait counts as work where it overlaps one.
	Queued, Busy []span
	// Person is the wait for a person's approval; nil when it had none.
	Person *span
}

// seconds is the release time in whole seconds; nil while the attempt runs.
func (t releaseTiming) seconds() *int64 {
	if t.Start.IsZero() || t.Finish.IsZero() || t.Finish.Before(t.Start) {
		return nil
	}
	window := span{t.Start, t.Finish}
	left := subtract(clipped(t.Queued, window), merged(t.Busy))
	if t.Person != nil {
		left = append(left, clipped([]span{*t.Person}, window)...)
	}
	out := t.Finish.Sub(t.Start) - total(merged(left))
	n := int64((out + time.Second/2) / time.Second)
	return &n
}

// merged sorts spans and joins the ones that overlap or touch; an empty span
// is dropped.
func merged(spans []span) []span {
	sorted := make([]span, 0, len(spans))
	for _, s := range spans {
		if s.To.After(s.From) {
			sorted = append(sorted, s)
		}
	}
	slices.SortFunc(sorted, func(a, b span) int { return a.From.Compare(b.From) })
	var out []span
	for _, s := range sorted {
		if n := len(out); n > 0 && !s.From.After(out[n-1].To) {
			if s.To.After(out[n-1].To) {
				out[n-1].To = s.To
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// clipped is the part of spans inside w.
func clipped(spans []span, w span) []span {
	var out []span
	for _, s := range spans {
		if s.From.Before(w.From) {
			s.From = w.From
		}
		if s.To.After(w.To) {
			s.To = w.To
		}
		if s.To.After(s.From) {
			out = append(out, s)
		}
	}
	return out
}

// subtract is the part of spans that none of cut (merged) covers.
func subtract(spans, cut []span) []span {
	var out []span
	for _, s := range merged(spans) {
		from := s.From
		for _, c := range cut {
			if !c.To.After(from) || !c.From.Before(s.To) {
				continue
			}
			if c.From.After(from) {
				out = append(out, span{from, c.From})
			}
			from = c.To
			if !from.Before(s.To) {
				break
			}
		}
		if from.Before(s.To) {
			out = append(out, span{from, s.To})
		}
	}
	return out
}

// total is the length of merged spans.
func total(spans []span) time.Duration {
	var d time.Duration
	for _, s := range spans {
		d += s.To.Sub(s.From)
	}
	return d
}

// timingFacts are the stored facts of the release times of some requests,
// read with a few queries for all of them.
type timingFacts struct {
	folded, rerun map[string]time.Time
	queued, busy  map[string][]span
}

// readTimingFacts reads the timing facts of the requests ids; now ends what
// is still open.
func readTimingFacts(ctx context.Context, q *store.Queries, ids []string, now time.Time) (timingFacts, error) {
	f := timingFacts{folded: map[string]time.Time{}, rerun: map[string]time.Time{}, queued: map[string][]span{}, busy: map[string][]span{}}
	folds, err := q.LandedFoldsOf(ctx, ids)
	if err != nil {
		return f, err
	}
	for _, r := range folds {
		f.folded[r.RequestID] = r.At
	}
	reruns, err := q.RerunsOf(ctx, ids)
	if err != nil {
		return f, err
	}
	for _, r := range reruns {
		f.rerun[r.RequestID] = r.At
	}
	waits, err := q.QueueWaitsOf(ctx, ids)
	if err != nil {
		return f, err
	}
	for _, w := range waits {
		end := w.EndedAt
		if end == nil {
			end = w.StepFinishedAt
		}
		f.queued[w.RequestID] = append(f.queued[w.RequestID], span{w.StartedAt, orNow(end, now)})
	}
	if len(f.queued) == 0 {
		// The busy spans only matter against a queue wait.
		return f, nil
	}
	waited := make([]string, 0, len(f.queued))
	for id := range f.queued {
		waited = append(waited, id)
	}
	busy, err := q.BusyStepsOf(ctx, waited)
	if err != nil {
		return f, err
	}
	for _, b := range busy {
		f.busy[b.RequestID] = append(f.busy[b.RequestID], span{b.Since, orNow(b.FinishedAt, now)})
	}
	return f, nil
}

func orNow(t *time.Time, now time.Time) time.Time {
	if t == nil {
		return now
	}
	return *t
}

// releaseSeconds is v's release time in seconds (releaseTiming), from v's
// own fields and f; nil while its latest attempt runs.
func releaseSeconds(v View, f timingFacts) *int64 {
	t := releaseTiming{Start: parsed(&v.AttemptStartedAt), Queued: f.queued[v.ID], Busy: f.busy[v.ID]}
	for _, at := range []time.Time{f.folded[v.ID], f.rerun[v.ID]} {
		if at.After(t.Start) {
			t.Start = at
		}
	}
	if v.State == Released || v.State == Finalized {
		t.Finish = parsed(v.MergedToMainAt)
	} else {
		t.Finish = parsed(v.AttemptFinishedAt)
	}
	if v.ApprovalRequired && v.ApprovedAt != nil && v.BuildVerdict != nil {
		ready, approved := parsed(&v.BuildVerdict.UpdatedAt), parsed(v.ApprovedAt)
		if !ready.IsZero() && !approved.IsZero() {
			t.Person = &span{ready, approved}
		}
	}
	return t.seconds()
}

// parsed reads an instant of a view; zero for none or one that does not
// parse.
func parsed(instant *string) time.Time {
	if instant == nil {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, *instant)
	if err != nil {
		return time.Time{}
	}
	return at
}
