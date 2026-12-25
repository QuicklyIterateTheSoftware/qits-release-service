package shutdown_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/shutdown"
)

// records keeps each record's level and attributes.
type records struct {
	levels []slog.Level
	attrs  []map[string]string
}

func (r *records) Enabled(context.Context, slog.Level) bool { return true }

func (r *records) Handle(_ context.Context, rec slog.Record) error {
	m := map[string]string{"msg": rec.Message}
	rec.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	r.levels = append(r.levels, rec.Level)
	r.attrs = append(r.attrs, m)
	return nil
}

func (r *records) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *records) WithGroup(string) slog.Handler      { return r }

// The shutdown's own cancellation is INFO; every other error, and a
// cancellation while the process lives, is ERROR (qits-5238).
func TestLog(t *testing.T) {
	ended, end := context.WithCancel(context.Background())
	end()
	live := context.Background()
	cases := []struct {
		name string
		life context.Context
		ctx  context.Context
		err  error
		want slog.Level
	}{
		{"the shutdown cancelled the pass", ended, live, context.Canceled, slog.LevelInfo},
		{"a client went away while the process lives", live, ended, context.Canceled, slog.LevelError},
		{"another error during the shutdown", ended, live, errors.New("the githost did not answer"), slog.LevelError},
		{"no lifetime", nil, ended, context.Canceled, slog.LevelError},
		{"a wrapped cancellation during the shutdown", ended, live, fmt.Errorf("a pass: %w", context.Canceled), slog.LevelInfo},
		{"a wrapper dropped the cancellation, the call's ctx ended with the process", ended, ended, fmt.Errorf("githost: %v", context.Canceled), slog.LevelInfo},
		{"a call on the process's lifetime itself", ended, nil, context.Canceled, slog.LevelInfo},
	}
	if shutdown.Stopping(ended, ended, nil) {
		t.Fatal("a pass that did not fail is no shutdown")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &records{}
			shutdown.Log(slog.New(r), c.life, c.ctx, c.err, "a pass failed", "request", "qits-rr-1", "error", c.err)
			if len(r.levels) != 1 {
				t.Fatalf("records = %d, want 1", len(r.levels))
			}
			if r.levels[0] != c.want {
				t.Fatalf("level = %v, want %v", r.levels[0], c.want)
			}
			a := r.attrs[0]
			if a["msg"] != "a pass failed" || a["request"] != "qits-rr-1" || a["error"] != c.err.Error() {
				t.Fatalf("attributes = %v", a)
			}
			if reason, ok := a["reason"]; (c.want == slog.LevelInfo) != ok || (ok && reason != "shutdown") {
				t.Fatalf("reason = %q (present %v)", reason, ok)
			}
			if got := shutdown.Stopping(c.life, c.ctx, c.err); got != (c.want == slog.LevelInfo) {
				t.Fatalf("Stopping = %v", got)
			}
		})
	}
}
