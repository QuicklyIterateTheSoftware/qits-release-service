package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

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
// declared figure. Before, it was lost, and the next run asked
// only a quarter more than the figure it was killed under, and was killed
// again.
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
// LearnWindow, plus the margin. A light run (a cached build) never lowers
// it while a heavy one is in the window (qits-4369: the 90th percentile
// before left a window's one heavy run out). One that ran out of memory,
// among the newest LearnRaiseRuns, counts as having needed more than its
// limit: as a peak of its limit plus the margin. A raise (qits-4034: the
// run again at the declared figure that exited 0) counts as a peak too.
func Learned(declared int, history []store.ListStepMemoryRow) int {
	mb, _ := LearnedWith(declared, history, false)
	return mb
}

// LearnedWith is Learned for a step whose plan probes downward for its
// memory (probe, qits-4007), or does not; without the probe it answers
// what Learned answers. With it, a clean command teaches no more than its
// limit when it is limit-bound or a probe (it proved that limit was
// enough), and a clean probe caps every older clean command likewise: the
// commands before it ran under more, and a limit-bound one's peak tracked
// that. A step whose figure is the limit of its newest clean limit-bound
// command then asks a probe figure (probing true): ProbePercent of that
// limit, when no probe ran among its newest LearnWindow commands (a probe
// that ran out of memory forbids another while it is among them, and one
// that exited 0 is a sample like any other) and no kill or raise holds its
// figure up. A probe that runs out of memory runs again at its declared
// figure, as any command under a learned one does (underLearned).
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

func withMargin(mb int) int {
	return mb + max(mb*LearnMarginPercent/100, LearnMinMarginMB)
}

func roundUp(mb int) int {
	return (mb + learnRoundMB - 1) / learnRoundMB * learnRoundMB
}

// sized answers the memory run asks for when its step declares declared
// MB, and records the declared figure on run. A run that was OOM-killed
// under a learned figure asks for its declared one. probe says whether the
// plan of run's commit probes downward (qits-4007): a run that asks a
// probe figure says so on itself (memory_probe), so learn records its
// command as a probe whatever the history holds by then. For `publish/app
// bundle` (qits-5664), learned memory applies only when a kept bundle of
// appFold is known to sit on volume v; otherwise the step builds the app
// itself and asks its declared figure.
func (s *Service) sized(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, run *store.ReleaseStepRun, declared int, probe bool, appFold string) (int, error) {
	if run.MemoryDeclaredMb == nil || int(*run.MemoryDeclaredMb) != declared {
		n := int32(declared)
		if err := s.queries().SetStepMemorySizing(ctx, store.SetStepMemorySizingParams{
			ID: run.ID, MemoryDeclaredMb: &n, MemoryRetries: run.MemoryRetries}); err != nil {
			return 0, err
		}
		run.MemoryDeclaredMb = &n
	}
	if run.MemoryRetries > 0 {
		return declared, s.probing(ctx, run, false)
	}
	if run.HeapRetries > 0 && run.MemoryMb != nil {
		// Node ran out of its own heap at the declared figure: again with the
		// same memory (qits-5647).
		return commandMB(int(*run.MemoryMb)), nil
	}
	if isAppBundle(*run) {
		kept, err := s.keptAppBundle(ctx, r, v, appFold)
		if err != nil {
			return 0, err
		}
		if !kept {
			return declared, s.probing(ctx, run, false)
		}
	}
	history, err := s.queries().ListStepMemory(ctx, store.ListStepMemoryParams{
		RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner, Limit: LearnWindow})
	if err != nil {
		return 0, err
	}
	mb, probing := LearnedWith(declared, history, probe)
	return mb, s.probing(ctx, run, probing)
}

// isAppBundle says whether run is the platform's `publish/app bundle` step.
func isAppBundle(run store.ReleaseStepRun) bool {
	return run.Phase == string(dsl.Publish) && run.Step == dsl.AppBundleStep && run.Owner == string(dsl.OwnerPlatform)
}

// keptAppBundle says whether volume v is known to hold a kept bundle of
// fold (qits-5664): QITS_APP_FOLD names fold, v was held at a known time on
// a known target, the newest `build/keep app bundle` step that ran for r
// ran on v since it was held, succeeded for that very fold, and its stored
// log says it kept the app (not that dist/ was missing). Anything unknown
// answers false, so `publish/app bundle` asks its declared memory.
func (s *Service) keptAppBundle(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, fold string) (bool, error) {
	if fold == "" || v.HeldAt == nil || v.TargetID == nil {
		return false, nil
	}
	runs, err := s.queries().ListStepRuns(ctx, r.ID)
	if err != nil {
		return false, err
	}
	for _, o := range runs {
		if o.Phase != string(dsl.Build) || o.Step != dsl.AppKeepStep || o.Owner != string(dsl.OwnerPlatform) {
			continue
		}
		if o.OwnerRef == nil && o.LeaseID == nil {
			// Never ran (queued, skipped, or kept by a replan from an earlier run).
			continue
		}
		// The newest run of `keep app bundle` that touched the volume
		// (app-keep.sh removes $QITS_RELEASE_ROOT/bundle first).
		if o.State != apigen.ReleaseStepStateSucceeded.String() || o.Sha != fold {
			return false, nil
		}
		done := o.UpdatedAt
		if o.FinishedAt != nil {
			done = *o.FinishedAt
		}
		if done.Before(*v.HeldAt) || o.StartedAt != nil && o.StartedAt.Before(*v.HeldAt) {
			return false, nil
		}
		if o.TargetID == nil || *o.TargetID != *v.TargetID {
			return false, nil
		}
		log, err := s.queries().GetStepLog(ctx, o.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if log.Attempt != nil && *log.Attempt != o.Attempt {
			return false, nil
		}
		return strings.Contains(log.Text, "qits-release: kept the app built from "+fold+" for its release"), nil
	}
	return false, nil
}

// appBundleBuiltUnkept says whether run is `publish/app bundle` that built
// the app because no kept bundle of the fold could be used (another volume,
// an older fold, or changes beyond the version). Such a run asks its
// declared figure (sized), so its build peak is no figure for a run that
// only copies a kept bundle (qits-5664). A build whose kept bundle held its
// old version still teaches: sized cannot tell that before the step runs.
func appBundleBuiltUnkept(run store.ReleaseStepRun, log string) bool {
	if !isAppBundle(run) {
		return false
	}
	const prefix = "qits-release: building the app from the release commit: "
	_, rest, ok := strings.Cut(log, prefix)
	return ok && !strings.HasPrefix(rest, "the app holds the version it was built with")
}

// probing records on run whether it asks a probe figure (qits-4007).
func (s *Service) probing(ctx context.Context, run *store.ReleaseStepRun, probe bool) error {
	if run.MemoryProbe == probe {
		return nil
	}
	if err := s.queries().SetStepMemoryProbe(ctx, store.SetStepMemoryProbeParams{ID: run.ID, MemoryProbe: probe}); err != nil {
		return err
	}
	run.MemoryProbe = probe
	return nil
}

// memoryProbe says whether the plan of r's repository at sha probes
// downward for its steps' memory (qits-4007). A plan that cannot be read
// probes nothing: the step asks what it learned, as without the probe.
func (s *Service) memoryProbe(ctx context.Context, r store.ReleaseRequest, sha string) bool {
	plan, err := s.planOf(ctx, r, sha)
	return err == nil && plan.MemoryProbe
}

// underLearned says whether run ran under less memory than its step
// declares, so an OOM kill, or node out of its heap, may be its learned
// figure's fault. One that ran again for node's heap has had its one repeat
// (qits-5647).
func underLearned(run store.ReleaseStepRun) bool {
	return run.MemoryRetries == 0 && run.HeapRetries == 0 && run.MemoryMb != nil && run.MemoryDeclaredMb != nil &&
		int32(commandMB(int(*run.MemoryMb))) < *run.MemoryDeclaredMb
}

// learn records what run's command used: its peak, read from the last
// line of its log (Measured), and whether it ran out of memory, or whether
// it is a raise (qits-4034: it ran again at its declared figure after it
// ran out of memory under a learned one, and exited 0), or a probe
// (qits-4007: sized marked the run, and it has not run again since). A command with no
// peak line that did not run out teaches nothing; the caller asks only for
// a command that exited 0 or ran out of memory (qits-4007: a command that
// failed early, superseded or broken, used less than the step needs).
func (s *Service) learn(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string, oomKilled, raise bool) error {
	if run.MemoryMb == nil {
		return nil
	}
	return recordPeak(ctx, s.queries(), store.InsertStepMemoryParams{
		RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner,
		LimitMb: int32(commandMB(int(*run.MemoryMb))), StepRunID: &run.ID, Raise: raise,
		Probe: run.MemoryProbe && run.MemoryRetries == 0 && !raise}, log, oomKilled)
}

// recordPeak records one measured command under p's step, which ran under
// p.LimitMb: the peak Measured printed last in log, and whether it ran out
// of memory, then at its limit when it printed none. One with no peak line
// that did not run out records nothing, and so does a raise (p.Raise,
// qits-4034) with none: its limit says nothing of what it needed.
func recordPeak(ctx context.Context, q *store.Queries, p store.InsertStepMemoryParams, log string, oomKilled bool) error {
	if strings.Contains(log, "\nQITS_IMAGE_SHARED_BUILD=1\n") {
		// It built in the node's shared builder: its container used next to
		// nothing, which is no figure for a build of its own (qits-5447). What it was made
		// from is unpacked ahead of time in the builders (qits-5760).
		return imagebuilder.NoteBases(ctx, q, log, time.Now())
	}
	peak, ok := PeakOf(log)
	if !ok && (!oomKilled || p.Raise) {
		return nil
	}
	if !ok {
		peak = int(p.LimitMb)
	}
	p.PeakMb, p.OomKilled = int32(peak), oomKilled
	return q.InsertStepMemory(ctx, p)
}

// ranOutOfMemory says whether the command l failed for want of memory: killed
// by the kernel, or exited non-zero with an out-of-memory line in one of logs.
// One that exited 0 did not, though the kernel killed a process of its
// container (qits-5462): it passed, and lostToMemory says what it teaches.
// Node out of its own heap is none of it: heapAgain answers that.
func ranOutOfMemory(l system.Lease, logs ...string) bool {
	if l.ExitCode != nil && *l.ExitCode == 0 {
		return false
	}
	return l.OOMKilled || l.ExitCode != nil && slices.ContainsFunc(logs, outOfMemory.MatchString)
}

// lostToMemory says whether the kernel killed a process of the container for
// its memory while the command l ran, whatever it exited with: its limit was
// too small, so its step asks for more next time.
func lostToMemory(l system.Lease, log string) bool {
	return l.OOMKilled || strings.Contains(log, OOMKillMarker)
}

// brokenByKill says whether run's attempt was found broken by an
// out-of-memory kill (qits-5462, testRead.broken). A finding from before the
// attempt started is an earlier attempt's, left by a process of an older
// version, which does not clear it.
func brokenByKill(run store.ReleaseStepRun) bool {
	return run.MemoryBrokenAt != nil && run.StartedAt != nil && !run.MemoryBrokenAt.Before(*run.StartedAt)
}

// mayEndBroken says whether run's command may be ended early once a kill broke
// it: only under a learned figure, as only then there is more memory to repeat
// it with, and never one that may have pushed part of its output.
func mayEndBroken(run store.ReleaseStepRun) bool { return underLearned(run) && !publishes(run) }

// ReasonBroken ends the command of a step an out-of-memory kill broke.
const ReasonBroken = "the kernel killed a process of it for its memory, and it went on broken; it runs again with more"

// endingBroken is the detail of a step whose command was told to end for
// ReasonBroken and is not gone yet.
const endingBroken = "The kernel killed a process of it for its memory, and then a test failed or its log stood still. " +
	"Its command is ended; it then runs again at the memory it declares."

// endBroken ends the running command of a step an out-of-memory kill broke
// (qits-5462): a killed test Postgres otherwise fails or holds up every test
// after it, for many minutes, before the step runs again. The step stays
// RUNNING until the command is gone (rerunBroken): it still holds its memory
// and ports. An end that fails is asked again on the next pass, and so is one
// that did not land.
func (s *Service) endBroken(ctx context.Context, run store.ReleaseStepRun) error {
	told := text(run.Detail) == endingBroken
	if !told {
		// Read before the end, which may take the log with it.
		read, readErr := s.readLog(ctx, *run.LeaseID)
		if err := s.keepLog(ctx, run, *run.LeaseID, read.Whole, readErr); err != nil {
			return err
		}
		s.keepTests(ctx, run, read)
	}
	if err := s.System.EndStep(ctx, *run.LeaseID, ReasonBroken); err != nil {
		s.log().Warn("a step broken by an out-of-memory kill could not be ended; the next pass tries again", "step run", run.ID, "error", err)
		return nil
	}
	if told {
		return nil
	}
	s.log().Info("a step broken by an out-of-memory kill is ended", "request", run.RequestID, "step run", run.ID, "memory", *run.MemoryMb)
	run.Detail = ptr(endingBroken)
	return s.saveStep(ctx, run)
}

// rerunBroken runs a step again that an out-of-memory kill broke, once its
// command is gone, ended by endBroken or by itself without a verdict.
func (s *Service) rerunBroken(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) error {
	// Gone with its node, its request moves, as for any lost step (lost).
	if s.wasMoved(run.RequestID) {
		return nil
	}
	if moved, err := s.lostRequest(ctx, run.RequestID); err != nil || moved {
		return err
	}
	// It printed no peak: it teaches that its limit was too small.
	if err := s.learn(ctx, r, run, "", true, false); err != nil {
		s.log().Warn("a step's memory peak was not recorded", "step run", run.ID, "error", err)
	}
	return s.moreMemory(ctx, run, *run.LeaseID, ReasonBroken, "went on broken after the kernel killed a process of it for its memory")
}

// moreMemory runs a step again that ran out of memory under its learned
// figure: once more, at its declared one, charged to no attempt (lost). It
// ends the lease its command ran under; how says what became of the attempt.
func (s *Service) moreMemory(ctx context.Context, run store.ReleaseStepRun, leaseID, reason, how string) error {
	if err := s.queries().SetStepMemorySizing(ctx, store.SetStepMemorySizingParams{
		ID: run.ID, MemoryDeclaredMb: run.MemoryDeclaredMb, MemoryRetries: run.MemoryRetries + 1}); err != nil {
		return err
	}
	s.end(ctx, leaseID, reason)
	run.MemoryRetries++
	run.Detail = ptr(fmt.Sprintf("Attempt %d %s under the %d MB it learned; it runs again at the %d MB it declares.",
		run.Attempt, how, *run.MemoryMb, *run.MemoryDeclaredMb))
	return s.again(ctx, run)
}

// outOfMemory matches what a process prints when it runs out of memory
// inside its limit, or when the kernel kills a child of the step's command
// for it (qits-3985): the JVM, Go, libc, and surefire's fork lost
// under it; and Measured's own line when the kernel killed any process of
// the container for its memory while the command ran (qits-4007: qrels-rr-136's
// go test binary was killed under its learned 1536 MB, "signal: killed",
// and the step failed instead of running again at its declared figure).
var outOfMemory = regexp.MustCompile(`java\.lang\.OutOfMemoryError|fatal error: runtime: out of memory|` +
	`Cannot allocate memory|std::bad_alloc|` +
	`The forked VM terminated without properly saying goodbye|` + regexp.QuoteMeta(OOMKillMarker))

// OOMKillMarker starts the line Measured prints when the container's
// memory.events counted an OOM kill while the command ran: within about a
// second of the kill (qits-5462), and once more when the command ended.
const OOMKillMarker = "qits-release: the kernel killed a process of the container for its memory"

// OtherProcessesMarker starts the line printed when an OOM kill occurred and
// non-step processes were holding memory in the container (qits-5884).
const OtherProcessesMarker = "qits-release: other processes in the container: "

// LingeringMarker starts the line the step daemon prints when it stops
// processes a step left behind (qits-5884).
const LingeringMarker = "qits-release: stopped lingering processes: "

// OtherProcessesOf reads the largest non-step processes reported after an OOM
// kill from log, or "" if none was reported.
func OtherProcessesOf(log string) string {
	for log != "" {
		i := strings.LastIndexByte(log, '\n')
		line := strings.TrimSpace(log[i+1:])
		if rest, ok := strings.CutPrefix(line, OtherProcessesMarker); ok {
			return strings.TrimSpace(rest)
		}
		if i < 0 {
			break
		}
		log = log[:i]
	}
	return ""
}

// OutOfMemory says whether an image build's log shows it ran out of memory,
// node's heap included: a build runs again at its declared figure for that too.
func OutOfMemory(log string) bool {
	return outOfMemory.MatchString(log) || strings.Contains(log, "JavaScript heap out of memory")
}

// heapAgain runs a step again in which node reached its own heap limit
// (qits-5647): once in all, whatever made it run again before or would after.
// Without a limit of its own node takes one from the container's memory, so a
// step that ran below its declared figure runs again at that, and counts as a
// repeat for its memory too (raise). Any other runs again with the same memory.
// The counts are written with the state (UpdateStepRun): a process that stops
// here leaves the step without both or with both.
func (s *Service) heapAgain(ctx context.Context, run store.ReleaseStepRun) error {
	how := "It runs again once, with the same memory."
	if underLearned(run) {
		how = fmt.Sprintf("It had the %d MB it learned; it runs again once, at the %d MB it declares.", commandMB(int(*run.MemoryMb)), *run.MemoryDeclaredMb)
		run.MemoryRetries++
	}
	run.HeapRetries++
	run.Detail = ptr(fmt.Sprintf("Attempt %d ran out of memory inside the process: node reached its own JavaScript heap limit. %s", run.Attempt, how))
	return s.again(ctx, run)
}

// repeatsForMemory is how often run ran again for its memory or node's heap. A
// repeat for the heap at the declared figure is counted as both (heapAgain).
func repeatsForMemory(run store.ReleaseStepRun) int32 {
	return max(run.MemoryRetries, run.HeapRetries)
}

// mayHeapAgain says whether run may run again for node's heap: it never ran
// again for its memory, its tests or node's heap before.
func mayHeapAgain(run store.ReleaseStepRun) bool {
	return run.HeapRetries == 0 && run.MemoryRetries == 0 && run.TestRetries == 0
}

// peakLine is the last line Measured prints: the most memory the command's
// container used at once while it ran, less its file cache, in MB.
var peakLine = regexp.MustCompile(`(?m)^qits-release: memory peak ([0-9]{1,9}) MB\s*$`)

// PeakMarker starts the line Measured prints.
const PeakMarker = "qits-release: memory peak "

// PeakOf reads the peak Measured printed, from the last line of a
// command's log (ignoring known qits-release footer lines appended after it).
func PeakOf(log string) (int, bool) {
	log = strings.TrimRight(log, "\n")
	for log != "" {
		i := strings.LastIndexByte(log, '\n')
		last := log[i+1:]
		if strings.HasPrefix(last, LingeringMarker) || strings.HasPrefix(last, OtherProcessesMarker) {
			if i < 0 {
				return 0, false
			}
			log = log[:i]
			continue
		}
		m := peakLine.FindStringSubmatch(last)
		if m == nil {
			return 0, false
		}
		n, err := strconv.Atoi(m[1])
		return n, err == nil
	}
	return 0, false
}

// MemoryTagEnv names the variable Measured gives a command's processes: a
// value of the command's own, which its children inherit, so the sampler
// tells them from the processes of the other commands in its container. One
// started with an environment of its own is told by its parent (Measured).
const MemoryTagEnv = "QITS_RELEASE_MEMORY_TAG"

// Measured wraps a command's script so it reports the most memory it used.
// The script runs as a file of its own (bash where the image has it, else
// sh, as internal/nodehome runs a script) while a sampler reads the container's
// cgroup (QITS_MEMORY_CGROUP, else /sys/fs/cgroup) each second:
// memory.current less the active and inactive file cache, which the kernel
// reclaims before it kills. When the script ends, its exit code is kept and
// the peak is the log's last line. A container without a cgroup v2 memory
// file prints no peak. Where the cgroup's memory.events counted an OOM kill
// while the script ran (a child of the command, which leaves its exit code
// to its parent), the line before says so (OOMKillMarker). The sampler says it
// too, as soon as it sees one (qits-5462): a command that lost its test
// database can go on for many minutes. It writes to the script's stderr on a
// descriptor of its own, which nothing it starts inherits: its last sleep
// outlives it, and would hold the log open. It is gone before the closing lines.
//
// Commands that run at once in one container share its cgroup (qits-4007:
// before, each learned the sum of them all, and their holds counted it
// twice). So while another measured command's processes run there, a
// command's peak is the container's memory less the others' share of it, by
// the resident memory of every process (QITS_MEMORY_PROC, else /proc). A
// process is the command's whose MemoryTagEnv it carries or, carrying none,
// whose process started it (qits-4369: BuildKit gives a RUN step an
// environment of its own, so a native-image build's 2.5 GiB was nobody's,
// its command learned 313 MB, and it was killed under 832 MB the next time
// it ran alone). A process of no command counts for each of them. Alone, or
// where it cannot read that, it is the whole container, as before.
func Measured(script string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	tag := strings.ToUpper(hex.EncodeToString(b))
	end := "QITS_STEP_" + tag
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	return `qits_m=$(mktemp -d /tmp/qits-mem.XXXXXX) || { echo "qits-release: no temporary directory for the step" >&2; exit 1; }
cat > "$qits_m/step" <<'` + end + `'
` + script + end + `
qits_cg=${QITS_MEMORY_CGROUP:-/sys/fs/cgroup}
qits_proc=${QITS_MEMORY_PROC:-/proc}
qits_tag=` + tag + `
qits_ws() {
  qits_c=
  [ -r "$qits_cg/memory.stat" ] || return 1
  read -r qits_c < "$qits_cg/memory.current" 2>/dev/null || return 1
  qits_f=0
  while read -r qits_wk qits_wv; do
    case $qits_wk in active_file|inactive_file) qits_f=$((qits_f + qits_wv)) ;; esac
  done < "$qits_cg/memory.stat"
  qits_w=$((qits_c - qits_f))
}
qits_share() {
  qits_w=$1
  grep -q -s -e "` + MemoryTagEnv + `=" "$qits_proc"/[0-9]*/environ 2>/dev/null || return 0
  (
    qits_w=$1
    for qits_e in $(grep -l -s -e "` + MemoryTagEnv + `=" "$qits_proc"/[0-9]*/environ 2>/dev/null); do
      qits_e=${qits_e%/environ}
      eval "qits_own_${qits_e##*/}=other"
    done
    for qits_e in $(grep -l -s -e "` + MemoryTagEnv + `=$qits_tag" "$qits_proc"/[0-9]*/environ 2>/dev/null); do
      qits_e=${qits_e%/environ}
      eval "qits_own_${qits_e##*/}=mine"
    done
    qits_pids=
    for qits_e in "$qits_proc"/[0-9]*; do
      read -r qits_x 2>/dev/null < "$qits_e/stat" || continue
      set -- ${qits_x##*) }
      [ $# -ge 22 ] || continue
      qits_e=${qits_e##*/}
      qits_pids="$qits_pids $qits_e"
      eval "qits_up_$qits_e=$2 qits_res_$qits_e=${22}"
    done
    qits_t=0 qits_o=0
    for qits_e in $qits_pids; do
      qits_x=$qits_e qits_v= qits_n=0
      while [ "${qits_x:-0}" -gt 0 ] && [ "$qits_n" -lt 64 ]; do
        eval "qits_v=\${qits_own_$qits_x:-}"
        [ -z "$qits_v" ] || break
        eval "qits_x=\${qits_up_$qits_x:-0}"
        qits_n=$((qits_n + 1))
      done
      eval "qits_own_$qits_e=${qits_v:-nobody} qits_r=\$qits_res_$qits_e"
      qits_t=$((qits_t + qits_r))
      [ "$qits_v" != other ] || qits_o=$((qits_o + qits_r))
    done
    if [ "$qits_o" -gt 0 ]; then
      echo $((qits_w / 1024 * (qits_t - qits_o) / qits_t * 1024))
    else
      echo "$qits_w"
    fi
  ) > "$qits_m/share"
  if read -r qits_sn < "$qits_m/share" 2>/dev/null && [ -n "$qits_sn" ]; then
    qits_w=$qits_sn
  fi
  return 0
}
qits_others() {
  (
    qits_pg=$(getconf PAGESIZE 2>/dev/null || echo 4096)
    for qits_e in $(grep -l -s -e "` + MemoryTagEnv + `=" "$qits_proc"/[0-9]*/environ 2>/dev/null); do
      qits_e=${qits_e%/environ}
      eval "qits_own_${qits_e##*/}=other"
    done
    for qits_e in $(grep -l -s -e "` + MemoryTagEnv + `=$qits_tag" "$qits_proc"/[0-9]*/environ 2>/dev/null); do
      qits_e=${qits_e%/environ}
      eval "qits_own_${qits_e##*/}=mine"
    done
    eval "qits_own_$qits_self=mine"
    qits_pids=
    for qits_e in "$qits_proc"/[0-9]*; do
      read -r qits_x 2>/dev/null < "$qits_e/stat" || continue
      set -- ${qits_x##*) }
      [ $# -ge 22 ] || continue
      qits_e=${qits_e##*/}
      qits_pids="$qits_pids $qits_e"
      eval "qits_up_$qits_e=$2 qits_res_$qits_e=${22}"
    done
    for qits_e in $qits_pids; do
      [ "$qits_e" != 1 ] || continue
      qits_x=$qits_e qits_v= qits_n=0
      while [ "${qits_x:-0}" -gt 0 ] && [ "$qits_n" -lt 64 ]; do
        eval "qits_v=\${qits_own_$qits_x:-}"
        [ -z "$qits_v" ] || break
        eval "qits_x=\${qits_up_$qits_x:-0}"
        qits_n=$((qits_n + 1))
      done
      [ "$qits_v" != mine ] || continue
      eval "qits_r=\$qits_res_$qits_e"
      qits_mb=$((qits_r * qits_pg / 1048576))
      [ "$qits_mb" -ge 1 ] || continue
      read -r qits_x 2>/dev/null < "$qits_proc/$qits_e/stat" || continue
      qits_nm=${qits_x#*(}
      qits_nm=${qits_nm%)*}
      printf '%d\t%s\n' "$qits_mb" "$qits_nm"
    done
  ) | sort -rn | head -n 5 | {
    qits_out=
    while IFS='	' read -r qits_mb qits_nm; do
      [ -n "$qits_nm" ] || continue
      if [ -n "$qits_out" ]; then qits_out="$qits_out, $qits_nm $qits_mb MB"; else qits_out="$qits_nm $qits_mb MB"; fi
    done
    printf '%s' "$qits_out"
  }
}
qits_peak() {
  qits_p=0
  [ -f "$qits_m/peak" ] && read -r qits_p < "$qits_m/peak"
  qits_ws || return 0
  qits_share "$qits_w"
  [ "$qits_w" -gt "${qits_p:-0}" ] && echo "$qits_w" > "$qits_m/peak"
  return 0
}
qits_kills() {
  qits_k=0
  [ -r "$qits_cg/memory.events" ] || return 0
  while read -r qits_ke qits_kv; do
    [ "$qits_ke" = oom_kill ] && qits_k=$qits_kv
  done < "$qits_cg/memory.events"
  return 0
}
qits_tell() {
  qits_kills
  [ "$qits_k" -gt "$qits_told" ] 2>/dev/null || return 0
  qits_told=$qits_k
  echo "` + OOMKillMarker + ` ($((qits_k - qits_k0)) OOM kills so far)" >&3
}
qits_kills
qits_k0=$qits_k
qits_told=$qits_k0
qits_self=$$
: > "$qits_m/run"
( qits_sl=; trap 'trap "" TERM INT; [ -n "$qits_sl" ] && kill "$qits_sl" 2>/dev/null; wait 2>/dev/null; exit 0' TERM INT; while [ -f "$qits_m/run" ] && kill -0 "$qits_self" 2>/dev/null; do qits_peak 3>&-; qits_tell; [ -f "$qits_m/run" ] || break; sleep 1 3>&- & qits_sl=$!; [ -f "$qits_m/run" ] || { kill "$qits_sl" 2>/dev/null; wait "$qits_sl" 2>/dev/null; break; }; wait "$qits_sl" 2>/dev/null; qits_sl=; done ) </dev/null 3>&2 >/dev/null 2>&1 &
qits_s=$!
if command -v bash >/dev/null 2>&1; then ` + MemoryTagEnv + `=$qits_tag bash "$qits_m/step"; else ` + MemoryTagEnv + `=$qits_tag sh "$qits_m/step"; fi
qits_rc=$?
rm -f "$qits_m/run"
kill "$qits_s" 2>/dev/null
wait "$qits_s" 2>/dev/null
qits_peak
qits_kills
qits_k1=$qits_k
if [ "$qits_k1" -gt "$qits_k0" ] 2>/dev/null; then
  echo "` + OOMKillMarker + ` ($((qits_k1 - qits_k0)) OOM kills)" >&2
  qits_o=$(qits_others)
  [ -n "$qits_o" ] && echo "` + OtherProcessesMarker + `$qits_o" >&2
fi
if [ -f "$qits_m/peak" ]; then
  read -r qits_p < "$qits_m/peak"
  echo "` + PeakMarker + `$(( (qits_p + 1048575) / 1048576 )) MB" >&2
fi
rm -rf -- "$qits_m"
exit "$qits_rc"
`
}

// maxPeakPages is the most log pages lastPage follows for a peak.
const maxPeakPages = maxLogPages

// lastPage reads the last page of a command's log, where Measured's peak
// line is: following its pages, at most maxPeakPages, or seeking to its end
// where it can (logEnd); "" when it cannot. Only what the step learns
// depends on it, never its verdict.
func (s *Service) lastPage(ctx context.Context, leaseID string) string {
	return lastPageOf(ctx, s.System, leaseID)
}

// lastPageOf is lastPage, read through sys.
func lastPageOf(ctx context.Context, sys system.System, leaseID string) string {
	ctx, cancel := context.WithTimeout(ctx, maxLogRead)
	defer cancel()
	after, last := "", ""
	for range maxPeakPages {
		p, err := sys.LogPage(ctx, leaseID, after)
		if err != nil {
			return ""
		}
		if p.Text != "" {
			last = p.Text
		}
		if !p.Truncated || p.Next == "" || p.Next == after {
			return last
		}
		after = p.Next
	}
	from, ok := byteCursor(after)
	if !ok || !seekableOf(sys, leaseID) {
		return ""
	}
	at, err := logEndOf(ctx, sys, leaseID, from)
	if err != nil {
		return ""
	}
	p, err := sys.LogPage(ctx, leaseID, strconv.FormatInt(at, 10))
	if err != nil || p.Truncated {
		return ""
	}
	return p.Text
}
