package checkout_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// qits-3958: a step asks for what it learned it needs, not its declared
// worst case.

func rows(peaks ...int32) []store.ListStepMemoryRow {
	var out []store.ListStepMemoryRow
	for _, p := range peaks {
		out = append(out, store.ListStepMemoryRow{PeakMb: p, LimitMb: 6000})
	}
	return out
}

func TestLearnedIsThePeakPlusAMarginCappedByTheDeclaredFigure(t *testing.T) {
	cases := []struct {
		name     string
		declared int
		history  []store.ListStepMemoryRow
		want     int
	}{
		{"no history asks what it declares", 6000, nil, 6000},
		{"one run is enough (qits-4007)", 6000, rows(532), 832},
		{"the most of three, at least 256 MB more, by 64 MB", 6000, rows(532, 600, 500), 896},
		{"a quarter more of a big peak", 6000, rows(1900, 1945, 1800), 2432},
		{"never more than declared", 6000, rows(5500, 5000, 5200), 6000},
		{"only the newest ten count", 6000,
			append(rows(500, 500, 500, 500, 500, 500, 500, 500, 500, 500), rows(5000)...), 768},
		{"a full window leaves out its one highest peak", 6000,
			rows(500, 500, 500, 5000, 500, 500, 500, 500, 500, 500), 768},
		{"a declared 0 stays 0", 0, rows(500, 500, 500), 0},
	}
	for _, c := range cases {
		if got := checkout.Learned(c.declared, c.history); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	killed := rows(500, 500, 500)
	killed[0] = store.ListStepMemoryRow{PeakMb: 700, LimitMb: 896, OomKilled: true}
	if got := checkout.Learned(6000, killed); got <= 896 || got > 6000 {
		t.Errorf("a kill at 896 MB raises the figure above it: %d", got)
	}
}

// killedAt is a command that ran out of memory under limit MB.
func killedAt(limit int32) store.ListStepMemoryRow {
	return store.ListStepMemoryRow{PeakMb: limit, LimitMb: limit, OomKilled: true}
}

// qits-4007, from the live peaks of 2026-12-16: golden-recordings-maven of
// qits-toggles-service and qits-platform-access-monorepo peaked at 2038 and
// 2353 MB, and held 3328 and 3200 MB. One kill raises the figure for the
// next few runs only; the run again at the declared figure teaches nothing
// (verdict), as the JVM fills what it is given there (5440 MB of 6000 for
// qits-deployments-service).
func TestOneKillRaisesTheFigureForAFewRunsOnly(t *testing.T) {
	clean := rows(2038, 2353, 2100, 1980, 2290, 2210, 2050, 2353, 2120)
	before := checkout.Learned(6000, clean)
	if before != 2944 {
		t.Fatalf("the clean peaks ask %d MB, not 2353 MB and a quarter more", before)
	}
	history := append([]store.ListStepMemoryRow{killedAt(2944)}, clean...)
	raised := checkout.Learned(6000, history)
	if raised != 4608 {
		t.Fatalf("one kill at 2944 MB raises the figure to 4608 MB, a quarter more twice: %d", raised)
	}
	for n := 1; n <= 8; n++ {
		history = append(rows(2300), history...)
		got := checkout.Learned(6000, history)
		switch {
		case n < checkout.LearnRaiseRuns && got != raised:
			t.Fatalf("after %d clean runs the kill still raises the figure: %d, want %d", n, got, raised)
		case n >= checkout.LearnRaiseRuns && got > before:
			t.Fatalf("after %d clean runs the figure is back at the clean peaks' %d MB or less: %d", n, before, got)
		}
	}
}

// A kill at the declared figure (or an out-of-memory line the retry at it
// printed too) asks the declared figure for the next few runs, then the
// clean peaks again: before qits-4007 it held the step at its declared
// figure for ten runs.
func TestAKillAtTheDeclaredFigureDoesNotPinIt(t *testing.T) {
	history := append([]store.ListStepMemoryRow{killedAt(6000)}, rows(2038, 2353, 2100)...)
	if got := checkout.Learned(6000, history); got != 6000 {
		t.Fatalf("right after a kill at 6000 MB it asks 6000 MB: %d", got)
	}
	for range checkout.LearnRaiseRuns - 1 {
		history = append(rows(2300), history...)
	}
	if got := checkout.Learned(6000, history); got != 6000 {
		t.Fatalf("the kill is still among the newest %d runs: %d", checkout.LearnRaiseRuns, got)
	}
	history = append(rows(2300), history...)
	if got := checkout.Learned(6000, history); got != 2944 {
		t.Fatalf("%d clean runs later it asks the clean peaks' 2944 MB: %d", checkout.LearnRaiseRuns, got)
	}
	// A step that only ever ran out of memory knows no peak: it asks what it declares.
	if got := checkout.Learned(6000, []store.ListStepMemoryRow{killedAt(2944)}); got != 6000 {
		t.Fatalf("%d", got)
	}
}

// raisedAt is the run again at its declared figure, limit MB, that exited
// 0 after it ran out of memory under a learned one, at peak MB (qits-4034).
func raisedAt(peak, limit int32) store.ListStepMemoryRow {
	return store.ListStepMemoryRow{PeakMb: peak, LimitMb: limit, Raise: true}
}

// qits-4034: a step killed under its learned 1088 MB ran again at its
// declared 10000 MB and peaked at 7900 MB. That peak is what it needs: the
// next run asks it plus the margin, not a quarter more than the 1088 MB it
// was killed under, and is not killed again.
func TestARunAgainAtTheDeclaredFigureRaisesTheFigureToItsPeak(t *testing.T) {
	ordinary := rows(900, 880, 910, 870, 905, 890, 900, 895)
	history := append([]store.ListStepMemoryRow{raisedAt(7900, 10000), killedAt(1088)}, ordinary...)
	if got := checkout.Learned(10000, history); got != 9920 {
		t.Fatalf("the raise asks its 7900 MB peak and a quarter more, by 64 MB: %d, want 9920", got)
	}
	if got := checkout.Learned(9000, history); got != 9000 {
		t.Fatalf("never more than declared: %d", got)
	}
	// Older than LearnRaiseRuns newer runs, it raises nothing.
	before := checkout.Learned(10000, ordinary)
	aged := append([]store.ListStepMemoryRow{raisedAt(7900, 10000)}, ordinary...)
	for range checkout.LearnRaiseRuns {
		aged = append(rows(900), aged...)
	}
	if got, want := checkout.Learned(10000, aged), checkout.Learned(10000, append(rows(900, 900, 900, 900, 900), ordinary...)); got != want || got > before {
		t.Fatalf("a raise %d runs old still raises the figure: %d, want %d", checkout.LearnRaiseRuns, got, want)
	}
	// At any age it is no percentile sample: a step with only a raise knows no peak.
	if got := checkout.Learned(10000, []store.ListStepMemoryRow{raisedAt(7900, 10000)}); got != 10000 {
		t.Fatalf("a step that only has a raise asks what it declares: %d", got)
	}
	older := append(rows(500, 500, 500, 500, 500), raisedAt(7900, 10000))
	if got, want := checkout.Learned(10000, older), checkout.Learned(10000, rows(500, 500, 500, 500, 500)); got != want {
		t.Fatalf("an old raise counted as a sample: %d, want %d", got, want)
	}
}

func TestThePeakIsReadFromTheLogsLastLineOnly(t *testing.T) {
	if mb, ok := checkout.PeakOf("built\nqits-release: memory peak 532 MB\n"); !ok || mb != 532 {
		t.Fatalf("%d %v", mb, ok)
	}
	if _, ok := checkout.PeakOf("qits-release: memory peak 532 MB\nmore output\n"); ok {
		t.Fatal("a peak line that is not the last one is not the step's")
	}
	if _, ok := checkout.PeakOf(""); ok {
		t.Fatal("no log, no peak")
	}
}

// fakeCgroup is a cgroup directory whose memory files the test writes:
// memory.current is the step's, less 100 MiB of file cache.
func fakeCgroup(t *testing.T) string {
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "memory.stat"), []byte("anon 1\nactive_file 0\ninactive_file 104857600\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte("1048576\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cg
}

func TestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak(t *testing.T) {
	cg := fakeCgroup(t)
	script := "set -eu\ncat <<'EOF'\nhere ) ( doc\nEOF\necho 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\nexit 3\n"
	cmd := exec.Command("bash", "-c", checkout.Measured(script))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(string(out), "here ) ( doc") {
		t.Fatalf("%v: %s", err, out)
	}
	if mb, ok := checkout.PeakOf(string(out)); !ok || mb != 600 {
		t.Fatalf("peak %d %v: %s", mb, ok, out)
	}
	// qits-4007: an OOM kill the cgroup counted while it ran is told on
	// the line before the peak, which is still the last.
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom 0\noom_kill 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("bash", "-c", checkout.Measured("echo 'oom 1\noom_kill 3' > \"$QITS_MEMORY_CGROUP/memory.events\"; echo 'signal: killed'; exit 1"))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	out, _ = cmd.CombinedOutput()
	if !checkout.OutOfMemory(string(out)) || !strings.Contains(string(out), checkout.OOMKillMarker+" (1 OOM kills)") {
		t.Fatalf("no OOM kill told: %s", out)
	}
	if _, ok := checkout.PeakOf(string(out)); !ok {
		t.Fatalf("the peak is no longer the last line: %s", out)
	}
	cmd = exec.Command("bash", "-c", checkout.Measured("exit 1"))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	if out, _ = cmd.CombinedOutput(); checkout.OutOfMemory(string(out)) {
		t.Fatalf("no new OOM kill, yet one is told: %s", out)
	}
	// Without a cgroup v2 memory file, no peak and the same exit code.
	cmd = exec.Command("bash", "-c", checkout.Measured("echo ran"))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ran" {
		t.Fatalf("%v: %q", err, out)
	}
}

// fakeProc writes a /proc entry for pid: its environment and its resident
// pages.
const fakeProc = `p() { mkdir -p "$QITS_MEMORY_PROC/$1"; printf 'HOME=/x\0%s\0' "$2" > "$QITS_MEMORY_PROC/$1/environ"; echo "9 $3 0" > "$QITS_MEMORY_PROC/$1/statm"; }
`

// qits-4007: two commands at once in one container each learned the whole
// container's memory. Beside another measured command, a command's peak is
// its share, by its processes' resident memory; alone, or with only
// processes that carry no command's tag, it is the whole container.
func TestAMeasuredCommandBesideAnotherLearnsItsShareOfTheContainer(t *testing.T) {
	run := func(script string) int {
		t.Helper()
		cg := fakeCgroup(t)
		cmd := exec.Command("bash", "-c", checkout.Measured(fakeProc+script))
		cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		mb, ok := checkout.PeakOf(string(out))
		if !ok {
			t.Fatalf("no peak: %s", out)
		}
		return mb
	}
	// The container holds 2600 MiB less 100 MiB of cache; this command's
	// processes hold 300 resident pages, the other command's 900.
	const grow = "echo 2726297600 > \"$QITS_MEMORY_CGROUP/memory.current\"\n"
	mine := "p 10 \"" + checkout.MemoryTagEnv + "=$" + checkout.MemoryTagEnv + "\" 200\n" +
		"p 11 \"" + checkout.MemoryTagEnv + "=$" + checkout.MemoryTagEnv + "\" 100\n"
	other := "p 20 " + checkout.MemoryTagEnv + "=0123456789ABCDEF 900\n"
	if got := run(mine + other + grow); got != 625 {
		t.Fatalf("a quarter of the container's 2500 MiB is 625, not %d", got)
	}
	if got := run(mine + "p 1 PATH=/bin 5000\n" + grow); got != 2500 {
		t.Fatalf("alone it learns the whole container's 2500 MiB: %d", got)
	}
}

// learnedHeapSteps is learnedSteps whose JVM runs out of heap once, exit
// 1, no kill, when the test left heap-once there; it fails for good when
// the test left fail-once.
const learnedHeapSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/heap-once\" ]; then rm \"$QITS_MEMORY_CGROUP/heap-once\"; echo 'java.lang.OutOfMemoryError: Java heap space'; exit 1; fi\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/fail-once\" ]; then rm \"$QITS_MEMORY_CGROUP/fail-once\"; echo 'Tests run: 3, Failures: 1'; exit 1; fi\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/child-once\" ]; then rm \"$QITS_MEMORY_CGROUP/child-once\"; echo 'oom_kill 1' > \"$QITS_MEMORY_CGROUP/memory.events\"; echo 'signal: killed'; exit 1; fi\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n"

func TestAMemoryErrorIsToldFromAnyFailure(t *testing.T) {
	for _, log := range []string{
		"An exception has occurred in the compiler (25.0.4.1).\njava.lang.OutOfMemoryError: Java heap space\n",
		"fatal error: runtime: out of memory\n",
		"FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory\n",
		"[ERROR] The forked VM terminated without properly saying goodbye. VM crash or System.exit called?\n",
	} {
		if !checkout.OutOfMemory(log) {
			t.Errorf("not a memory error: %q", log)
		}
	}
	if checkout.OutOfMemory("[ERROR] Tests run: 3, Failures: 1\nBUILD FAILURE\n") {
		t.Error("a failed test is a memory error")
	}
}

// qits-3985: a JVM sizes its heap from its limit, so under a learned
// figure it can run out of heap and exit 1, no kill. That runs once more
// at the declared figure, as a kill does; a failure that is no memory
// error fails as before.
func TestAStepOutOfHeapUnderItsLearnedFigureRunsAgainAtItsDeclaredOne(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", learnedHeapSteps)
	for range checkout.LearnMinRuns {
		f.readyRequest()
	}
	if err := os.WriteFile(filepath.Join(cg, "heap-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	again := f.testStep(f.readyRequest())
	if again.State != checkout.StepSucceeded || again.Attempt != 2 || again.MemoryMB == nil || *again.MemoryMB != 6000 {
		t.Fatalf("the step out of heap runs once more at 6000 MB: %+v", again)
	}
	raised := f.testStep(f.readyRequest())
	if raised.MemoryMB == nil || *raised.MemoryMB <= 896 {
		t.Fatalf("running out of heap raised what it learned above 896 MB: %v", raised.MemoryMB)
	}

	// qits-4007: the kernel killed a child of the command (go test's
	// binary, "signal: killed") and the command exited 1: memory.events
	// counted it, so it runs again at its declared figure too.
	if err := os.WriteFile(filepath.Join(cg, "child-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	child := f.testStep(f.readyRequest())
	if child.State != checkout.StepSucceeded || child.Attempt != 2 || child.MemoryMB == nil || *child.MemoryMB != 6000 {
		t.Fatalf("the step whose child was killed runs once more at 6000 MB: %+v", child)
	}

	// A failed test is no memory error: it fails, under its learned figure.
	if err := os.WriteFile(filepath.Join(cg, "fail-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, _ := f.folded()
	f.untilLong("the step failed", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State == checkout.StepFailed {
				return true
			}
		}
		return false
	})
	failed := f.testStep(r.ID)
	if failed.Attempt != 1 || failed.MemoryMB == nil || *failed.MemoryMB == 6000 {
		t.Fatalf("a failed test runs again: %+v", failed)
	}
}

// learnedSteps writes 700 MiB (600 MiB less the cache) to the fake cgroup,
// and is OOM-killed once when the test left oom-once there.
const learnedSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/oom-once\" ]; then rm \"$QITS_MEMORY_CGROUP/oom-once\"; echo qits-test: oom; exit 137; fi\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n"

func (f *fixture) testStep(id string) checkout.StepView {
	for _, s := range f.steps(id) {
		if s.Step == "test" {
			return s
		}
	}
	f.t.Fatalf("no test step: %s", f.describe())
	return checkout.StepView{}
}

func (f *fixture) readyRequest() string {
	r, _ := f.folded()
	f.untilLong("the request is ready", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.State == checkout.StepFailed {
				f.t.Fatalf("%s failed: %s", s.Step, detail(s.Detail))
			}
		}
		return f.all(r.ID, checkout.Ready)()
	})
	return r.ID
}

func TestAStepAsksWhatItLearnedAndRunsAgainAtItsDeclaredFigureWhenKilled(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", learnedSteps)

	for i := range checkout.LearnMinRuns {
		if s := f.testStep(f.readyRequest()); s.MemoryMB == nil || *s.MemoryMB != 6000 {
			t.Fatalf("run %d without enough history asks its declared 6000 MB: %v", i+1, s.MemoryMB)
		}
	}
	learned := f.testStep(f.readyRequest())
	if learned.MemoryMB == nil || *learned.MemoryMB != 896 {
		t.Fatalf("after %d runs of a 600 MB peak it asks 896 MB: %v", checkout.LearnMinRuns, learned.MemoryMB)
	}

	// Killed under its learned figure: it runs again at 6000, charged to no attempt.
	if err := os.WriteFile(filepath.Join(cg, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	killed := f.testStep(f.readyRequest())
	if killed.State != checkout.StepSucceeded || killed.Attempt != 2 || killed.MemoryMB == nil || *killed.MemoryMB != 6000 {
		t.Fatalf("the killed step runs once more at 6000 MB: %+v", killed)
	}
	raised := f.testStep(f.readyRequest())
	if raised.MemoryMB == nil || *raised.MemoryMB <= 896 || *raised.MemoryMB >= 6000 {
		t.Fatalf("the kill raised what it learned above 896 MB: %v", raised.MemoryMB)
	}
}

// raisingSteps declares 12000 MB; it is OOM-killed once when the test left
// oom-once there, and peaks at 7900 MiB (8000 less the cache) once when it
// left big-once, else at 600 MiB.
const raisingSteps = "build:\n  - name: test\n    memory: 12000\n    script: |\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/oom-once\" ]; then rm \"$QITS_MEMORY_CGROUP/oom-once\"; echo qits-test: oom; exit 137; fi\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/big-once\" ]; then rm \"$QITS_MEMORY_CGROUP/big-once\"; echo 8388608000 > \"$QITS_MEMORY_CGROUP/memory.current\"; exit 0; fi\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n"

// qits-4034: a step killed under its learned figure runs again at its
// declared one, exits 0 and peaks at 7900 MB. Before, that peak was lost
// and the next run asked only a quarter more than the figure it was killed
// under; it asks the peak plus the margin now.
func TestARunAgainAtTheDeclaredFigureRaisesWhatTheStepAsksNext(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 30000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", raisingSteps)
	f.readyRequest()
	learned := f.testStep(f.readyRequest())
	if learned.MemoryMB == nil || *learned.MemoryMB != 896 {
		t.Fatalf("after a 600 MB peak it asks 896 MB: %v", learned.MemoryMB)
	}
	for _, name := range []string{"oom-once", "big-once"} {
		if err := os.WriteFile(filepath.Join(cg, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	killed := f.testStep(f.readyRequest())
	if killed.State != checkout.StepSucceeded || killed.Attempt != 2 || killed.MemoryMB == nil || *killed.MemoryMB != 12000 {
		t.Fatalf("the killed step runs once more at 12000 MB: %+v", killed)
	}
	var raises int
	if err := f.s.DB.QueryRow(f.ctx, "select count(*) from release_step_memory where step = 'test' and raise and peak_mb = 7900").Scan(&raises); err != nil {
		t.Fatal(err)
	}
	if raises != 1 {
		t.Fatalf("the run again at 12000 MB is recorded as one raise at its 7900 MB peak: %d", raises)
	}
	// The next run starts from 600 MiB again.
	if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte("734003200\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raised := f.testStep(f.readyRequest())
	if raised.MemoryMB == nil || *raised.MemoryMB != 9920 {
		t.Fatalf("the raise asks its 7900 MB peak and a quarter more, 9920 MB: %v", raised.MemoryMB)
	}
	if raised.Attempt != 1 {
		t.Fatalf("at 9920 MB it is not killed again: %+v", raised)
	}
}

// stepMemoryRows counts the measured commands of the step named step.
func (f *fixture) stepMemoryRows(step string) int {
	f.t.Helper()
	var n int
	if err := f.s.DB.QueryRow(f.ctx, "select count(*) from release_step_memory where step = $1", step).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// qits-4007: a command that failed for another reason than its memory
// (a failed test; superseded, or broken, before it built) used less than
// the step needs: it teaches nothing.
func TestARunThatFailedTeachesNothing(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", learnedHeapSteps)
	f.readyRequest()
	if n := f.stepMemoryRows("test"); n != 1 {
		t.Fatalf("a run that succeeded teaches once: %d", n)
	}
	if err := os.WriteFile(filepath.Join(cg, "fail-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, _ := f.folded()
	f.untilLong("the step failed", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State == checkout.StepFailed {
				return true
			}
		}
		return false
	})
	if n := f.stepMemoryRows("test"); n != 1 {
		t.Fatalf("the failed run taught: %d rows", n)
	}
}

// qits-4007: a build image step that runs in its request's container is
// measured there like any other command, and asks for what it learned: it
// held its declared 4000 MB on every run before.
func TestAnOwnImageBuildAsksWhatItLearned(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	// 700 MiB, 600 MiB less the cache.
	if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte("734003200\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
	f.repo.Commit("main", "Dockerfile", "FROM scratch\n")
	first := f.step(f.readyRequest(), checkout.KindFold, "build image")
	if first.MemoryMB == nil || *first.MemoryMB != 4000 {
		t.Fatalf("its first build asks its declared 4000 MB: %v", first.MemoryMB)
	}
	second := f.step(f.readyRequest(), checkout.KindFold, "build image")
	if second.MemoryMB == nil || *second.MemoryMB != 896 {
		t.Fatalf("after a 600 MB build it asks 896 MB: %v", second.MemoryMB)
	}
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d IMAGE_BUILD leases on the shared builder, want none", n)
	}
}
