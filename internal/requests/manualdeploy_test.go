package requests_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

const (
	releaseRequestsPath    = ".config/qits/release-requests.yml"
	retiredManualDeployMsg = "manual-deploy in .config/qits/release-requests.yml is retired and ignored; use hold-deploy on single release requests"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type logRecorder struct {
	mu      sync.Mutex
	records []capturedLog
}

func (r *logRecorder) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	attrs := map[string]any{}
	rec.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	r.mu.Lock()
	r.records = append(r.records, capturedLog{level: rec.Level, msg: rec.Message, attrs: attrs})
	r.mu.Unlock()
	return nil
}
func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func (r *logRecorder) retiredWarnings() []capturedLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []capturedLog
	for _, rec := range r.records {
		if rec.level == slog.LevelWarn && rec.msg == retiredManualDeployMsg {
			out = append(out, rec)
		}
	}
	return out
}

func (r *logRecorder) hasWarn(msg string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.records {
		if rec.level == slog.LevelWarn && rec.msg == msg {
			return true
		}
	}
	return false
}

func assertUnheld(t *testing.T, v requests.View) {
	t.Helper()
	if v.DeployHold || v.DeployHoldBy != nil || v.DeployHoldByAgentID != nil || v.DeployHoldAt != nil || v.DeployHoldReason != nil {
		t.Fatalf("%s: want unheld, got hold=%v by=%v agent=%v at=%v reason=%v",
			v.QualifiedID, v.DeployHold, v.DeployHoldBy, v.DeployHoldByAgentID, v.DeployHoldAt, v.DeployHoldReason)
	}
}

// qits-5865: repository-level manual-deploy in .config/qits/release-requests.yml
// is retired and ignored with a warning (never holds, never refuses), while
// feature_freeze and per-request hold-deploy keep working.
func TestRetiredManualDeployIsIgnoredWithWarning(t *testing.T) {
	t.Run("Open ignores manual-deploy string, keeps feature_freeze, and warns", func(t *testing.T) {
		_, s, gh := setup(t)
		rec := &logRecorder{}
		s.Log = slog.New(rec)
		gh.SetFile(repo, releaseRequestsPath, "feature_freeze: 2\nmanual-deploy: \"stops the deployer itself; start alone\"\n")

		v := open(t, s, branch(gh, "ticket/qits-1")).Request
		assertUnheld(t, v)
		assertUnheld(t, get(t, s, v.ID))
		if v.FeatureFreeze.Threshold != 2 || v.FeatureFreeze.Source != requests.FromRepository {
			t.Fatalf("unexpected freeze: %+v", v.FeatureFreeze)
		}
		warns := rec.retiredWarnings()
		if len(warns) != 1 {
			t.Fatalf("expected 1 retired manual-deploy warning, got %d (%+v)", len(warns), warns)
		}
		if got := warns[0].attrs["repo"]; got != "qits-ci-service" {
			t.Fatalf("warning repo attr = %v, want qits-ci-service", got)
		}

		// Second branch joins; third branch queues behind frozen active request,
		// also unheld.
		open(t, s, branch(gh, "ticket/qits-2"))
		queued := open(t, s, branch(gh, "ticket/qits-3"))
		if !queued.Placement.Queued || queued.Request.State != requests.Queued {
			t.Fatalf("expected queued request past feature_freeze: %+v %s", queued.Placement, queued.Request.State)
		}
		assertUnheld(t, queued.Request)
	})

	t.Run("OpenAutomatic ignores manual-deploy and warns", func(t *testing.T) {
		_, s, gh := setup(t)
		rec := &logRecorder{}
		s.Log = slog.New(rec)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \"start alone\"\n")

		a, err := s.OpenAutomatic(ctx, repo, "main", "LOWEST", platform)
		v := asked(t, a, err, requests.Created)
		assertUnheld(t, v)
		if warns := rec.retiredWarnings(); len(warns) != 1 || warns[0].attrs["repo"] != "qits-ci-service" {
			t.Fatalf("expected 1 retired manual-deploy warning for qits-ci-service, got %+v", warns)
		}
	})

	t.Run("Move mints queued request unheld when manual-deploy is present", func(t *testing.T) {
		_, s, gh := setup(t)
		rec := &logRecorder{}
		s.Log = slog.New(rec)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \"start alone\"\n")

		first := open(t, s, branch(gh, "ticket/qits-1")).Request
		b2 := branch(gh, "ticket/qits-2")
		open(t, s, b2)
		m, err := s.Move(ctx, repo, first.ID, b2, "later", someone)
		if err != nil {
			t.Fatal(err)
		}
		assertUnheld(t, m.From)
		assertUnheld(t, m.To)
		assertUnheld(t, get(t, s, m.To.ID))
	})

	t.Run("manual-deploy true and malformed YAML do not fail and mint unheld", func(t *testing.T) {
		t.Run("boolean true", func(t *testing.T) {
			_, s, gh := setup(t)
			rec := &logRecorder{}
			s.Log = slog.New(rec)
			gh.SetFile(repo, releaseRequestsPath, "manual-deploy: true\n")

			v := open(t, s, branch(gh, "ticket/qits-1")).Request
			assertUnheld(t, v)
			if warns := rec.retiredWarnings(); len(warns) != 1 {
				t.Fatalf("expected 1 retired manual-deploy warning, got %+v", warns)
			}
		})

		t.Run("malformed yaml", func(t *testing.T) {
			_, s, gh := setup(t)
			rec := &logRecorder{}
			s.Log = slog.New(rec)
			gh.SetFile(repo, releaseRequestsPath, "manual-deploy: [\n")

			v := open(t, s, branch(gh, "ticket/qits-1")).Request
			assertUnheld(t, v)
			if !rec.hasWarn("a feature freeze does not parse") {
				t.Fatalf("expected parse warning for malformed YAML, got %+v", rec.records)
			}
		})
	})

	t.Run("absent or null manual-deploy does not warn", func(t *testing.T) {
		for name, content := range map[string]string{
			"absent file":   "",
			"feature only":  "feature_freeze: 2\n",
			"null value":    "manual-deploy: null\n",
			"empty key":     "manual-deploy:\n",
		} {
			t.Run(name, func(t *testing.T) {
				_, s, gh := setup(t)
				rec := &logRecorder{}
				s.Log = slog.New(rec)
				if content != "" {
					gh.SetFile(repo, releaseRequestsPath, content)
				}

				v := open(t, s, branch(gh, "ticket/qits-1")).Request
				assertUnheld(t, v)
				if warns := rec.retiredWarnings(); len(warns) != 0 {
					t.Fatalf("expected no retired manual-deploy warnings, got %+v", warns)
				}
			})
		}
	})

	t.Run("per-request hold-deploy still works", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \"retired\"\n")

		v := open(t, s, branch(gh, "ticket/qits-1")).Request
		assertUnheld(t, v)

		yes := true
		held, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "coordinate rollout", someone)
		if err != nil {
			t.Fatal(err)
		}
		if !held.DeployHold || text(held.DeployHoldBy) != someone.Principal || text(held.DeployHoldReason) != "coordinate rollout" {
			t.Fatalf("unexpected held state: %+v", held)
		}

		no := false
		lifted, err := s.SetDeployHold(ctx, repo, v.ID, &no, "", someone)
		if err != nil {
			t.Fatal(err)
		}
		assertUnheld(t, lifted)
	})
}
