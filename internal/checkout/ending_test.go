package checkout_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// syncBuffer is a buffer a command writes while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// qits-5462: an out-of-memory kill is in the log while the script still runs,
// each count once; the peak is the last line all the same; and no process the
// sampler starts holds the log open.
func TestAKillIsToldWhileTheScriptStillRuns(t *testing.T) {
	for _, shell := range []string{"bash", "dash"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Fatal(err)
			}
			cg, bin := fakeCgroup(t), t.TempDir()
			if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			real, err := exec.LookPath("sleep")
			if err != nil {
				t.Fatal(err)
			}
			sleep := "#!/bin/sh\nif { true >&3; } 2>/dev/null; then : > '" + cg + "/leaked'; fi\n: > '" + cg + "/slept'\nexec " + real + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte(sleep), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\necho 'oom_kill 3' > \"$QITS_MEMORY_CGROUP/memory.events\"\n" +
				"until [ -e \"$QITS_MEMORY_CGROUP/go\" ]; do " + real + " 0.05; done\necho going on\nexit 4\n"
			cmd := exec.Command(shell, "-c", checkout.Measured(script))
			cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir(), "PATH="+bin+":"+os.Getenv("PATH"))
			out := &syncBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(30 * time.Second); !strings.Contains(out.String(), checkout.OOMKillMarker); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("no kill told while the script runs: %s", out)
				}
			}
			if got := out.String(); got != checkout.OOMKillMarker+" (1 OOM kills so far)\n" {
				t.Fatalf("told %q", got)
			}
			time.Sleep(1200 * time.Millisecond) // The sampler looks again.
			if err := os.WriteFile(filepath.Join(cg, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "exit status 4") {
				t.Fatalf("%v: %s", err, out)
			}
			got := out.String()
			if mb, ok := checkout.PeakOf(got); !ok || mb != 600 || strings.Count(got, "so far)") != 1 ||
				!strings.Contains(got, "going on\n"+checkout.OOMKillMarker+" (1 OOM kills)\nqits-release: memory peak ") {
				t.Fatalf("the closing lines: %s", got)
			}
			if _, err := os.Stat(filepath.Join(cg, "slept")); err != nil {
				t.Fatal("the sampler did not use the test's sleep")
			}
			if _, err := os.Stat(filepath.Join(cg, "leaked")); err == nil {
				t.Fatal("the sampler's sleep holds the log open")
			}
		})
	}
}

// killedSteps declares 6000 MB and peaks at 600 MiB. When the test left a
// script there it runs that, once.
const killedSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      d=\"$QITS_MEMORY_CGROUP\"\n      echo 734003200 > \"$d/memory.current\"\n" +
	"      if [ -f \"$d/script\" ]; then mv \"$d/script\" \"$d/runs\"; . \"$d/runs\"; fi\n"

// The parts of a step's script: a test that fails, one that passes, a kill the
// cgroup counts, and a wait for a file of the test's.
const (
	failsATest  = "echo ' ❯ src/a.spec.ts (3 tests | 1 failed) 1ms'\n"
	passesATest = "echo ' ✓ src/b.spec.ts (2 tests) 1ms'\n"
	isKilled    = "echo 'oom_kill 1' > \"$d/memory.events\"\n"
)

func waitsFor(file string) string {
	return "until [ -e \"$d/" + file + "\" ]; do sleep 0.02; done\n"
}

// killed is a fixture whose step "test" the kernel can kill a process of.
type killed struct {
	*fixture
	cg    string
	at    *clock
	count func()
}

func killFixture(t *testing.T) *killed {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity, tgt.PageBytes = 20000, 64<<10
	ownVolumes(t, tgt)
	k := &killed{fixture: f, cg: fakeCgroup(t), at: f.clock()}
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+k.cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", killedSteps)
	k.reads()
	return k
}

// reads starts the reader of the running logs, as a process that starts does.
func (k *killed) reads() {
	count := checkout.CounterOfTests(k.s)
	k.count = func() {
		k.t.Helper()
		if err := count(k.ctx); err != nil {
			k.t.Fatal(err)
		}
	}
}

func (k *killed) write(file, text string) {
	k.t.Helper()
	// Renamed into place, so the step never reads half of it.
	tmp := filepath.Join(k.cg, "tmp-"+file)
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		k.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(k.cg, file)); err != nil {
		k.t.Fatal(err)
	}
}

// runs starts a request whose test step runs script, and answers its id once
// the step is RUNNING.
func (k *killed) runs(script string) string {
	k.t.Helper()
	k.write("script", script)
	r, _ := k.folded()
	k.untilLong("the test runs", k.stepIs(r.ID, "test", apigen.ReleaseStepStateRunning.String()))
	return r.ID
}

// logged waits until the running step wrote text to its log.
func (k *killed) logged(id, text string) {
	k.t.Helper()
	run := k.run(k.testStep(id))
	for end := time.Now().Add(60 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		log := ""
		for _, ran := range k.tgt.Ran() {
			if ran.ExecID == *run.LeaseID {
				p, _ := k.tgt.Log(k.ctx, ran.ContainerID, ran.ExecID, "")
				log = p.Text
			}
		}
		if strings.Contains(log, text) {
			return
		}
		if time.Now().After(end) {
			k.t.Fatalf("never logged %q: %s", text, log)
		}
	}
}

// marked says whether the step's attempt is marked as broken by a kill.
func (k *killed) marked(id string) bool {
	k.t.Helper()
	return k.run(k.testStep(id)).MemoryBrokenAt != nil
}

// kills counts the recorded commands of the step that ran out of memory.
func (k *killed) kills() int {
	k.t.Helper()
	var n int
	if err := k.s.DB.QueryRow(k.ctx, "select count(*) from release_step_memory where step = 'test' and oom_killed").Scan(&n); err != nil {
		k.t.Fatal(err)
	}
	return n
}

// attempts counts the commands the step's run started.
func (k *killed) attempts(id string) int {
	k.t.Helper()
	n, ref := 0, fmt.Sprintf("step-%d-", k.testStep(id).ID)
	for _, ran := range k.tgt.Ran() {
		if strings.HasPrefix(ran.ExecID, ref) {
			n++
		}
	}
	return n
}

// repeated checks that the step ran once more at its declared 6000 MB, passed,
// and that its kill was learned once.
func (k *killed) repeated(id string) {
	k.t.Helper()
	k.untilLong("the step ran again", k.stepIs(id, "test", apigen.ReleaseStepStateSucceeded.String()))
	s := k.testStep(id)
	run := k.run(s)
	if s.Attempt != 2 || s.MemoryMb == nil || *s.MemoryMb != 6000 || run.MemoryRetries != 1 || run.MemoryBrokenAt != nil {
		k.t.Fatalf("the step runs once more at 6000 MB, charged to no attempt: %+v", run)
	}
	if n := k.kills(); n != 1 {
		k.t.Fatalf("the kill was learned %d times", n)
	}
}

// qits-5462: under a learned figure, a test that failed after a kill, not one
// before it, ends the step. Its log is kept, an end that fails is asked again,
// and it runs again, at its declared figure and charged to no attempt, only
// once its command is gone, also when the service restarts in between.
func TestAFailedTestAfterAKillEndsTheStep(t *testing.T) {
	k := killFixture(t)
	k.s.MaxAttempts = 1
	k.readyRequest()
	id := k.runs(failsATest + waitsFor("kill") + isKilled + waitsFor("fail") + failsATest + "echo last\n" + waitsFor("never"))
	if s := k.testStep(id); s.MemoryMb == nil || *s.MemoryMb != 896 {
		t.Fatalf("it runs under its learned 896 MB: %v", s.MemoryMb)
	}
	k.write("kill", "")
	k.logged(id, checkout.OOMKillMarker)
	k.count()
	k.pass()
	if k.marked(id) {
		t.Fatal("a test that failed before the kill broke it")
	}
	k.write("fail", "")
	k.logged(id, "last")
	k.count()
	if !k.marked(id) {
		t.Fatal("a test failed after the kill, and the step is not marked")
	}

	ref := *k.run(k.testStep(id)).LeaseID
	k.broken.breakNext("Cancel", 1)
	k.pass()
	if run := k.run(k.testStep(id)); run.State != apigen.ReleaseStepStateRunning.String() || !k.tgt.Working() {
		t.Fatalf("an end that failed: %+v", run)
	}
	lingers := true
	k.broken.lingers = func() bool { return lingers }
	k.pass()
	k.pass()
	k.restart()
	k.reads()
	k.pass()
	k.count()
	k.pass()
	run := k.run(k.testStep(id))
	if run.State != apigen.ReleaseStepStateRunning.String() || run.Attempt != 1 || *run.LeaseID != ref || k.attempts(id) != 1 || k.kills() != 0 ||
		!strings.Contains(text(run.Detail), "Its command is ended") {
		t.Fatalf("its command is not gone yet: %d commands, %+v", k.attempts(id), run)
	}
	p, err := k.s.StepLog(k.ctx, id, run.ID, "stored:0")
	if err != nil || !strings.Contains(p.Text, checkout.OOMKillMarker) || !strings.Contains(p.Text, "last") {
		t.Fatalf("its kept log: %v %s", err, p.Text)
	}
	if got := k.testStep(id).Tests; got == nil || got.Failed != 2 {
		t.Fatalf("its kept tests: %+v", got)
	}
	lingers = false
	k.repeated(id)
	if n := k.attempts(id); n != 2 {
		t.Fatalf("%d commands ran", n)
	}
	if next := k.testStep(k.readyRequest()); next.MemoryMb == nil || *next.MemoryMb <= 896 {
		t.Fatalf("the next run asks more than 896 MB: %v", next.MemoryMb)
	}
}

// qits-5462: under a learned figure, 90 seconds without a byte more in its log
// after a kill end the step, within two minutes of the kill with the reads and
// passes 10 seconds apart. A log that cannot be read is not silent.
func TestSilenceAfterAKillEndsTheStep(t *testing.T) {
	k := killFixture(t)
	k.readyRequest()
	id := k.runs(isKilled + waitsFor("dot") + "printf .\n" + waitsFor("never"))
	k.logged(id, checkout.OOMKillMarker)
	tick := func(n int) {
		t.Helper()
		for range n {
			k.at.add(10 * time.Second)
			k.count()
			k.pass()
		}
	}
	tick(9)
	if k.marked(id) {
		t.Fatal("broken after 80 s")
	}
	k.write("dot", "")
	k.logged(id, ")\n.")
	tick(5) // It grew by a dot, then 40 s of silence.
	for range 20 {
		k.broken.breakNext("Log", 1)
		tick(1)
	}
	if k.marked(id) {
		t.Fatal("a log that could not be read for 200 s is not silent")
	}
	tick(1) // The first read again: the silence goes on from here.
	at, ticks := k.at.now(), 0
	for !k.marked(id) {
		if ticks++; ticks > 9 {
			t.Fatal("never marked")
		}
		tick(1)
	}
	if took := k.at.now().Sub(at); took != 50*time.Second {
		t.Fatalf("40 s of silence and 50 s more end it, not %s", took)
	}
	k.repeated(id)
}

// qits-5462: a step that goes on well after a kill is left alone; it exits 0
// and succeeds, is not repeated, and its next run asks more.
func TestAStepThatGoesOnWellAfterAKillPasses(t *testing.T) {
	k := killFixture(t)
	k.readyRequest()
	id := k.runs(failsATest + isKilled + "for i in 1 2 3 4 5 6; do\n" + "until [ -e \"$d/go$i\" ]; do sleep 0.02; done\n" + passesATest + "echo went $i\ndone\n")
	k.logged(id, checkout.OOMKillMarker)
	for _, n := range []string{"1", "2", "3", "4", "5", "6"} {
		k.count()
		k.at.add(80 * time.Second)
		k.write("go"+n, "")
		if n != "6" {
			k.logged(id, "went "+n)
			k.count()
			k.pass()
			if k.marked(id) {
				t.Fatalf("it goes on, and is taken as broken after %s", n)
			}
		}
	}
	k.untilLong("the step passed", k.stepIs(id, "test", apigen.ReleaseStepStateSucceeded.String()))
	if s := k.testStep(id); s.Attempt != 1 || k.attempts(id) != 1 || k.kills() != 1 || k.stepMemoryRows("test") != 2 {
		t.Fatalf("it passed once and its kill was learned once (%d kills): %+v", k.kills(), s)
	}
	if next := k.testStep(k.readyRequest()); next.MemoryMb == nil || *next.MemoryMb <= 896 {
		t.Fatalf("the next run asks more than 896 MB: %v", next.MemoryMb)
	}
}

// qits-5462: at its declared figure there is no more memory to repeat a step
// with: a kill ends nothing.
func TestAKillAtTheDeclaredFigureEndsNothing(t *testing.T) {
	k := killFixture(t)
	id := k.runs(isKilled + waitsFor("fail") + failsATest + "echo last\n" + waitsFor("end"))
	k.logged(id, checkout.OOMKillMarker)
	k.write("fail", "")
	k.logged(id, "last")
	for range 12 {
		k.count()
		k.pass()
		k.at.add(10 * time.Second)
	}
	if s := k.testStep(id); k.marked(id) || s.State.String() != apigen.ReleaseStepStateRunning.String() || *s.MemoryMb != 6000 {
		t.Fatalf("a kill at the declared figure: %+v", s)
	}
	k.write("end", "")
	k.untilLong("the step passed", k.stepIs(id, "test", apigen.ReleaseStepStateSucceeded.String()))
	if s := k.testStep(id); s.Attempt != 1 {
		t.Fatalf("%+v", s)
	}
}

// qits-5462: a step that may have pushed part of its output is never ended for
// a kill, whoever marked it.
func TestAPublishStepIsNotEndedForAKill(t *testing.T) {
	k := killFixture(t)
	k.readyRequest()
	id := k.runs(isKilled + waitsFor("fail") + failsATest + "echo last\n" + waitsFor("never"))
	k.logged(id, checkout.OOMKillMarker)
	k.write("fail", "")
	k.logged(id, "last")
	runID := k.testStep(id).ID
	k.sqlExec("update release_step_run set phase = 'automation', step = 'publish entity-diagram' where id = $1", runID)
	k.count()
	run, err := k.q.GetStepRun(k.ctx, runID)
	if err != nil || run.MemoryBrokenAt != nil {
		t.Fatalf("a publish step is marked (%v): %+v", err, run)
	}
	if n, err := k.q.SetStepBroken(k.ctx, store.SetStepBrokenParams{ID: runID, Attempt: 1, At: k.at.now()}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	k.pass()
	k.pass()
	if run, err = k.q.GetStepRun(k.ctx, runID); err != nil || run.State != apigen.ReleaseStepStateRunning.String() || run.Attempt != 1 || !k.tgt.Working() {
		t.Fatalf("a publish step was ended (%v): %+v", err, run)
	}
}

// qits-5462: a step marked as broken whose command exits by itself before the
// pass ends it is judged by its exit: one that failed runs again, one that
// exited 0 succeeded. Either learns its kill once.
func TestABrokenStepThatExitsByItselfIsJudgedByItsExit(t *testing.T) {
	parallel(t)
	for _, code := range []string{"0", "1"} {
		t.Run("exit "+code, func(t *testing.T) {
			k := killFixture(t)
			k.readyRequest()
			id := k.runs(isKilled + waitsFor("fail") + failsATest + "echo last\n" + waitsFor("end") + "exit " + code + "\n")
			k.logged(id, checkout.OOMKillMarker)
			k.write("fail", "")
			k.logged(id, "last")
			k.count()
			if !k.marked(id) {
				t.Fatal("not marked")
			}
			k.write("end", "")
			for end := time.Now().Add(60 * time.Second); k.tgt.Working(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the command never ended")
				}
			}
			if code == "1" {
				k.repeated(id)
				return
			}
			k.untilLong("the step passed", k.stepIs(id, "test", apigen.ReleaseStepStateSucceeded.String()))
			if s := k.testStep(id); s.Attempt != 1 || k.kills() != 1 {
				t.Fatalf("%d kills learned, %+v", k.kills(), s)
			}
		})
	}
}

// qits-5462: a step a person cancels after a kill raises what it asks next,
// once; what cannot be recorded never fails the cancel; and a cancelled step
// with no kill teaches nothing.
func TestACancelAfterAKillTeaches(t *testing.T) {
	k := killFixture(t)
	k.readyRequest()
	cancel := func(id string) {
		t.Helper()
		run, err := k.s.Cancel(k.ctx, id, k.testStep(id).ID, "ann", "")
		if err != nil || run.State != apigen.ReleaseStepStateFailed.String() || text(run.Failure) != checkout.FailCancelled {
			t.Fatalf("%v: %+v", err, run)
		}
	}
	id := k.runs("echo here\n" + waitsFor("never"))
	k.logged(id, "here")
	cancel(id)
	if n := k.stepMemoryRows("test"); n != 1 {
		t.Fatalf("a cancel with no kill taught: %d rows", n)
	}
	id = k.runs(isKilled + waitsFor("never"))
	k.logged(id, checkout.OOMKillMarker)
	k.broken.breakNext("Cancel", 1)
	if _, err := k.s.Cancel(k.ctx, id, k.testStep(id).ID, "ann", ""); !errors.Is(err, checkout.ErrNotStopped) || k.kills() != 0 {
		t.Fatalf("a command that does not end: %v, %d kills", err, k.kills())
	}
	cancel(id)
	k.pass()
	var peak, limit int
	if err := k.s.DB.QueryRow(k.ctx, "select peak_mb, limit_mb from release_step_memory where oom_killed").Scan(&peak, &limit); err != nil || k.kills() != 1 || peak != 896 || limit != 896 {
		t.Fatalf("%d kills at %d MB of %d (%v)", k.kills(), peak, limit, err)
	}
	k.write("memory.events", "oom_kill 0\n")
	id = k.runs(isKilled + waitsFor("never"))
	if s := k.testStep(id); s.MemoryMb == nil || *s.MemoryMb <= 896 {
		t.Fatalf("the next run asks more than 896 MB: %v", s.MemoryMb)
	}
	k.logged(id, checkout.OOMKillMarker)
	k.sqlExec("alter table release_step_memory rename to gone")
	cancel(id)
}

// qits-5462: the reader's finding is of one running attempt: a pass that read
// the step before does not take it away, a new attempt starts without it, and
// one that ended, or an earlier one, is not marked. A kill of a step run at one
// limit is recorded once.
func TestTheMarkOfABrokenStepIsOfOneRunningAttempt(t *testing.T) {
	k := killFixture(t)
	k.readyRequest()
	id := k.runs(waitsFor("never"))
	stale := k.run(k.testStep(id))
	mark := func(attempt int32) int64 {
		t.Helper()
		n, err := k.q.SetStepBroken(k.ctx, store.SetStepBrokenParams{ID: stale.ID, Attempt: attempt, At: k.at.now()})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	save := func(state string, attempt int32) {
		t.Helper()
		if err := k.q.UpdateStepRun(k.ctx, store.UpdateStepRunParams{ID: stale.ID, State: state, OwnerRef: stale.OwnerRef,
			LeaseID: stale.LeaseID, Attempt: attempt, StartedAt: stale.StartedAt, UpdatedAt: k.at.now()}); err != nil {
			t.Fatal(err)
		}
	}
	if mark(stale.Attempt+1) != 0 || mark(stale.Attempt) != 1 {
		t.Fatal("only the running attempt is marked")
	}
	save(stale.State, stale.Attempt)
	if !k.marked(id) {
		t.Fatal("a pass that read the step before took the mark away")
	}
	save(stale.State, stale.Attempt+1)
	if k.marked(id) {
		t.Fatal("a new attempt starts marked")
	}
	save(apigen.ReleaseStepStateFailed.String(), stale.Attempt+1)
	if mark(stale.Attempt+1) != 0 {
		t.Fatal("a step that ended is marked")
	}
	for _, limit := range []int32{896, 896, 6000} {
		if err := k.q.InsertStepMemory(k.ctx, store.InsertStepMemoryParams{RepoID: "x", Phase: "build", Step: "test", Owner: "repository",
			PeakMb: limit, LimitMb: limit, OomKilled: true, StepRunID: &stale.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if n := k.kills(); n != 2 {
		t.Fatalf("one kill at 896 MB and one at 6000 MB, not %d", n)
	}
}
