package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Learned sizing (qits-3958). A step asks for the memory it really needs,
// not the worst case its release DSL declares: the most its last
// LearnWindow commands used, plus a margin, never more than its declared
// figure. A step with fewer than LearnMinRuns measured commands asks for its
// declared figure. Its container's limit is what it asks, so one that needs
// more than it learned is OOM-killed, or runs out of memory inside the limit
// (OutOfMemory); it then runs once more at its declared figure, charged to
// no attempt, and that raises what it learns.
const (
	// LearnWindow is how many of a step's newest measured commands it
	// learns from.
	LearnWindow = 10
	// LearnMinRuns is how many measured commands a step needs before it
	// asks for less than it declares.
	LearnMinRuns = 3
	// LearnMarginPercent and LearnMinMarginMB are what is added to the
	// largest peak: the larger of the two.
	LearnMarginPercent = 25
	LearnMinMarginMB   = 256
	// learnRoundMB rounds a learned figure up, so a step's figure does not
	// move by a few MB between runs.
	learnRoundMB = 64
)

// Learned is the memory, in MB, a step that declares declared MB asks for,
// given the peaks of its newest measured commands (newest first) and
// whether each was OOM-killed. A killed command counts as having needed
// more than its limit: its peak is taken as its limit plus the margin.
func Learned(declared int, history []store.ListStepMemoryRow) int {
	if declared <= 0 || len(history) < LearnMinRuns {
		return declared
	}
	most := 0
	for i, h := range history {
		if i >= LearnWindow {
			break
		}
		peak := int(h.PeakMb)
		if h.OomKilled {
			peak = max(peak, withMargin(int(h.LimitMb)))
		}
		most = max(most, peak)
	}
	return min(declared, roundUp(withMargin(most)))
}

func withMargin(mb int) int {
	return mb + max(mb*LearnMarginPercent/100, LearnMinMarginMB)
}

func roundUp(mb int) int {
	return (mb + learnRoundMB - 1) / learnRoundMB * learnRoundMB
}

// sized answers the memory run asks for when its step declares declared
// MB, and records the declared figure on run. A run that was OOM-killed
// under a learned figure asks for its declared one.
func (s *Service) sized(ctx context.Context, r store.ReleaseRequest, run *store.ReleaseStepRun, declared int) (int, error) {
	if run.MemoryDeclaredMb == nil || int(*run.MemoryDeclaredMb) != declared {
		n := int32(declared)
		if err := s.queries().SetStepMemorySizing(ctx, store.SetStepMemorySizingParams{
			ID: run.ID, MemoryDeclaredMb: &n, MemoryRetries: run.MemoryRetries}); err != nil {
			return 0, err
		}
		run.MemoryDeclaredMb = &n
	}
	if run.MemoryRetries > 0 {
		return declared, nil
	}
	history, err := s.queries().ListStepMemory(ctx, store.ListStepMemoryParams{
		RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner, Limit: LearnWindow})
	if err != nil {
		return 0, err
	}
	return Learned(declared, history), nil
}

// underLearned says whether run ran under less memory than its step
// declares, so an OOM kill may be its learned figure's fault.
func underLearned(run store.ReleaseStepRun) bool {
	return run.MemoryRetries == 0 && run.MemoryMb != nil && run.MemoryDeclaredMb != nil &&
		int32(commandMB(int(*run.MemoryMb))) < *run.MemoryDeclaredMb
}

// learn records what run's command used: its peak, read from the last
// line of its log (Measured), and whether the kernel killed it. A command
// with no peak line and no kill teaches nothing.
func (s *Service) learn(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string, oomKilled bool) error {
	if run.MemoryMb == nil {
		return nil
	}
	peak, ok := PeakOf(log)
	if !ok && !oomKilled {
		return nil
	}
	limit := commandMB(int(*run.MemoryMb))
	if !ok {
		peak = limit
	}
	return s.queries().InsertStepMemory(ctx, store.InsertStepMemoryParams{
		RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner,
		PeakMb: int32(peak), LimitMb: int32(limit), OomKilled: oomKilled, StepRunID: &run.ID})
}

// outOfMemory matches what a process prints when it runs out of memory
// inside its limit, or when the kernel kills a child of the step's command
// for it (qits-3985): the JVM, Go, node, libc, and surefire's fork lost
// under it.
var outOfMemory = regexp.MustCompile(`java\.lang\.OutOfMemoryError|fatal error: runtime: out of memory|` +
	`JavaScript heap out of memory|Cannot allocate memory|std::bad_alloc|` +
	`The forked VM terminated without properly saying goodbye`)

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

// Measured wraps a command's script so it reports the most memory it used.
// The script runs as a file of its own (bash where the image has it, else
// sh, as qits-system runs a script) while a sampler reads the container's
// cgroup (QITS_MEMORY_CGROUP, else /sys/fs/cgroup) each second: memory.current less the active and inactive file
// cache, which the kernel reclaims before it kills. When the script ends,
// its exit code is kept and the peak is the log's last line. Commands that
// run at once in one container share it, so each reads the others too:
// a peak is never less than the command used. A container without a
// cgroup v2 memory file prints no peak.
func Measured(script string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	end := "QITS_STEP_" + strings.ToUpper(hex.EncodeToString(b))
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	return `qits_m=$(mktemp -d /tmp/qits-mem.XXXXXX) || { echo "qits-release: no temporary directory for the step" >&2; exit 1; }
cat > "$qits_m/step" <<'` + end + `'
` + script + end + `
qits_cg=${QITS_MEMORY_CGROUP:-/sys/fs/cgroup}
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
qits_peak() {
  qits_p=0
  [ -f "$qits_m/peak" ] && read -r qits_p < "$qits_m/peak"
  qits_n=$(qits_ws) || return 0
  [ "$qits_n" -gt "${qits_p:-0}" ] && echo "$qits_n" > "$qits_m/peak"
  return 0
}
qits_self=$$
( while kill -0 "$qits_self" 2>/dev/null; do qits_peak; sleep 1; done ) </dev/null >/dev/null 2>&1 &
qits_s=$!
if command -v bash >/dev/null 2>&1; then bash "$qits_m/step"; else sh "$qits_m/step"; fi
qits_rc=$?
kill "$qits_s" 2>/dev/null
wait "$qits_s" 2>/dev/null
qits_peak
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
	ctx, cancel := context.WithTimeout(ctx, maxLogRead)
	defer cancel()
	after, last := "", ""
	for range maxPeakPages {
		p, err := s.System.LogPage(ctx, leaseID, after)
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
	if !ok || !s.seekable(leaseID) {
		return ""
	}
	at, err := s.logEnd(ctx, leaseID, from)
	if err != nil {
		return ""
	}
	p, err := s.System.LogPage(ctx, leaseID, strconv.FormatInt(at, 10))
	if err != nil || p.Truncated {
		return ""
	}
	return p.Text
}
