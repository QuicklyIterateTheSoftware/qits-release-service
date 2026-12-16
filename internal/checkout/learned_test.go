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
		{"two runs are not enough", 6000, rows(532, 600), 6000},
		{"the most of three, at least 256 MB more, by 64 MB", 6000, rows(532, 600, 500), 896},
		{"a quarter more of a big peak", 6000, rows(1900, 1945, 1800), 2432},
		{"never more than declared", 6000, rows(5500, 5000, 5200), 6000},
		{"only the newest ten count", 6000,
			append(rows(500, 500, 500, 500, 500, 500, 500, 500, 500, 500), rows(5000)...), 768},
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
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(string(out), "here ) ( doc") {
		t.Fatalf("%v: %s", err, out)
	}
	if mb, ok := checkout.PeakOf(string(out)); !ok || mb != 600 {
		t.Fatalf("peak %d %v: %s", mb, ok, out)
	}
	// Without a cgroup v2 memory file, no peak and the same exit code.
	cmd = exec.Command("bash", "-c", checkout.Measured("echo ran"))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ran" {
		t.Fatalf("%v: %q", err, out)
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
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg)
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
