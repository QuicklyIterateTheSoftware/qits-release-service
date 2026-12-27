package daemontarget_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

const mirrorGoes = "the node mirror is about to be replaced"

func (e *env) mirrorSays(name, body string) {
	e.t.Helper()
	p := filepath.Join(e.mirror, name)
	if err := os.WriteFile(p+".tmp", []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		e.t.Fatal(err)
	}
}

// reconnect ends the daemon's connection and waits for its next one.
func (e *env) reconnect(c target.Container, p *proxy) {
	e.t.Helper()
	before, ok := e.hub.Peer(c.ID)
	if !ok {
		e.t.Fatal("not connected")
	}
	p.mu.Lock()
	for _, x := range p.open {
		x.Close()
	}
	p.open = nil
	p.mu.Unlock()
	eventually(e.t, "the daemon connects again", func() bool {
		now, ok := e.hub.Peer(c.ID)
		return ok && now.At != before.At
	})
}

// The real step daemon refuses a step while the node mirror is to be replaced
// (qits-5518): Run says so each time, as a wait and not as a full daemon, and its
// row goes once the daemon has said that it has no such step. The step starts once, after the wait, also when the daemon
// connects anew between the refusals.
func TestAStepRefusedForTheNodeMirrorStartsOnceAfterIt(t *testing.T) {
	for name, reconnects := range map[string]bool{"on one connection": false, "with a reconnect after each refusal": true} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			c := e.start("a")
			p := newProxy(t, address(e.url))
			e.serveDaemon(c, p)
			e.mirrorSays(daemonproto.FileReleaseWaits, `{"reason":"`+mirrorGoes+`","until":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
			ran := filepath.Join(t.TempDir(), "ran")
			x := target.Exec{ID: "step-1-1", Script: "echo x >> " + ran + "; echo out; exit 3", Workdir: "/tmp"}
			for range 5 {
				if _, err := e.dt.Run(t.Context(), c.ID, x); !errors.Is(err, target.ErrNotReady) || errors.Is(err, target.ErrBusy) || !strings.Contains(err.Error(), mirrorGoes) {
					t.Fatal(err)
				}
				if reconnects {
					e.reconnect(c, p) // maybe before the daemon has answered whether it has the step
				}
				eventually(t, "the refused step has no row", func() bool { return len(e.rows(c.ID)) == 0 })
				if _, err := e.dt.State(t.Context(), c.ID, x.ID); !errors.Is(err, target.ErrNotFound) {
					t.Fatal(err)
				}
			}
			e.mirrorSays(daemonproto.FileReleaseWaits, "")
			e.ranOnce(c, x, ran)
		})
	}
}

// A step that failed after its node mirror was stopped is lost to the target,
// with the reason and no exit code, and its log is still read.
func TestAStepTheNodeMirrorWasStoppedUnderIsLostToTheTarget(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	e.serveDaemon(c, newProxy(t, address(e.url)))
	release := filepath.Join(t.TempDir(), "go")
	x := target.Exec{ID: "step-1-1", Script: "echo out; until [ -e " + release + " ]; do sleep 0.02; done; exit 1", Workdir: "/tmp"}
	if s, err := e.dt.Run(t.Context(), c.ID, x); err != nil || s.State != target.ExecRunning {
		t.Fatal(s, err)
	}
	e.mirrorSays(daemonproto.FileMirrorStopped, time.Now().UTC().Format(time.RFC3339Nano)+"\n")
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var s target.ExecState
	eventually(t, "the step ends", func() bool {
		var err error
		if s, err = e.dt.State(t.Context(), c.ID, x.ID); err != nil {
			t.Fatal(err)
		}
		return s.State != target.ExecRunning
	})
	if s.State != target.ExecLost || s.ExitCode != nil || s.Detail != "the node mirror was replaced while it ran" {
		t.Fatalf("%+v", s)
	}
	if p, err := e.dt.Log(t.Context(), c.ID, x.ID, ""); err != nil || p.Text != "out\n" {
		t.Fatalf("%+v %v", p, err)
	}
}
