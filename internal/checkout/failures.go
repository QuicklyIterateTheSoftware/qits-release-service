package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// failureWidth is the longest line of a failure in a step's detail, which
// clip bounds at 1000 characters; the stored failures keep longer lines.
const failureWidth = 160

// endWidth is how many bytes of a log's last lines stand in a detail beside
// the words before them, so that clip does not cut the very last ones.
const endWidth = 800

// nodeHeapWhy is why a step failed in which node reached the limit of its own
// JavaScript heap (qits-5647), and whether it ran again for that (heapAgain).
// Whether that limit was set or came from the container's memory is not known.
func nodeHeapWhy(run store.ReleaseStepRun) string {
	why := ": out of memory inside the process: node reached its own JavaScript heap limit, and no kill by the kernel was seen. " +
		"Raise the heap limit of that process or worker (--max-old-space-size, or a worker's resourceLimits). " +
		"Where none is set, node takes it from the container's memory, up to a cap, so more memory for the step may help too"
	switch {
	case run.HeapRetries > 0 && run.MemoryRetries > 0 && run.MemoryDeclaredMb != nil:
		why += fmt.Sprintf(". It ran again once, at the %d MB it declares, and ended the same way", *run.MemoryDeclaredMb)
	case run.HeapRetries > 0:
		why += ". It ran again once with the same memory and ended the same way"
	}
	return why
}

// failureNote is how a failed step's detail ends: what failed, read from its
// log (qits-4026), else the log's last 20 lines (logEnd). sum is nil when the log names
// no failure. marked are the failed assertions go test marked in it.
// Summarize redacts what it keeps, before it cuts it.
func failureNote(log string, marked failures.GoErrors) (note string, sum *failures.Summary) {
	found := failures.SummarizeWith(log, marked)
	if found.Empty() {
		return logEnd(log), nil
	}
	for i := range found.Failures {
		f := &found.Failures[i]
		f.Name, f.Output = store.Text(f.Name), store.Text(f.Output)
		for j := range f.Lines {
			f.Lines[j] = store.Text(f.Lines[j])
		}
	}
	return "; " + found.Text(failureWidth), &found
}

// logEnd quotes the last 20 lines of a log that names no failure. Passed tests
// are no reason (qits-5543): where the log ends with them, its last lines
// without them, as many as a detail holds, and the words say so.
func logEnd(log string) string {
	tail := lastLines(log, 20)
	if tail == "" {
		return ""
	}
	if _, passed := failures.WithoutPassed(tail); passed == 0 {
		return "; its log ends:\n" + tail
	}
	rest, _ := failures.WithoutPassed(log)
	tail = redact(lastLines(rest, 20))
	if tail == "" {
		return "; its log names no failed test or check, only passed tests"
	}
	for len(tail) > endWidth {
		i := strings.IndexByte(tail, '\n')
		if i < 0 {
			break
		}
		tail = tail[i+1:]
	}
	return "; its log names no failed test or check; its last lines, without those of passed tests:\n" + tail
}

// saveFailures stores what failed in the step run (nothing when sum is nil).
func (s *Service) saveFailures(ctx context.Context, id int64, sum *failures.Summary) error {
	if sum == nil {
		return nil
	}
	b, err := json.Marshal(sum)
	if err != nil {
		return err
	}
	return s.queries().SetStepFailures(ctx, store.SetStepFailuresParams{ID: id, Failures: store.JSON(b)})
}
