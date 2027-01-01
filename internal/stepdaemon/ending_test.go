package stepdaemon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	dp "qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

const mark = "STEPDAEMON_TEST_MARK"

// marked is the command lines of the processes that have dir as their mark:
// everything a step of the test started, however it is grouped.
func marked(t *testing.T, dir string) []string {
	t.Helper()
	files, _ := filepath.Glob("/proc/[0-9]*/environ")
	if len(files) == 0 {
		t.Fatal("no process at all")
	}
	var out []string
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if bytes.Contains(append([]byte{0}, b...), []byte("\x00"+mark+"="+dir+"\x00")) {
			cmd, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "cmdline"))
			out = append(out, filepath.Base(filepath.Dir(f))+" "+strings.ReplaceAll(string(cmd), "\x00", " "))
		}
	}
	return out
}

// markedRun is a step whose processes marked finds. Its DIR is dir, and what is
// left of it is killed when the test ends.
func markedRun(t *testing.T, key, script, dir string) dp.Run {
	t.Helper()
	t.Cleanup(func() {
		for _, p := range marked(t, dir) {
			var pid int
			if _, err := fmt.Sscan(p, &pid); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	r := run(key, script)
	r.Env = map[string]string{mark: dir, "DIR": dir}
	return r
}

// written waits for a file with something in it.
func written(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b, _ := os.ReadFile(path); len(b) > 0 && b[len(b)-1] == '\n' {
			return strings.TrimSpace(string(b))
		}
	}
	t.Fatalf("nobody wrote %s", path)
	return ""
}

// signals records what the daemon sends. onKill, when set, sends the KILLs.
type signals struct {
	mu   sync.Mutex
	sent map[syscall.Signal][]int
}

func record(d *Daemon, onKill func(pid int) error) *signals {
	s := &signals{sent: map[syscall.Signal][]int{}}
	d.kill = func(pid int, sig syscall.Signal) error {
		s.mu.Lock()
		s.sent[sig] = append(s.sent[sig], pid)
		s.mu.Unlock()
		if sig == syscall.SIGKILL && onKill != nil {
			return onKill(pid)
		}
		return syscall.Kill(pid, sig)
	}
	return s
}

func (s *signals) of(sig syscall.Signal) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.sent[sig]...)
}

func cancelOf(key string) dp.Cancel { return dp.Cancel{Type: dp.TypeCancel, Key: key} }

// qits-5576: `timeout` puts buildctl into a group of its own, and what times
// the lines ignores TERM. All of it ends on the TERM alone, before the step
// counts as cancelled, and what buildctl says last is in the log.
func TestACancelledImageBuildLeavesNoProcess(t *testing.T) {
	for name, shared := range map[string]string{"the node's shared builder": "tcp://builder:1234", "its own builder": ""} {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			d.Grace = time.Minute
			sent := record(d, nil)
			serve(t, d)
			p, _ := dr.accept(t)
			bin, root := t.TempDir(), t.TempDir()
			for name, body := range map[string]string{
				"rootlesskit": `while [ "${1#--}" != "$1" ]; do shift; done; "$@" & c=$!; trap 'kill $c' TERM; wait; wait`,
				"buildkitd":   `exec sleep 300`, "newuidmap": `exit 0`, "newgidmap": `exit 0`,
				"buildctl": `[ "$3" != debug ] || exit 0
trap 'sleep 0.3; echo "#9 CANCELED"; exit 1' TERM
echo '#1 one'; echo $$ > "$DIR/builds"; while :; do sleep 0.1; done`,
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(root, "fold"), 0o755); err != nil {
				t.Fatal(err)
			}
			r := markedRun(t, "step-1", checkout.OwnBuildScript, root)
			for k, v := range map[string]string{"PATH": bin + ":" + os.Getenv("PATH"), "HOME": root,
				"QITS_RELEASE_IMAGE_BUILDER": "rootless-buildkit", "QITS_RELEASE_ROOT": root,
				"QITS_IMAGE_BUILD_WORKTREE": "fold", "QITS_IMAGE_BUILD_DOCKERFILE": "Dockerfile", dp.EnvSharedBuildHost: shared} {
				r.Env[k] = v
			}
			p.send(t, r)
			until[dp.Started](t, p, "step-1")
			written(t, filepath.Join(root, "builds"))
			if len(marked(t, root)) < 4 {
				t.Fatalf("the build is not seen: %q", marked(t, root))
			}
			p.send(t, cancelOf("step-1"))
			ex := until[dp.Exited](t, p, "step-1")
			if left := marked(t, root); len(left) > 0 {
				t.Fatalf("%s, and it runs on: %q", ex.State, left)
			}
			if ex.State != dp.StateCancelled || ex.ExitCode == nil || *ex.ExitCode == 0 {
				t.Fatalf("exited = %#v", ex.Step)
			}
			if k := sent.of(syscall.SIGKILL); len(k) > 0 {
				t.Fatalf("KILL to %v", k)
			}
			if b, _ := os.ReadFile(filepath.Join(d.State, "step-1", fileLog)); !strings.Contains(string(b), "#9 CANCELED\n") {
				t.Fatalf("the last line is lost:\n%s", b)
			}
		})
	}
}

// Processes that ignore TERM and outlive the step's shell. ready is written
// once TERM is ignored.
const ignores = `bash -c 'trap "" TERM; echo $$ > "$DIR/ready"; while :; do sleep 0.05; done'`

var ignoring = map[string]string{
	"in the shell's group": ignores + " & wait",
	"in another group":     "timeout 60 " + ignores + "; true", // bash execs a last command
	"in a session of its own, its parent ends at the TERM": "setsid " + ignores + " & wait",
	"two sessions deep": "setsid bash -c 'setsid \"$@\" & wait' x " + ignores + " & wait",
}

func TestAStepIsCancelledOnceNothingOfItIsLeft(t *testing.T) {
	for name, script := range ignoring {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			sent := record(d, nil)
			serve(t, d)
			p, _ := dr.accept(t)
			dir := t.TempDir()
			p.send(t, markedRun(t, "step-1", script, dir))
			until[dp.Started](t, p, "step-1")
			written(t, dir+"/ready")
			p.send(t, cancelOf("step-1"))
			ex := until[dp.Exited](t, p, "step-1")
			if len(sent.of(syscall.SIGKILL)) == 0 {
				t.Fatalf("%s before the KILL", ex.State)
			}
			if left := marked(t, dir); len(left) > 0 {
				t.Fatalf("%s, and it runs on: %q", ex.State, left)
			}
			// The shell ended on the TERM: its code stays.
			if ex.State != dp.StateCancelled || ex.ExitCode == nil || *ex.ExitCode != 128+15 {
				t.Fatalf("exited = %#v", ex.Step)
			}
		})
	}
}

// The daemon's own end leaves nothing behind either.
func TestNothingOutlivesTheDaemon(t *testing.T) {
	for name, script := range ignoring {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			served := make(chan error, 1)
			go func() { served <- d.Serve(ctx) }()
			p, _ := dr.accept(t)
			dir := t.TempDir()
			p.send(t, markedRun(t, "step-1", script, dir))
			written(t, dir+"/ready")
			stop()
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			if left := marked(t, dir); len(left) > 0 {
				t.Fatalf("it runs on: %q", left)
			}
		})
	}
}

// A step from before the daemon's restart is not its child, and is cancelled
// the same way.
func TestAStepFromBeforeARestartIsCancelled(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	dir := t.TempDir()
	r := markedRun(t, "step-1", ignoring["in another group"], dir)
	cmd := exec.Command("bash", "-c", r.Script)
	cmd.Env = append(os.Environ(), mark+"="+dir, "DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	written(t, dir+"/ready")
	if err := os.MkdirAll(filepath.Join(d.State, "step-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%d %s\n", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(d.State, "step-1", filePid), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	sent := record(d, nil)
	serve(t, d)
	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-1"]; s.State != dp.StateRunning {
		t.Fatalf("held = %#v", s)
	}
	p.send(t, cancelOf("step-1"))
	ex := until[dp.Exited](t, p, "step-1")
	if left := marked(t, dir); len(left) > 0 || len(sent.of(syscall.SIGKILL)) == 0 || ex.State != dp.StateCancelled {
		t.Fatalf("%s, left %q", ex.State, left)
	}
}

// The door repeats a Cancel: a step that still cleans up gets no second TERM.
func TestASecondCancelDoesNothing(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	d.Grace = time.Minute
	sent := record(d, nil)
	serve(t, d)
	p, _ := dr.accept(t)
	dir := t.TempDir()
	p.send(t, markedRun(t, "step-1", `trap 'echo cleans; echo x > "$DIR/cleans"; until [ -e "$DIR/go" ]; do sleep 0.02; done; exit 4' TERM
echo x > "$DIR/ready"; while :; do sleep 0.02; done`, dir))
	written(t, dir+"/ready")
	p.send(t, cancelOf("step-1"))
	written(t, dir+"/cleans")
	first := sent.of(syscall.SIGTERM)
	p.send(t, cancelOf("step-1"))
	p.send(t, readLog("step-1", 0)) // answered after the Cancel was taken
	until[dp.LogPage](t, p, "step-1")
	if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ex := until[dp.Exited](t, p, "step-1")
	if again := sent.of(syscall.SIGTERM); len(first) != 1 || len(again) != 1 {
		t.Fatalf("TERM to %v, then to %v", first, again)
	}
	if ex.State != dp.StateCancelled || *ex.ExitCode != 4 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	if b, _ := os.ReadFile(filepath.Join(d.State, "step-1", fileLog)); strings.Count(string(b), "cleans\n") != 1 {
		t.Fatalf("log = %q", b)
	}
}

// The time until the KILL counts from the first Cancel, however many follow and
// also when the daemon connected again meanwhile (qits-5608).
func TestRepeatedCancelsDoNotPutOffTheKill(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	sent := record(d, nil)
	serve(t, d)
	p, _ := dr.accept(t)
	dir := t.TempDir()
	p.send(t, markedRun(t, "step-1", `trap 'echo cleans; echo x > "$DIR/cleans"' TERM
echo x > "$DIR/ready"; while :; do sleep 0.02; done`, dir))
	written(t, dir+"/ready")
	first := time.Now()
	p.send(t, cancelOf("step-1"))
	written(t, dir+"/cleans")
	p.close()
	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-1"]; s.State != dp.StateRunning {
		t.Fatalf("held = %#v", s)
	}
	// The Cancels end only with the step: if one put the KILL off, none came.
	var ex *dp.Exited
	for ex == nil {
		if time.Since(first) > 15*time.Second {
			t.Fatal("the step never ended")
		}
		p.send(t, cancelOf("step-1"))
		select {
		case f := <-p.frames:
			ex, _ = f.(*dp.Exited)
		case <-time.After(d.Grace / 20):
		}
	}
	if took := time.Since(first); took < d.Grace || ex.State != dp.StateCancelled {
		t.Fatalf("%s after %s", ex.State, took)
	}
	if terms := sent.of(syscall.SIGTERM); len(terms) != 1 || len(sent.of(syscall.SIGKILL)) == 0 {
		t.Fatalf("TERM to %v, KILL to %v", terms, sent.of(syscall.SIGKILL))
	}
	if b, _ := os.ReadFile(filepath.Join(d.State, "step-1", fileLog)); strings.Count(string(b), "cleans\n") != 1 {
		t.Fatalf("log = %q", b)
	}
}

// warnings hands on each line of a log.
type warnings chan string

func (w warnings) Write(b []byte) (int, error) {
	select {
	case w <- string(b):
	default:
	}
	return len(b), nil
}

func TestAProcessThatKillDoesNotEndKeepsItsStepRunning(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	d.Grace, d.stuckAfter = 100*time.Millisecond, 100*time.Millisecond
	lines := make(warnings, 16)
	d.Log = slog.New(slog.NewTextHandler(io.Writer(lines), &slog.HandlerOptions{Level: slog.LevelWarn}))
	var works atomic.Bool
	record(d, func(pid int) error {
		if !works.Load() {
			return nil
		}
		return syscall.Kill(pid, syscall.SIGKILL)
	})
	serve(t, d)
	t.Cleanup(func() { works.Store(true) }) // before the daemon's stop
	p, _ := dr.accept(t)
	dir := t.TempDir()
	p.send(t, markedRun(t, "step-1", ignoring["in another group"], dir))
	until[dp.Started](t, p, "step-1")
	pid := written(t, dir+"/ready")
	p.send(t, cancelOf("step-1"))
	select {
	case line := <-lines:
		if !regexp.MustCompile(`key=step-1 .*[\[ ]`+pid+` bash [SR]\b`).MatchString(line) || strings.Contains(line, "trap") {
			t.Fatalf("log = %s", line)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no word of it in the log")
	}
	d.mu.Lock()
	state := d.steps["step-1"].state
	d.mu.Unlock()
	if state != dp.StateRunning {
		t.Fatalf("the step is %s", state)
	}
	works.Store(true)
	// The next frame: nothing said before that it ended.
	if ex := nextIs[dp.Exited](t, p); ex.State != dp.StateCancelled {
		t.Fatalf("exited = %#v", ex.Step)
	}
	if left := marked(t, dir); len(left) > 0 {
		t.Fatalf("it runs on: %q", left)
	}
}

func TestParseStat(t *testing.T) {
	const rest = " 1 7 7 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 %d 0 4242 0 %d"
	for name, c := range map[string]struct {
		state   string
		threads int
		rss     int64
		ended   bool
	}{
		"it runs":                          {"S", 1, 256, false},
		"it hangs in the kernel":           {"D", 1, 0, false},
		"a zombie":                         {"Z", 1, 0, true},
		"a zombie whose threads still run": {"Z", 3, 10, false},
		"dead":                             {"X", 1, 0, true},
	} {
		p, err := parseStat("12 (a) Z (b) " + c.state + fmt.Sprintf(rest, c.threads, c.rss) + "\n")
		want := proc{pid: 12, ppid: 1, pgrp: 7, sid: 7, threads: c.threads, born: 4242, rssBytes: c.rss * int64(os.Getpagesize()), state: c.state, name: "a) Z (b"}
		if err != nil || p != want || p.ended() != c.ended {
			t.Errorf("%s: %#v, %v (want %#v)", name, p, err, want)
		}
	}
	for _, s := range []string{"", "12 (a", "12 (a) S 1 2", "x (a) S" + fmt.Sprintf(rest, 1, 0)} {
		if p, err := parseStat(s); err == nil {
			t.Errorf("%q = %#v", s, p)
		}
	}
}

// qits-5884: processes left behind by a step (including setsid-detached ones
// whose parent exited) are reaped before the step ends, and logged with their
// names and memory.
func TestALingeringProcessIsReapedWhenAStepEnds(t *testing.T) {
	for name, script := range map[string]string{
		"background child": `sleep 300 </dev/null >/dev/null 2>&1 & echo done`,
		"setsid detached child": `setsid sleep 300 </dev/null >/dev/null 2>&1 &
sleep 0.1
echo done`,
		"setsid child ignoring TERM": `setsid bash -c 'trap "" TERM; echo $$ > "$DIR/ready"; while :; do sleep 0.05; done' </dev/null >/dev/null 2>&1 &
until [ -s "$DIR/ready" ]; do sleep 0.01; done
echo done`,
	} {
		t.Run(name, func(t *testing.T) {
			dr := newDoor(t)
			d := testDaemon(t, dr.url())
			serve(t, d)
			p, _ := dr.accept(t)
			dir := t.TempDir()
			p.send(t, markedRun(t, "step-1", script, dir))
			until[dp.Started](t, p, "step-1")
			ex := until[dp.Exited](t, p, "step-1")
			if ex.State != dp.StateExited || ex.ExitCode == nil || *ex.ExitCode != 0 {
				t.Fatalf("exited = %#v", ex.Step)
			}
			if left := marked(t, dir); len(left) > 0 {
				t.Fatalf("lingering process survived step end: %q", left)
			}
			logBytes, err := os.ReadFile(filepath.Join(d.State, "step-1", fileLog))
			if err != nil {
				t.Fatal(err)
			}
			logText := string(logBytes)
			if !strings.Contains(logText, lingeringMarker) || !strings.Contains(logText, "MB)") {
				t.Fatalf("expected lingering process log line, got:\n%s", logText)
			}
		})
	}
}

// qits-5884: reaping a lingering process of one step never affects a concurrent
// step running in the same daemon container.
func TestReapingALingeringProcessDoesNotAffectAConcurrentStep(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)

	keepDir, lingerDir := t.TempDir(), t.TempDir()
	p.send(t, markedRun(t, "step-keep", `echo $$ > "$DIR/ready"; while [ ! -e "$DIR/stop" ]; do sleep 0.05; done; echo kept`, keepDir))
	until[dp.Started](t, p, "step-keep")
	written(t, filepath.Join(keepDir, "ready"))

	p.send(t, markedRun(t, "step-linger", `setsid sleep 300 </dev/null >/dev/null 2>&1 & sleep 0.1; echo done`, lingerDir))
	until[dp.Started](t, p, "step-linger")
	exLinger := until[dp.Exited](t, p, "step-linger")
	if exLinger.State != dp.StateExited || exLinger.ExitCode == nil || *exLinger.ExitCode != 0 {
		t.Fatalf("step-linger = %#v", exLinger.Step)
	}
	if left := marked(t, lingerDir); len(left) > 0 {
		t.Fatalf("step-linger left process behind: %q", left)
	}
	if alive := marked(t, keepDir); len(alive) == 0 {
		t.Fatal("step-keep was killed when step-linger reaped its lingering child")
	}

	if err := os.WriteFile(filepath.Join(keepDir, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exKeep := until[dp.Exited](t, p, "step-keep")
	if exKeep.State != dp.StateExited || exKeep.ExitCode == nil || *exKeep.ExitCode != 0 {
		t.Fatalf("step-keep = %#v", exKeep.Step)
	}
}

// qits-5884: if the step's shell itself is SIGKILLed during an OOM kill before
// Measured can print its footer, stepdaemon logs the largest non-step processes.
func TestOOMFallbackLogsOtherProcessesWhenShellKilledBySIGKILL(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	dir := t.TempDir()
	p.send(t, markedRun(t, "step-oom", `echo $$ > "$DIR/pid"; while :; do sleep 0.05; done`, dir))
	until[dp.Started](t, p, "step-oom")
	pidStr := written(t, filepath.Join(dir, "pid"))
	var pid int
	if _, err := fmt.Sscan(pidStr, &pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.MemoryEvents, []byte("oom_kill 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ex := until[dp.Exited](t, p, "step-oom")
	if !ex.OOMKilled || ex.ExitCode == nil || *ex.ExitCode != 137 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	logBytes, err := os.ReadFile(filepath.Join(d.State, "step-oom", fileLog))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), otherProcessesMarker) {
		t.Fatalf("expected OOM fallback other processes line, got:\n%s", logBytes)
	}
}

// qits-5884: concurrent steps without an explicit TMPDIR each receive their own
// isolated per-step TMPDIR, which is removed after the step exits without
// affecting concurrent steps.
func TestConcurrentStepsGetIsolatedTMPDIRCleanedUpOnExit(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)

	dirA, dirB := t.TempDir(), t.TempDir()
	p.send(t, markedRun(t, "step-tmp-a", `echo "$TMPDIR" > "$DIR/tmpdir"; touch "$TMPDIR/marker-a"; while [ ! -e "$DIR/stop" ]; do sleep 0.05; done; [ -f "$TMPDIR/marker-a" ]`, dirA))
	p.send(t, markedRun(t, "step-tmp-b", `echo "$TMPDIR" > "$DIR/tmpdir"; touch "$TMPDIR/marker-b"; while [ ! -e "$DIR/stop" ]; do sleep 0.05; done; [ -f "$TMPDIR/marker-b" ]`, dirB))
	until[dp.Started](t, p, "step-tmp-a")
	until[dp.Started](t, p, "step-tmp-b")

	tmpA := written(t, filepath.Join(dirA, "tmpdir"))
	tmpB := written(t, filepath.Join(dirB, "tmpdir"))
	if tmpA == "" || tmpB == "" {
		t.Fatalf("expected non-empty TMPDIRs, got %q and %q", tmpA, tmpB)
	}
	if tmpA == tmpB {
		t.Fatalf("concurrent steps shared TMPDIR %q", tmpA)
	}
	if _, err := os.Stat(tmpA); err != nil {
		t.Fatalf("tmpA %q does not exist while running: %v", tmpA, err)
	}
	if _, err := os.Stat(tmpB); err != nil {
		t.Fatalf("tmpB %q does not exist while running: %v", tmpB, err)
	}

	// End step-tmp-a first; its TMPDIR is removed while step-tmp-b's stays intact.
	if err := os.WriteFile(filepath.Join(dirA, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exA := until[dp.Exited](t, p, "step-tmp-a")
	if exA.State != dp.StateExited || exA.ExitCode == nil || *exA.ExitCode != 0 {
		t.Fatalf("step-tmp-a = %#v", exA.Step)
	}
	if _, err := os.Stat(tmpA); !os.IsNotExist(err) {
		t.Fatalf("tmpA %q was not removed after step exit: %v", tmpA, err)
	}
	if _, err := os.Stat(filepath.Join(tmpB, "marker-b")); err != nil {
		t.Fatalf("tmpB marker missing after step-tmp-a exited: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dirB, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exB := until[dp.Exited](t, p, "step-tmp-b")
	if exB.State != dp.StateExited || exB.ExitCode == nil || *exB.ExitCode != 0 {
		t.Fatalf("step-tmp-b = %#v", exB.Step)
	}
	if _, err := os.Stat(tmpB); !os.IsNotExist(err) {
		t.Fatalf("tmpB %q was not removed after step exit: %v", tmpB, err)
	}

	// A step that explicitly sets TMPDIR keeps its own directory and stepdaemon does not remove it.
	explicitTmp := t.TempDir()
	r := markedRun(t, "step-tmp-explicit", `echo "$TMPDIR" > "$DIR/tmpdir"`, t.TempDir())
	r.Env["TMPDIR"] = explicitTmp
	p.send(t, r)
	until[dp.Started](t, p, "step-tmp-explicit")
	exExplicit := until[dp.Exited](t, p, "step-tmp-explicit")
	if exExplicit.State != dp.StateExited || exExplicit.ExitCode == nil || *exExplicit.ExitCode != 0 {
		t.Fatalf("step-tmp-explicit = %#v", exExplicit.Step)
	}
	if got := written(t, filepath.Join(r.Env["DIR"], "tmpdir")); got != explicitTmp {
		t.Fatalf("explicit TMPDIR = %q, want %q", got, explicitTmp)
	}
	if _, err := os.Stat(explicitTmp); err != nil {
		t.Fatalf("explicit TMPDIR %q was removed: %v", explicitTmp, err)
	}
}

// qits-5884: a normal step wrapped in checkout.Measured exits cleanly without
// leaving the sampler's sleep process behind for stepdaemon to reap.
func TestMeasuredStepLeavesNoLingeringSleepProcess(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)

	dir := t.TempDir()
	script := checkout.Measured("sleep 0.2\necho measured-ok\n")
	p.send(t, markedRun(t, "step-measured", script, dir))
	until[dp.Started](t, p, "step-measured")
	ex := until[dp.Exited](t, p, "step-measured")
	if ex.State != dp.StateExited || ex.ExitCode == nil || *ex.ExitCode != 0 {
		t.Fatalf("step-measured = %#v", ex.Step)
	}
	if left := marked(t, dir); len(left) > 0 {
		t.Fatalf("lingering process survived Measured step: %q", left)
	}
	logBytes, err := os.ReadFile(filepath.Join(d.State, "step-measured", fileLog))
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "measured-ok\n") {
		t.Fatalf("missing step output in log:\n%s", logText)
	}
	if strings.Contains(logText, lingeringMarker) {
		t.Fatalf("Measured step left lingering processes:\n%s", logText)
	}
}

// qits-5884: Recover must never adopt an outer QITS_STEP_TAG inherited from the
// enclosing step environment, and family.left must never match by the daemon's
// own QITS_STEP_TAG.
func TestRecoverDoesNotAdoptOuterStepTag(t *testing.T) {
	const outerTag = "outer-ci-step-tag"
	t.Setenv(stepTagEnv, outerTag)

	siblingDir := t.TempDir()
	sibling := exec.Command("sleep", "300")
	sibling.Env = append(os.Environ(), mark+"="+siblingDir)
	sibling.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sibling.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sibling.Process.Kill()
		_ = sibling.Wait()
	})

	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	dir := t.TempDir()
	cmd := exec.Command("bash", "-c", `echo $$ > "$DIR/ready"; while [ ! -e "$DIR/stop" ]; do sleep 0.05; done`)
	cmd.Env = append(os.Environ(), mark+"="+dir, "DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	written(t, filepath.Join(dir, "ready"))

	if err := os.MkdirAll(filepath.Join(d.State, "step-recovered"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%d %s\n", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(d.State, "step-recovered", filePid), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	serve(t, d)
	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-recovered"]; s.State != dp.StateRunning {
		t.Fatalf("held = %#v", s)
	}

	if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until[dp.Exited](t, p, "step-recovered")

	if err := syscall.Kill(sibling.Process.Pid, 0); err != nil {
		t.Fatalf("sibling process carrying outer %s was killed: %v", stepTagEnv, err)
	}
	if alive := marked(t, siblingDir); len(alive) == 0 {
		t.Fatalf("sibling process carrying outer %s is no longer running", stepTagEnv)
	}

	// Defense in depth: even if a family carries the daemon's own QITS_STEP_TAG,
	// family.left must not match unrelated processes by that tag.
	f := &family{pid: 0, tag: outerTag, seen: map[int]uint64{}}
	left, err := f.left()
	if err != nil {
		t.Fatal(err)
	}
	for _, proc := range left {
		if proc.pid == sibling.Process.Pid {
			t.Fatalf("family.left matched sibling pid %d via outer %s", sibling.Process.Pid, stepTagEnv)
		}
	}
}

// qits-6125: when a step is cancelled and its shell exits on SIGTERM while a
// child delays its exit, the daemon waits for endProcesses to finish without
// logging a spurious "stopped lingering processes" line in the step or daemon
// logs, for both live steps and steps recovered via poll.
func TestCancelledStepWithSlowExitingChildLogsNoLingeringProcesses(t *testing.T) {
	t.Run("live step", func(t *testing.T) {
		dr := newDoor(t)
		d := testDaemon(t, dr.url())
		d.Grace = time.Minute
		daemonLog := logged(d)
		serve(t, d)
		p, _ := dr.accept(t)
		dir := t.TempDir()
		script := `echo out
bash -c 'trap "sleep 0.3; echo done > \"$DIR/done\"; exit 0" TERM; echo $$ > "$DIR/ready"; while :; do sleep 0.02; done' &
wait`
		p.send(t, markedRun(t, "step-1", script, dir))
		until[dp.Started](t, p, "step-1")
		written(t, filepath.Join(dir, "ready"))

		p.send(t, cancelOf("step-1"))
		ex := until[dp.Exited](t, p, "step-1")
		if ex.State != dp.StateCancelled || ex.ExitCode == nil || *ex.ExitCode != 128+15 {
			t.Fatalf("exited = %#v", ex.Step)
		}
		if left := marked(t, dir); len(left) > 0 {
			t.Fatalf("cancelled step left processes behind: %q", left)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "done")); err != nil || string(b) != "done\n" {
			t.Fatalf("child did not finish its TERM handler before step ended: %q, %v", b, err)
		}
		logBytes, err := os.ReadFile(filepath.Join(d.State, "step-1", fileLog))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logBytes), "out\n") {
			t.Fatalf("missing step output in log:\n%s", logBytes)
		}
		if strings.Contains(string(logBytes), lingeringMarker) {
			t.Fatalf("unexpected lingering processes line in step log:\n%s", logBytes)
		}
		if n := daemonLog.count("stopped lingering processes"); n != 0 {
			t.Fatalf("daemon logged stopped lingering processes %d times", n)
		}
	})

	t.Run("recovered step", func(t *testing.T) {
		dr := newDoor(t)
		d := testDaemon(t, dr.url())
		d.Grace = time.Minute
		daemonLog := logged(d)
		dir := t.TempDir()
		script := `bash -c 'trap "sleep 0.8; echo done > \"$DIR/done\"; exit 0" TERM; echo $$ > "$DIR/ready"; while :; do sleep 0.02; done' &
wait`
		r := markedRun(t, "step-1", script, dir)
		cmd := exec.Command("bash", "-c", r.Script)
		cmd.Env = append(os.Environ(), mark+"="+dir, "DIR="+dir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait() }()
		written(t, filepath.Join(dir, "ready"))

		stepDir := filepath.Join(d.State, "step-1")
		if err := os.MkdirAll(stepDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stepDir, fileLog), []byte("out\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf("%d %s\n", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
		if err := os.WriteFile(filepath.Join(stepDir, filePid), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}

		serve(t, d)
		p, h := dr.accept(t)
		if s := stepsByKey(h)["step-1"]; s.State != dp.StateRunning {
			t.Fatalf("held = %#v", s)
		}
		p.send(t, cancelOf("step-1"))
		ex := until[dp.Exited](t, p, "step-1")
		if ex.State != dp.StateCancelled {
			t.Fatalf("exited = %#v", ex.Step)
		}
		if left := marked(t, dir); len(left) > 0 {
			t.Fatalf("cancelled recovered step left processes behind: %q", left)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "done")); err != nil || string(b) != "done\n" {
			t.Fatalf("child did not finish its TERM handler before step ended: %q, %v", b, err)
		}
		logBytes, err := os.ReadFile(filepath.Join(stepDir, fileLog))
		if err != nil {
			t.Fatal(err)
		}
		if string(logBytes) != "out\n" {
			t.Fatalf("step log = %q, want %q", logBytes, "out\n")
		}
		if n := daemonLog.count("stopped lingering processes"); n != 0 {
			t.Fatalf("daemon logged stopped lingering processes %d times", n)
		}
	})
}
