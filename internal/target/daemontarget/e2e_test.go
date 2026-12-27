package daemontarget_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The real step daemon against the door: a step runs once, exits 3, and
// its log reads "hi".
func TestTheStepDaemonRunsAStep(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := stepdaemon.New(e.url, e.token("a").Token)
	d.LeaseID = c.ID
	d.State = filepath.Join(t.TempDir(), "state")
	d.WorkRoot = t.TempDir()
	d.MirrorDir = e.mirror
	shm, err := os.MkdirTemp("/dev/shm", "daemontarget-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	d.ShmRoot = shm
	d.Environ = stepdaemon.Scrub(os.Environ())
	d.MemoryEvents = filepath.Join(t.TempDir(), "memory.events")
	d.Grace = time.Second
	d.BackoffBase, d.BackoffCap = 10*time.Millisecond, 100*time.Millisecond
	d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	deadline := time.Now().Add(10 * time.Second)
	for !e.hub.Connected(c.ID) {
		if time.Now().After(deadline) {
			t.Fatal("the daemon never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	x := target.Exec{ID: "step-7-1", Script: "echo hi; exit 3", Workdir: t.TempDir()}
	if s, err := e.dt.Run(t.Context(), c.ID, x); err != nil || (s.State != target.ExecRunning && s.State != target.ExecExited) {
		t.Fatal(s, err)
	}
	var s target.ExecState
	for {
		if s, err = e.dt.State(t.Context(), c.ID, x.ID); err != nil {
			t.Fatal(err)
		}
		if s.State != target.ExecRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the step never ended")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s.State != target.ExecExited || s.ExitCode == nil || *s.ExitCode != 3 {
		t.Fatalf("%+v", s)
	}
	p, err := e.dt.Log(t.Context(), c.ID, x.ID, "")
	if err != nil || p.Text != "hi\n" || p.Next != "" {
		t.Fatalf("%+v %v", p, err)
	}
	// Run again: the same step, never a second one.
	if s, err := e.dt.Run(t.Context(), c.ID, x); err != nil || s.State != target.ExecExited || len(e.fake.Ran()) != 0 {
		t.Fatal(s, err, e.fake.Ran())
	}
}
