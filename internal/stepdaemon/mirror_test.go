package stepdaemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	dp "qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

const holdWaits = "the node mirror is about to be replaced; a release command waits for that"

// says writes one of the runner's files, as the runner does: whole, then renamed.
func says(t *testing.T, d *Daemon, name, body string) {
	t.Helper()
	if err := writeAtomic(filepath.Join(d.MirrorDir, name), []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func waitsUntil(reason string, until time.Time) string {
	b, _ := json.Marshal(map[string]string{"reason": reason, "until": until.UTC().Format(time.RFC3339)})
	return string(b)
}

func stoppedAt(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) + "\n" }

// logged has d log into the answered buffer.
func logged(d *Daemon) *syncBuffer {
	b := &syncBuffer{}
	d.Log = slog.New(slog.NewTextHandler(b, nil))
	return b
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) count(words string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(s.b.String(), words)
}

// While the runner waits to replace the node mirror no step starts, also after
// a reconnect, and a refused key is not remembered: it runs once, after the
// wait. A step that runs already is answered as ever (qits-5518).
func TestNoStepStartsWhileTheNodeMirrorIsToBeReplaced(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	p.send(t, run("step-1-1", "sleep 30"))
	until[dp.Started](t, p, "step-1-1")
	p.send(t, ack(dp.TypeStarted, "step-1-1"))

	says(t, d, dp.FileReleaseWaits, waitsUntil("the node mirror is\nabout to be replaced", time.Now().Add(time.Hour)))
	p.send(t, run("step-1-1", "sleep 30"))
	until[dp.Started](t, p, "step-1-1")
	p.send(t, ack(dp.TypeStarted, "step-1-1"))

	count := filepath.Join(t.TempDir(), "count")
	r := run("step-1-2", "echo ran >> "+count)
	refused := func() {
		t.Helper()
		ref := nextIs[dp.Refused](t, p)
		if ref.Key != "step-1-2" || ref.Busy || ref.Reason != "the node mirror is about to be replaced" {
			t.Fatalf("refused = %#v", ref)
		}
	}
	for range 3 {
		p.send(t, r)
		refused()
	}
	if _, err := os.Stat(filepath.Join(d.State, "step-1-2")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused key is remembered: %v", err)
	}
	// The connection ends before the refusal was acknowledged.
	p.close()
	p, h := dr.accept(t)
	if _, held := stepsByKey(h)["step-1-2"]; held || len(h.Steps) != 1 {
		t.Fatalf("hello = %#v", h.Steps)
	}
	refused()
	p.send(t, r)
	refused()

	says(t, d, dp.FileReleaseWaits, "")
	p.send(t, r)
	nextIs[dp.Started](t, p)
	if ex := nextIs[dp.Exited](t, p); ex.State != dp.StateExited || *ex.ExitCode != 0 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	if b, _ := os.ReadFile(count); string(b) != "ran\n" {
		t.Fatalf("the step ran %q", b)
	}
}

// A runner that died leaves its wait behind: it ends by its own time.
func TestAWaitForTheNodeMirrorEndsByItsTime(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	end := time.Now().Add(2 * time.Second).Truncate(time.Second).Add(time.Second)
	says(t, d, dp.FileReleaseWaits, waitsUntil(holdWaits, end))
	p.send(t, run("step-2-1", "true"))
	until[dp.Refused](t, p, "step-2-1")
	time.Sleep(time.Until(end))
	p.send(t, run("step-2-1", "true"))
	if st := until[dp.Started](t, p, "step-2-1"); st.StartedAt.Before(end) {
		t.Fatalf("started at %s, before %s", st.StartedAt, end)
	}
}

// The runner let a build with the shared builder's address in already and
// waits for its end. One without an address waits like any step.
func TestABuildOnTheSharedBuilderStartsWhileTheNodeMirrorWaits(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	says(t, d, dp.FileReleaseWaits, waitsUntil(holdWaits, time.Now().Add(time.Hour)))
	r := run("step-3-1", "true")
	r.Env = map[string]string{dp.EnvSharedBuildHost: ""}
	p.send(t, r)
	if ref := nextIs[dp.Refused](t, p); ref.Reason != holdWaits {
		t.Fatalf("refused = %#v", ref)
	}
	r.Env[dp.EnvSharedBuildHost] = "tcp://shared:1234"
	p.send(t, r)
	nextIs[dp.Started](t, p)
}

// Without the directory or a file, or with a file that says nothing usable, a
// step runs as before, and the daemon says why once, not at each step.
func TestAStepRunsWhenNothingUsableIsSaidOfTheNodeMirror(t *testing.T) {
	later := time.Now().Add(time.Hour)
	const warning = "cannot tell what the node mirror does"
	for name, c := range map[string]struct {
		waits, stopped string
		prepare        func(*testing.T, *Daemon)
		warnings, info int
	}{
		"no files":         {},
		"empty files":      {waits: "\n", stopped: "\n"},
		"no reason":        {waits: waitsUntil("", later)},
		"no directory":     {prepare: func(t *testing.T, d *Daemon) { d.MirrorDir = filepath.Join(t.TempDir(), "none") }, info: 1},
		"not JSON":         {waits: "wait!", stopped: "yesterday", warnings: 2},
		"no until":         {waits: `{"reason":"x"}`, warnings: 1},
		"until is no time": {waits: `{"reason":"x","until":"soon"}`, warnings: 1},
		"too long": {waits: waitsUntil(strings.Repeat("x", maxMirrorFile), later),
			stopped: strings.Repeat("2", maxMirrorFile+1), warnings: 2},
		"unreadable": {prepare: func(t *testing.T, d *Daemon) {
			for _, f := range []string{dp.FileReleaseWaits, dp.FileMirrorStopped} {
				if err := os.Mkdir(filepath.Join(d.MirrorDir, f), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		}, warnings: 2},
	} {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			log := logged(d)
			if c.prepare != nil {
				c.prepare(t, d)
			}
			if c.waits != "" {
				says(t, d, dp.FileReleaseWaits, c.waits)
			}
			if c.stopped != "" {
				says(t, d, dp.FileMirrorStopped, c.stopped)
			}
			serve(t, d)
			p, _ := dr.accept(t)
			for _, key := range []string{"step-4-1", "step-4-2", "step-4-3"} {
				p.send(t, run(key, "exit 7"))
				nextIs[dp.Started](t, p)
				if ex := nextIs[dp.Exited](t, p); ex.State != dp.StateExited || ex.ExitCode == nil || *ex.ExitCode != 7 {
					t.Fatalf("exited = %#v", ex.Step)
				}
			}
			if w, i := log.count(warning), log.count("does not say here when it replaces the node mirror"); w != c.warnings || i != c.info {
				t.Fatalf("%d warnings, not %d; %d infos, not %d", w, c.warnings, i, c.info)
			}
		})
	}
}

// A step that failed after the node mirror was stopped under it is LOST, with
// no exit code. One that failed without that, passed, was cancelled or was
// killed for memory ends as ever.
func TestAStepTheNodeMirrorWasStoppedUnderIsLost(t *testing.T) {
	during := func(time.Time) time.Time { return time.Now() }
	for name, c := range map[string]struct {
		exit        string
		stop        func(accepted time.Time) time.Time
		cancel, oom bool
		state       string
		code        int
	}{
		"stopped while it ran": {exit: "7", stop: during, state: dp.StateLost},
		// The runner may stop it between the daemon's look and the start.
		"stopped as it was accepted":   {exit: "7", stop: func(at time.Time) time.Time { return at }, state: dp.StateLost},
		"stopped before":               {exit: "7", stop: func(at time.Time) time.Time { return at.Add(-1) }, state: dp.StateExited, code: 7},
		"stopped after":                {exit: "7", stop: func(time.Time) time.Time { return time.Now().Add(time.Hour) }, state: dp.StateExited, code: 7},
		"never stopped":                {exit: "7", state: dp.StateExited, code: 7},
		"it passed all the same":       {exit: "0", stop: during, state: dp.StateExited},
		"it was cancelled":             {exit: "7", stop: during, cancel: true, state: dp.StateCancelled, code: 128 + 15},
		"it was killed for its memory": {exit: "137", stop: during, oom: true, state: dp.StateExited, code: 137},
	} {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			serve(t, d)
			p, _ := dr.accept(t)
			release := filepath.Join(t.TempDir(), "go")
			p.send(t, run("step-5-1", "echo out; until [ -e "+release+" ]; do sleep 0.02; done; exit "+c.exit))
			nextIs[dp.Started](t, p)
			var acc accepted
			b, err := os.ReadFile(filepath.Join(d.State, "step-5-1", fileAccepted))
			if err != nil || json.Unmarshal(b, &acc) != nil {
				t.Fatal(string(b), err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if b, _ := os.ReadFile(filepath.Join(d.State, "step-5-1", fileLog)); string(b) == "out\n" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the step wrote nothing")
				}
			}
			if c.stop != nil {
				says(t, d, dp.FileMirrorStopped, stoppedAt(c.stop(acc.AcceptedAt)))
			}
			if c.oom {
				if err := os.WriteFile(d.MemoryEvents, []byte("oom_kill 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.cancel {
				p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "step-5-1"})
			} else if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ex := nextIs[dp.Exited](t, p)
			if ex.State != c.state || ex.OOMKilled != c.oom {
				t.Fatalf("exited = %#v", ex.Step)
			}
			if c.state == dp.StateLost {
				if ex.ExitCode != nil || ex.Detail != "the node mirror was replaced while it ran" {
					t.Fatalf("lost = %#v", ex.Step)
				}
			} else if ex.ExitCode == nil || *ex.ExitCode != c.code || ex.Detail != "" {
				t.Fatalf("ended = %#v", ex.Step)
			}
			p.send(t, readLog("step-5-1", 0))
			if page := until[dp.LogPage](t, p, "step-5-1"); page.Text != "out\n" {
				t.Fatalf("page = %#v", page)
			}
		})
	}
}

// A daemon that restarts still says why the step is lost, reads its log and
// never runs it again. The exit file keeps the fields an older daemon reads.
func TestARestartKeepsWhyAStepIsLost(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	release := filepath.Join(t.TempDir(), "go")
	r := run("step-7-1", "echo out; until [ -e "+release+" ]; do sleep 0.02; done; exit 1")
	p.send(t, r)
	nextIs[dp.Started](t, p)
	says(t, d, dp.FileMirrorStopped, stoppedAt(time.Now()))
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ended := nextIs[dp.Exited](t, p)
	b, err := os.ReadFile(filepath.Join(d.State, "step-7-1", fileExit))
	if err != nil {
		t.Fatal(err)
	}
	if want := "- 0 " + ended.EndedAt.Format(time.RFC3339Nano) + " LOST mirror\n"; string(b) != want {
		t.Fatalf("exit file = %q, not %q", b, want)
	}

	dr = newDoor(t)
	again := testDaemon(t, dr.url())
	again.State = d.State
	serve(t, again)
	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-7-1"]; s.State != dp.StateLost || s.ExitCode != nil || s.Detail != MirrorReplaced {
		t.Fatalf("hello = %#v", h.Steps)
	}
	p.send(t, r)
	if ex := nextIs[dp.Exited](t, p); ex.State != dp.StateLost || ex.Detail != MirrorReplaced {
		t.Fatalf("exited = %#v", ex.Step)
	}
	p.send(t, readLog("step-7-1", 0))
	if page := nextIs[dp.LogPage](t, p); page.Text != "out\n" {
		t.Fatalf("page = %#v", page)
	}
}
