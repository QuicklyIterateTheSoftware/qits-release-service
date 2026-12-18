package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Learned sizing (qits-3958). A step asks for the memory it really needs,
// not the worst case its release DSL declares: a high percentile of what
// its last LearnWindow commands used, plus a margin, never more than its
// declared figure. A step with no measured command asks for its declared
// figure. Its container's limit is what it asks, so one that needs more
// than it learned is OOM-killed, or runs out of memory inside the limit
// (OutOfMemory); it then runs once more at its declared figure, charged to
// no attempt, and that raises what it learns for its next LearnRaiseRuns
// commands (qits-4007: before, one kill held it at its declared figure for
// LearnWindow commands). When that run again exits 0 its peak is recorded
// as a raise (qits-4034): the only measure of what the step really needs,
// it raises the figure for the next LearnRaiseRuns commands to that peak
// plus the margin, and is never a percentile sample (a JVM fills what the
// declared figure gives it). Before, it was lost, and the next run asked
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
	// LearnPercentile is the percentile of the window's peaks a step asks
	// for (nearest rank): with a full window, its one highest peak does not
	// count.
	LearnPercentile = 90
	// LearnRaiseRuns is how many of a step's newest commands a command
	// that ran out of memory must be among to raise the figure. Older, it
	// is forgotten.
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
// whether each ran out of memory. One that did, among the newest
// LearnRaiseRuns, counts as having needed more than its limit: as a peak
// of its limit plus the margin, which no percentile leaves out. A raise
// (qits-4034: the run again at the declared figure that exited 0) among
// the newest LearnRaiseRuns counts as a peak of its own, which no
// percentile leaves out either; at any age it is never a sample.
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
	// Each clean command's sample is its peak with the margin, rounded up:
	// that transform keeps the order of the peaks, so its percentile is
	// what the percentile of the peaks was, with the margin and rounded up.
	var samples []int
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
			if i < LearnRaiseRuns {
				floor = max(floor, int(h.PeakMb))
			}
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
			samples = append(samples, sample)
		case i < LearnRaiseRuns:
			floor = max(floor, int(h.PeakMb), withMargin(int(h.LimitMb)))
		}
	}
	if len(samples) < LearnMinRuns {
		return declared, false
	}
	slices.Sort(samples)
	rank := (len(samples)*LearnPercentile + 99) / 100
	if floor > 0 {
		floor = roundUp(withMargin(floor))
	}
	mb = min(declared, max(samples[rank-1], floor))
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
// command as a probe whatever the history holds by then.
func (s *Service) sized(ctx context.Context, r store.ReleaseRequest, run *store.ReleaseStepRun, declared int, probe bool) (int, error) {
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
	history, err := s.queries().ListStepMemory(ctx, store.ListStepMemoryParams{
		RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner, Limit: LearnWindow})
	if err != nil {
		return 0, err
	}
	mb, probing := LearnedWith(declared, history, probe)
	return mb, s.probing(ctx, run, probing)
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
// declares, so an OOM kill may be its learned figure's fault.
func underLearned(run store.ReleaseStepRun) bool {
	return run.MemoryRetries == 0 && run.MemoryMb != nil && run.MemoryDeclaredMb != nil &&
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

// ranOutOfMemory says whether the command l ran out of memory: killed by the
// kernel, or exited non-zero with an out-of-memory line in one of logs.
func ranOutOfMemory(l system.Lease, logs ...string) bool {
	if l.OOMKilled {
		return true
	}
	if l.ExitCode == nil || *l.ExitCode == 0 {
		return false
	}
	return slices.ContainsFunc(logs, OutOfMemory)
}

// outOfMemory matches what a process prints when it runs out of memory
// inside its limit, or when the kernel kills a child of the step's command
// for it (qits-3985): the JVM, Go, node, libc, and surefire's fork lost
// under it; and Measured's own line when the kernel killed any process of
// the container for its memory while the command ran (qits-4007: qrels-rr-136's
// go test binary was killed under its learned 1536 MB, "signal: killed",
// and the step failed instead of running again at its declared figure).
var outOfMemory = regexp.MustCompile(`java\.lang\.OutOfMemoryError|fatal error: runtime: out of memory|` +
	`JavaScript heap out of memory|Cannot allocate memory|std::bad_alloc|` +
	`The forked VM terminated without properly saying goodbye|` + regexp.QuoteMeta(OOMKillMarker))

// OOMKillMarker starts the line Measured prints when the container's
// memory.events counted an OOM kill while the command ran.
const OOMKillMarker = "qits-release: the kernel killed a process of the container for its memory"

// OutOfMemory says whether a step's log shows it ran out of memory.
func OutOfMemory(log string) bool { return outOfMemory.MatchString(log) }

// peakLine is the last line Measured prints: the most memory the command's
// container used at once while it ran, less its file cache, in MB.
var peakLine = regexp.MustCompile(`(?m)^qits-release: memory peak ([0-9]{1,9}) MB\s*$`)

// PeakMarker starts the line Measured prints.
const PeakMarker = "qits-release: memory peak "

// PeakOf reads the peak Measured printed, from the last line of a
// command's log.
func PeakOf(log string) (int, bool) {
	log = strings.TrimRight(log, "\n")
	last := log[strings.LastIndexByte(log, '\n')+1:]
	m := peakLine.FindStringSubmatch(last)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// MemoryTagEnv names the variable Measured gives a command's processes: a
// value of the command's own, which its children inherit, so the sampler
// tells them from the processes of the other commands in its container.
const MemoryTagEnv = "QITS_RELEASE_MEMORY_TAG"

// Measured wraps a command's script so it reports the most memory it used.
// The script runs as a file of its own (bash where the image has it, else
// sh, as qits-system runs a script) while a sampler reads the container's
// cgroup (QITS_MEMORY_CGROUP, else /sys/fs/cgroup) each second:
// memory.current less the active and inactive file cache, which the kernel
// reclaims before it kills. When the script ends, its exit code is kept and
// the peak is the log's last line. A container without a cgroup v2 memory
// file prints no peak. Where the cgroup's memory.events counted an OOM kill
// while the script ran (a child of the command, which leaves its exit code
// to its parent), the line before says so (OOMKillMarker).
//
// Commands that run at once in one container share its cgroup (qits-4007:
// before, each learned the sum of them all, and their holds counted it
// twice). So while another measured command's processes run there, a
// command's peak is its share of the container: the resident memory of the
// processes that carry its MemoryTagEnv over that of every process that
// carries one (QITS_MEMORY_PROC, else /proc). Alone, or where it cannot read
// that, it is the whole container, as before.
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
  while read -r qits_k qits_v; do
    case $qits_k in active_file|inactive_file) qits_f=$((qits_f + qits_v)) ;; esac
  done < "$qits_cg/memory.stat"
  echo $((qits_c - qits_f))
}
qits_rss() {
  grep -l -s -e "` + MemoryTagEnv + `=$1" "$qits_proc"/[0-9]*/environ 2>/dev/null | {
    qits_t=0
    while read -r qits_e; do
      read -r qits_x qits_r qits_x < "${qits_e%/environ}/statm" 2>/dev/null && qits_t=$((qits_t + qits_r))
    done
    echo "$qits_t"
  }
}
qits_share() {
  qits_a=$(qits_rss "")
  qits_o=$(qits_rss "$qits_tag")
  if [ "${qits_a:-0}" -gt "${qits_o:-0}" ]; then
    echo $(( $1 / 1024 * qits_o / qits_a * 1024 ))
  else
    echo "$1"
  fi
}
qits_peak() {
  qits_p=0
  [ -f "$qits_m/peak" ] && read -r qits_p < "$qits_m/peak"
  qits_n=$(qits_ws) || return 0
  qits_n=$(qits_share "$qits_n")
  [ "$qits_n" -gt "${qits_p:-0}" ] && echo "$qits_n" > "$qits_m/peak"
  return 0
}
qits_kills() {
  qits_k=0
  [ -r "$qits_cg/memory.events" ] || { echo 0; return 0; }
  while read -r qits_e qits_v; do
    [ "$qits_e" = oom_kill ] && qits_k=$qits_v
  done < "$qits_cg/memory.events"
  echo "$qits_k"
}
qits_k0=$(qits_kills)
qits_self=$$
( while kill -0 "$qits_self" 2>/dev/null; do qits_peak; sleep 1; done ) </dev/null >/dev/null 2>&1 &
qits_s=$!
if command -v bash >/dev/null 2>&1; then ` + MemoryTagEnv + `=$qits_tag bash "$qits_m/step"; else ` + MemoryTagEnv + `=$qits_tag sh "$qits_m/step"; fi
qits_rc=$?
kill "$qits_s" 2>/dev/null
wait "$qits_s" 2>/dev/null
qits_peak
qits_k1=$(qits_kills)
[ "$qits_k1" -gt "$qits_k0" ] 2>/dev/null && echo "` + OOMKillMarker + ` ($((qits_k1 - qits_k0)) OOM kills)" >&2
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
