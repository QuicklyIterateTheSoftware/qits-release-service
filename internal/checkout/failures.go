package checkout

import (
	"context"
	"encoding/json"

	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// failureWidth is the longest line of a failure in a step's detail, which
// clip bounds at 1000 characters; the stored failures keep longer lines.
const failureWidth = 160

// failureNote is how a failed step's detail ends: what failed, read from its
// log (qits-4026), else the log's last 20 lines. sum is nil when the log names
// no failure. Every line is redacted, as clip redacts the detail.
func failureNote(log string) (note string, sum *failures.Summary) {
	found := failures.Summarize(log)
	if found.Empty() {
		if tail := lastLines(log, 20); tail != "" {
			return "; its log ends:\n" + tail, nil
		}
		return "", nil
	}
	for i := range found.Failures {
		f := &found.Failures[i]
		f.Name = store.Text(redact(f.Name))
		for j := range f.Lines {
			f.Lines[j] = store.Text(redact(f.Lines[j]))
		}
	}
	return "; " + found.Text(failureWidth), &found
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
