package checkout

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

type stubSystem struct {
	system.System
	stepErr    error
	stepLease  system.Lease
	stepFound  bool
	endStepErr error
}

func (s *stubSystem) Step(context.Context, string) (system.Lease, bool, error) {
	if s.stepErr != nil {
		return system.Lease{}, false, s.stepErr
	}
	return s.stepLease, s.stepFound, nil
}

func (s *stubSystem) EndStep(context.Context, string, string) error {
	return s.endStepErr
}

func newTransientLogService(t0 time.Time) (*Service, *bytes.Buffer, *time.Time) {
	var buf bytes.Buffer
	now := t0
	s := &Service{
		Log: slog.New(slog.NewTextHandler(&buf, nil)),
		Now: func() time.Time { return now },
	}
	return s, &buf, &now
}

func TestTransientGraceEscalatesOnceAndResetsOnRecovery(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	s, buf, now := newTransientLogService(t0)

	const (
		infoMsg = "transient read failed"
		warnMsg = "transient read has been failing; check qits-system health"
	)

	// First failure at t=0 -> INFO, no WARN.
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, infoMsg) || strings.Contains(got, "level=WARN") {
		t.Fatalf("t=0: %s", got)
	}
	buf.Reset()

	// Still under 90s at t=89s -> INFO, no WARN.
	*now = t0.Add(89 * time.Second)
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); !strings.Contains(got, "level=INFO") || strings.Contains(got, "level=WARN") {
		t.Fatalf("t=89s: %s", got)
	}
	buf.Reset()

	// At t=90s -> escalates once to actionable WARN.
	*now = t0.Add(90 * time.Second)
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, warnMsg) {
		t.Fatalf("t=90s: %s", got)
	}
	buf.Reset()

	// Subsequent failure during the same outage -> no second WARN.
	*now = t0.Add(120 * time.Second)
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); strings.Contains(got, "level=WARN") || !strings.Contains(got, "level=INFO") {
		t.Fatalf("t=120s: %s", got)
	}
	buf.Reset()

	// Recovery resets the grace timer; a later outage starts at INFO again and escalates after 90s.
	s.transient.ok("k1")
	*now = t0.Add(130 * time.Second)
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); strings.Contains(got, "level=WARN") || !strings.Contains(got, "level=INFO") {
		t.Fatalf("new outage t=0: %s", got)
	}
	buf.Reset()

	*now = t0.Add(220 * time.Second)
	s.logTransient("k1", infoMsg, warnMsg, "error", "503")
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, warnMsg) {
		t.Fatalf("new outage t=90s: %s", got)
	}
}

func TestStepReadGraceGated(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	sys := &stubSystem{
		stepErr:    errors.New("503"),
		endStepErr: errors.New("503"),
	}
	s, buf, now := newTransientLogService(t0)
	s.System = sys

	// 1. follow -> step lease read (INFO < 90s, WARN >= 90s).
	*now = t0
	leaseID := "lease-1"
	run := store.ReleaseStepRun{ID: 1, State: apigen.ReleaseStepStateRunning.String(), LeaseID: &leaseID}
	if _, err := s.follow(ctx, store.ReleaseRequest{}, store.ReleaseVolume{}, &store.ReleaseWorktree{}, run); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a step's lease could not be read") || strings.Contains(got, "level=WARN") {
		t.Fatalf("follow t=0: %s", got)
	}
	buf.Reset()

	*now = t0.Add(90 * time.Second)
	if _, err := s.follow(ctx, store.ReleaseRequest{}, store.ReleaseVolume{}, &store.ReleaseWorktree{}, run); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a step's lease has not been readable; check nodes-control") {
		t.Fatalf("follow t=90s: %s", got)
	}
	buf.Reset()

	// 2. ending -> superseded step lease end (INFO < 90s, WARN >= 90s).
	*now = t0
	sys.stepErr = nil
	sys.stepFound = true
	sys.stepLease = system.Lease{ID: leaseID, State: system.Running}
	if _, err := s.ending(ctx, run); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a superseded step's lease could not be ended yet") || strings.Contains(got, "level=WARN") {
		t.Fatalf("ending t=0: %s", got)
	}
	buf.Reset()

	*now = t0.Add(90 * time.Second)
	if _, err := s.ending(ctx, run); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a superseded step's lease could not be ended; check nodes-control") {
		t.Fatalf("ending t=90s: %s", got)
	}
}

func TestOneShotLeaseEndHandoffsLogInfo(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	sys := &stubSystem{endStepErr: errors.New("503")}
	s, buf, _ := newTransientLogService(t0)
	s.System = sys

	// limits.go: s.end
	s.end(ctx, "lease-1", ReasonFailed)
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a step's lease could not be ended; a later pass ends it") || strings.Contains(got, "level=WARN") {
		t.Fatalf("s.end: %s", got)
	}
	buf.Reset()

	// imagebuilds.go: SystemImageBuilds.cleanup
	sb := &SystemImageBuilds{System: sys, Log: s.Log}
	sb.cleanup(ctx, "lease-img", ReasonRebuild, "")
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "an image build lease could not be ended") || strings.Contains(got, "level=WARN") {
		t.Fatalf("cleanup: %s", got)
	}
}
