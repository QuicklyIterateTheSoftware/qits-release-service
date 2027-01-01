package room

import "qits.wohlben.eu/qits-release-service/internal/store"

// Learned sizing (qits-3958). A step asks for the memory it really needs,
// not the worst case its release DSL declares: the most that one of its
// last LearnWindow commands used, plus a margin, never more than its
// declared figure. A step with no measured command asks for its declared
// figure. Its container's limit is what it asks, so one that needs more
// than it learned is OOM-killed, or runs out of memory inside the limit
// (OutOfMemory); it then runs once more at its declared figure, charged to
// no attempt, and that raises what it learns for its next LearnRaiseRuns
// commands (qits-4007: before, one kill held it at its declared figure for
// LearnWindow commands). When that run again exits 0 its peak is recorded
// as a raise (qits-4034): the only measure of what the step really needs,
// it raises the figure to that peak plus the margin while it is among the
// step's newest LearnWindow commands (qits-4369: for LearnRaiseRuns before,
// so a step whose heavy runs are rare was killed at each of them), and is
// no measured command of its own: a step with only a raise asks its
// declared figure.
const (
	// LearnWindow is how many of a step's newest measured commands it
	// learns from.
	LearnWindow = 10
	// LearnMinRuns is how many measured commands a step needs before it
	// asks for less than it declares: one, as the owner rule says (only a
	// first run asks its declared figure).
	LearnMinRuns = 1
	// LearnRaiseRuns is how many of a step's newest commands a command
	// that ran out of memory must be among to raise the figure by itself.
	// Older, only the raise it led to counts.
	LearnRaiseRuns = 5
	// LearnMarginPercent and LearnMinMarginMB are what is added to the
	// peak: the larger of the two.
	LearnMarginPercent = 25
	LearnMinMarginMB   = 256
	// learnRoundMB rounds a learned figure up, so a step's figure does not
	// move by a few MB between runs.
	learnRoundMB = 64
	// LimitBoundPercent is how much of its limit a clean command's peak
	// reaches for it to be limit-bound (qits-4007): its peak tracks the
	// limit it ran under (a JVM sizes its heap from it), so it says nothing
	// of what the step needs below that limit.
	LimitBoundPercent = 90
	// ProbePercent is the share of its limit a probe asks for (qits-4007),
	// rounded up to learnRoundMB.
	ProbePercent = 80
)

// Learned is the memory, in MB, a step that declares declared MB asks for,
// given the peaks of its newest measured commands (newest first) and
// whether each ran out of memory: the highest peak among the newest
// LearnWindow, plus the margin.
func Learned(declared int, history []store.ListStepMemoryRow) int {
	mb, _ := LearnedWith(declared, history, false)
	return mb
}

// LearnedWith is Learned for a step whose plan probes downward for its
// memory (probe, qits-4007), or does not; without the probe it answers
// what Learned answers.
func LearnedWith(declared int, history []store.ListStepMemoryRow, probe bool) (mb int, probing bool) {
	if declared <= 0 {
		return declared, false
	}
	// most is the highest sample of the clean commands: a command's peak
	// with the margin, rounded up.
	most, samples := 0, 0
	// capMB is the smallest limit of a newer clean probe; bound the limit
	// of the newest clean limit-bound command.
	floor, capMB, bound := 0, 0, 0
	probed := false
	for i, h := range history {
		if i >= LearnWindow {
			break
		}
		probed = probed || h.Probe
		switch {
		case h.Raise:
			floor = max(floor, int(h.PeakMb))
		case !h.OomKilled:
			sample := roundUp(withMargin(int(h.PeakMb)))
			if probe {
				limitBound := int(h.PeakMb)*100 >= int(h.LimitMb)*LimitBoundPercent
				if limitBound && bound == 0 {
					bound = int(h.LimitMb)
				}
				if limitBound || h.Probe {
					sample = min(sample, int(h.LimitMb))
				}
				if capMB > 0 {
					sample = min(sample, capMB)
				}
				if h.Probe && (capMB == 0 || int(h.LimitMb) < capMB) {
					capMB = int(h.LimitMb)
				}
			}
			most, samples = max(most, sample), samples+1
		case i < LearnRaiseRuns:
			floor = max(floor, int(h.PeakMb), withMargin(int(h.LimitMb)))
		}
	}
	if samples < LearnMinRuns {
		return declared, false
	}
	if floor > 0 {
		floor = roundUp(withMargin(floor))
	}
	mb = min(declared, max(most, floor))
	if !probe || probed || floor > 0 || bound == 0 || mb != bound {
		return mb, false
	}
	if at := roundUp((bound*ProbePercent + 99) / 100); at < mb {
		return at, true
	}
	return mb, false
}

// HasCleanMemorySample reports whether history contains at least LearnMinRuns
// clean (non-raise, non-OOM-killed) samples within LearnWindow.
func HasCleanMemorySample(history []store.ListStepMemoryRow) bool {
	samples := 0
	for i, h := range history {
		if i >= LearnWindow {
			break
		}
		if !h.Raise && !h.OomKilled {
			samples++
			if samples >= LearnMinRuns {
				return true
			}
		}
	}
	return false
}

func withMargin(mb int) int {
	return mb + max(mb*LearnMarginPercent/100, LearnMinMarginMB)
}

func roundUp(mb int) int {
	return (mb + learnRoundMB - 1) / learnRoundMB * learnRoundMB
}
