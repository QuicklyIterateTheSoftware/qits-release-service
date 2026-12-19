package requests

import (
	"context"
	"math"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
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
//
// For an in-progress attempt (qits-4160), liveTiming computes the accumulated
// active work seconds so far (excluding those same waits), the start instant
// of the current uninterrupted active work segment (null while paused in a
// queue wait, approval wait, queued behind another request, or on deploy
// hold), and the per-step durations of the current attempt so clients can
// tick the live duration locally without re-fetching. Historical p95 release
// duration is aggregated per repository over the newest p95SampleSize
// finalized releases using the same non-wait attempt timing.

const (
	// p95SampleSize is how many recent finalized releases of a repository
	// the historical p95 release duration is taken over, matching the old
	// CI service's window.
	p95SampleSize = 25
	// p95Percentile is the continuous percentile for historical release
	// duration baseline.
	p95Percentile = 0.95
)

// TimingView is the live timing of an in-progress release attempt (qits-4160),
// flat and always non-null so pacts bind its fields on every request of a
// list. Once the attempt ended, ElapsedSeconds and ActiveStartedAt are null
// and Steps is empty.
type TimingView struct {
	// ElapsedSeconds is the accumulated active work time in whole seconds
	// before ActiveStartedAt (when running), or the total active work time
	// so far (when paused in a queue or approval wait); null once ended.
	ElapsedSeconds *int64 `json:"elapsedSeconds"`
	// ActiveStartedAt is when the current uninterrupted active work segment
	// began (RFC 3339 instant); null once ended or while paused in a queue
	// wait, approval wait, queued behind another request, or on deploy hold.
	ActiveStartedAt *string `json:"activeStartedAt"`
	// Steps are the started steps of the current attempt, in execution
	// order: completed steps carry DurationSeconds, and a currently running
	// step carries StartedAt. Empty once ended or before any step started.
	Steps []StepTimingView `json:"steps"`
}

// StepTimingView is one step run's timing in the current attempt (qits-4160).
type StepTimingView struct {
	StepRunID       int64   `json:"stepRunId"`
	Phase           string  `json:"phase"`
	Step            string  `json:"step"`
	State           string  `json:"state"`
	DurationSeconds *int64  `json:"durationSeconds"`
	StartedAt       *string `json:"startedAt"`
}

// span is a closed time interval from From until To.
type span struct{ From, To time.Time }

// openSpan is a time interval whose end may still be open (To == nil).
type openSpan struct {
	From time.Time
	To   *time.Time
}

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
	n := roundSeconds(out)
	return &n
}

func roundSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Second/2) / time.Second)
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
	queued, busy  map[string][]openSpan
	approved      map[string]time.Time
	steps         map[string][]store.TimingStepsOfRow
}

// readTimingFacts reads the timing facts of ids (rendered requests plus
// historical finalized releases for p95), per-step timing for inProgressIDs,
// and approval decisions for approvedCheckIDs.
func readTimingFacts(ctx context.Context, q *store.Queries, ids, inProgressIDs, approvedCheckIDs []string) (timingFacts, error) {
	f := timingFacts{
		folded:   map[string]time.Time{},
		rerun:    map[string]time.Time{},
		queued:   map[string][]openSpan{},
		busy:     map[string][]openSpan{},
		approved: map[string]time.Time{},
		steps:    map[string][]store.TimingStepsOfRow{},
	}
	if len(ids) == 0 {
		return f, nil
	}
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
		f.queued[w.RequestID] = append(f.queued[w.RequestID], openSpan{From: w.StartedAt, To: end})
	}
	if len(f.queued) > 0 {
		// The busy spans only matter against a queue wait (or deploy-hold check).
		waited := make([]string, 0, len(f.queued))
		for id := range f.queued {
			waited = append(waited, id)
		}
		busy, err := q.BusyStepsOf(ctx, waited)
		if err != nil {
			return f, err
		}
		for _, b := range busy {
			f.busy[b.RequestID] = append(f.busy[b.RequestID], openSpan{From: b.Since, To: b.FinishedAt})
		}
	}
	if len(approvedCheckIDs) > 0 {
		approvals, err := q.ApprovalsOf(ctx, approvedCheckIDs)
		if err != nil {
			return f, err
		}
		for _, a := range approvals {
			f.approved[a.RequestID] = a.At
		}
	}
	if len(inProgressIDs) > 0 {
		steps, err := q.TimingStepsOf(ctx, inProgressIDs)
		if err != nil {
			return f, err
		}
		for _, s := range steps {
			f.steps[s.RequestID] = append(f.steps[s.RequestID], s)
		}
	}
	return f, nil
}

func resolveSpans(spans []openSpan, end time.Time) []span {
	if len(spans) == 0 {
		return nil
	}
	out := make([]span, 0, len(spans))
	for _, s := range spans {
		to := end
		if s.To != nil {
			to = *s.To
		}
		out = append(out, span{From: s.From, To: to})
	}
	return out
}

func attemptStart(attemptStarted time.Time, id string, f timingFacts) time.Time {
	start := attemptStarted
	for _, at := range []time.Time{f.folded[id], f.rerun[id]} {
		if at.After(start) {
			start = at
		}
	}
	return start
}

// releaseFailedAt reports whether v is a RELEASED request whose publish or
// deploy phase failed, and returns the instant it failed (the failed phase's
// FinishedAt, else the release row's UpdatedAt).
func releaseFailedAt(v View) (time.Time, bool) {
	if (v.State != Released && v.State != Failed) || v.Release == nil {
		return time.Time{}, false
	}
	var phase string
	switch {
	case text(v.Release.PublishState) == PhaseFailed:
		phase = PhasePublish
	case text(v.Release.DeployState) == PhaseFailed:
		phase = PhaseDeploy
	default:
		return time.Time{}, false
	}
	if v.Pipeline != nil {
		for _, p := range v.Pipeline.Phases {
			if p.Phase == phase && p.FinishedAt != nil {
				if at := parsed(p.FinishedAt); !at.IsZero() {
					return at, true
				}
			}
		}
	}
	return parsed(&v.Release.UpdatedAt), true
}

// releaseSeconds is v's release time in seconds (releaseTiming), from v's
// own fields and f; nil while its latest attempt runs.
func releaseSeconds(v View, f timingFacts) *int64 {
	start := attemptStart(parsed(&v.AttemptStartedAt), v.ID, f)
	var finish time.Time
	if v.State == Released || v.State == Finalized {
		finish = parsed(v.MergedToMainAt)
		if finish.IsZero() {
			if failedAt, ok := releaseFailedAt(v); ok {
				finish = failedAt
			}
		}
	} else {
		finish = parsed(v.AttemptFinishedAt)
	}
	if start.IsZero() || finish.IsZero() || finish.Before(start) {
		return nil
	}
	t := releaseTiming{
		Start:  start,
		Finish: finish,
		Queued: resolveSpans(f.queued[v.ID], finish),
		Busy:   resolveSpans(f.busy[v.ID], finish),
	}
	if v.ApprovalRequired && v.ApprovedAt != nil && v.BuildVerdict != nil {
		ready, approved := parsed(&v.BuildVerdict.UpdatedAt), parsed(v.ApprovedAt)
		if !ready.IsZero() && !approved.IsZero() {
			t.Person = &span{ready, approved}
		}
	}
	return t.seconds()
}

// inProgressState reports whether state is an actively progressing release
// state (excluding QUEUED behind another request and all stopped/ended states).
func inProgressState(state string) bool {
	switch state {
	case Pending, Folded, Ready, Released:
		return true
	}
	return false
}

func isLiveRunningStep(state string) bool {
	switch state {
	case "STARTING", "LEASED", "RUNNING", "ENDING":
		return true
	}
	return false
}

func openWaitCovers(waits, busy []openSpan, at time.Time) bool {
	inQueue := false
	for _, w := range waits {
		if !w.From.After(at) && (w.To == nil || at.Before(*w.To)) {
			inQueue = true
			break
		}
	}
	if !inQueue {
		return false
	}
	for _, b := range busy {
		if !b.From.After(at) && (b.To == nil || at.Before(*b.To)) {
			return false
		}
	}
	return true
}

func deployHoldPauseStart(v View, attemptStart, evalNow time.Time, steps []store.TimingStepsOfRow) (time.Time, bool) {
	if v.State != Released || !v.DeployHold || v.Release == nil || v.Release.Stage != StageDeploying {
		return time.Time{}, false
	}
	for _, s := range steps {
		if s.FinishedAt == nil && isLiveRunningStep(s.State) {
			return time.Time{}, false
		}
	}
	var pauseAt time.Time
	if v.Pipeline != nil {
		for _, p := range v.Pipeline.Phases {
			if p.Phase == PhasePublish && p.FinishedAt != nil {
				if t := parsed(p.FinishedAt); t.After(pauseAt) {
					pauseAt = t
				}
			}
		}
	}
	if t := parsed(v.DeployHoldAt); t.After(pauseAt) {
		pauseAt = t
	}
	if pauseAt.IsZero() {
		pauseAt = parsed(&v.Release.UpdatedAt)
	}
	if pauseAt.IsZero() || pauseAt.Before(attemptStart) {
		pauseAt = attemptStart
	}
	if pauseAt.After(evalNow) {
		pauseAt = evalNow
	}
	return pauseAt, true
}

// liveTiming computes v's in-progress timing at clock for client-side live
// duration calculation (qits-4160). Returns an empty TimingView (null fields,
// empty steps) once the attempt ended or stopped.
func liveTiming(v View, f timingFacts, clock time.Time) TimingView {
	empty := TimingView{Steps: []StepTimingView{}}
	if v.ReleaseSeconds != nil {
		return empty
	}
	if v.State == Queued {
		zero := int64(0)
		return TimingView{ElapsedSeconds: &zero, Steps: []StepTimingView{}}
	}
	if !inProgressState(v.State) {
		return empty
	}
	if _, failed := releaseFailedAt(v); failed {
		return empty
	}
	start := attemptStart(parsed(&v.AttemptStartedAt), v.ID, f)
	if start.IsZero() {
		return empty
	}
	evalNow := clock
	if evalNow.Before(start) {
		evalNow = start
	}
	window := span{start, evalNow}
	queued := resolveSpans(f.queued[v.ID], evalNow)
	busy := resolveSpans(f.busy[v.ID], evalNow)
	left := subtract(clipped(queued, window), merged(busy))

	waitingApproval := false
	if v.ApprovalRequired && v.BuildVerdict != nil {
		ready := parsed(&v.BuildVerdict.UpdatedAt)
		if v.ApprovedAt != nil {
			approved := parsed(v.ApprovedAt)
			if !ready.IsZero() && !approved.IsZero() {
				left = append(left, clipped([]span{{ready, approved}}, window)...)
			}
		} else if v.BuildVerdict.State == VerdictGreen && !ready.IsZero() {
			if !ready.After(evalNow) {
				waitingApproval = true
				left = append(left, clipped([]span{{ready, evalNow}}, window)...)
			}
		}
	}
	holdPauseAt, waitingHold := deployHoldPauseStart(v, start, evalNow, f.steps[v.ID])
	if waitingHold {
		left = append(left, clipped([]span{{holdPauseAt, evalNow}}, window)...)
	}

	excluded := merged(left)
	pausedNow := waitingApproval || waitingHold || openWaitCovers(f.queued[v.ID], f.busy[v.ID], evalNow)

	out := TimingView{Steps: []StepTimingView{}}
	if evalNow.Equal(start) {
		zero := int64(0)
		out.ElapsedSeconds = &zero
		if !pausedNow {
			out.ActiveStartedAt = ptr(events.Instant(start))
		}
	} else {
		active := subtract([]span{window}, excluded)
		switch {
		case pausedNow || len(active) == 0 || !active[len(active)-1].To.Equal(evalNow):
			sec := roundSeconds(total(active))
			out.ElapsedSeconds = &sec
		default:
			last := active[len(active)-1]
			sec := roundSeconds(total(active[:len(active)-1]))
			out.ElapsedSeconds = &sec
			out.ActiveStartedAt = ptr(events.Instant(last.From))
		}
	}

	paused := out.ActiveStartedAt == nil
	for _, s := range f.steps[v.ID] {
		since := s.StartedAt
		if since == nil {
			since = s.GrantedAt
		}
		if since == nil {
			continue
		}
		if s.FinishedAt != nil {
			if !s.FinishedAt.After(start) {
				continue
			}
			from := *since
			if from.Before(start) {
				from = start
			}
			dur := roundSeconds(s.FinishedAt.Sub(from))
			out.Steps = append(out.Steps, StepTimingView{
				StepRunID:       s.ID,
				Phase:           s.Phase,
				Step:            s.Step,
				State:           s.State,
				DurationSeconds: &dur,
			})
		} else if isLiveRunningStep(s.State) {
			from := *since
			if from.Before(start) {
				from = start
			}
			var startedAt *string
			if !paused {
				startedAt = ptr(events.Instant(from))
			}
			out.Steps = append(out.Steps, StepTimingView{
				StepRunID: s.ID,
				Phase:     s.Phase,
				Step:      s.Step,
				State:     s.State,
				StartedAt: startedAt,
			})
		}
	}
	return out
}

// repoP95ReleaseSeconds computes each repository's historical p95 release
// duration in whole seconds from its recent finalized releases and their
// timing facts (qits-4160).
func repoP95ReleaseSeconds(rows []store.RecentFinalizedForTimingRow, f timingFacts) map[string]*int64 {
	byRepo := map[string][]int64{}
	for _, row := range rows {
		if row.MergedAt == nil {
			continue
		}
		finish := *row.MergedAt
		t := releaseTiming{
			Start:  attemptStart(row.AttemptStartedAt, row.ID, f),
			Finish: finish,
			Queued: resolveSpans(f.queued[row.ID], finish),
			Busy:   resolveSpans(f.busy[row.ID], finish),
		}
		if row.ApprovalRequired && row.VerdictUpdatedAt != nil {
			if approved, ok := f.approved[row.ID]; ok {
				t.Person = &span{*row.VerdictUpdatedAt, approved}
			}
		}
		if sec := t.seconds(); sec != nil {
			byRepo[row.RepoID] = append(byRepo[row.RepoID], *sec)
		}
	}
	out := make(map[string]*int64, len(byRepo))
	for repoID, samples := range byRepo {
		out[repoID] = percentileSeconds(samples, p95Percentile)
	}
	return out
}

// percentileSeconds computes the continuous percentile p (0..1, matching
// PostgreSQL percentile_cont) of samples, rounded to whole seconds.
func percentileSeconds(samples []int64, p float64) *int64 {
	if len(samples) == 0 {
		return nil
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	if len(sorted) == 1 {
		v := sorted[0]
		return &v
	}
	pos := p * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	val := float64(sorted[lo]) + (pos-float64(lo))*float64(sorted[hi]-sorted[lo])
	v := int64(math.Round(val))
	return &v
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
