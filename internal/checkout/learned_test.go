package checkout_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/archetypes"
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
		{"one heavy run in a full window counts (qits-4369)", 6000,
			rows(500, 500, 500, 500, 500, 500, 500, 500, 500, 3000), 3776},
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
	// It is remembered as long as any run (qits-4369), then raises nothing.
	aged := append([]store.ListStepMemoryRow{raisedAt(7900, 10000)}, ordinary...)
	for n := range checkout.LearnWindow {
		if got := checkout.Learned(10000, aged); got != 9920 {
			t.Fatalf("%d runs after the raise it asks %d, want 9920", n, got)
		}
		aged = append(rows(900), aged...)
	}
	if got := checkout.Learned(10000, aged); got != 1216 {
		t.Fatalf("a raise %d runs old still raises the figure: %d, want 1216", checkout.LearnWindow, got)
	}
	// It is no run of its own: a step with only a raise knows no peak.
	if got := checkout.Learned(10000, []store.ListStepMemoryRow{raisedAt(7900, 10000)}); got != 10000 {
		t.Fatalf("a step that only has a raise asks what it declares: %d", got)
	}
}

// qits-4369: the peaks "build cli-tapes" of qits-platform-access-monorepo
// recorded before qplam-rr-87 (steps 171119 to 179694, newest first; every
// run compiled the native image). Only step 175813 ran alone in its
// container; the others were measured beside another command, without the
// 2.5 GiB of native-image. One heavy run in ten was left out: the next asked
// 832 MB, and step 188215 was killed under that.
func TestTheHistoryOfCliTapesAsksWhatItsHeavyRunNeeds(t *testing.T) {
	recorded := rows(545, 425, 544, 3536, 504, 521, 550, 314, 301, 331)
	if got := checkout.Learned(10000, recorded); got != 4480 {
		t.Fatalf("its 3536 MB run and a quarter more is 4480 MB: %d", got)
	}
	// Ten runs that were alone in their container, as every run is measured
	// now (TestAChildWithAnEnvironmentOfItsOwnIsItsCommands).
	if got := checkout.Learned(10000, rows(3584, 3486, 3700, 3536, 3679, 3626, 3746, 3751, 3781, 3775)); got != 4736 {
		t.Fatalf("%d", got)
	}
	// After the kill, its raise holds the figure while light runs follow.
	after := append([]store.ListStepMemoryRow{raisedAt(3568, 10000), killedAt(832)}, rows(313, 343, 559, 567, 545)...)
	for range checkout.LearnWindow - 1 {
		after = append(rows(313), after...)
	}
	if got := checkout.Learned(10000, after); got != 4480 {
		t.Fatalf("nine light runs after the kill it asks 4480 MB: %d", got)
	}
}

// qits-4369: a step whose runs are steady keeps its low figure: the peaks
// of qits-release-service's "build image" (steps 182399 to 188403, newest
// first), declared at 4000 MB.
func TestASteadyStepKeepsItsLowFigure(t *testing.T) {
	if got := checkout.Learned(4000, rows(588, 596, 688, 593, 787, 583, 592, 626, 765, 766)); got != 1088 {
		t.Fatalf("its 787 MB peak and 256 MB more is 1088 MB: %d", got)
	}
}

// limitBound is ten clean commands whose peak tracked their 6000 MB limit
// (qits-4007): a JVM sizes its heap from the limit, so it never learns it
// fits in less.
func limitBound() []store.ListStepMemoryRow {
	return rows(5967, 5967, 5967, 5967, 5967, 5967, 5967, 5967, 5967, 5967)
}

// probeAt is a probe at limit MB that peaked at peak MB and exited 0, or
// ran out of memory.
func probeAt(peak, limit int32, oom bool) store.ListStepMemoryRow {
	return store.ListStepMemoryRow{PeakMb: peak, LimitMb: limit, OomKilled: oom, Probe: true}
}

// qits-5462: a Go step's peak does not track its limit, so one that nearly
// filled it nearly ran out: the go-service plan does not probe, and the step
// gets its margin.
func TestAGoStepNearItsLimitGetsItsMargin(t *testing.T) {
	plan, err := archetypes.Plan([]byte("archetype: go-service\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	row := func(peak, limit int32) store.ListStepMemoryRow {
		return store.ListStepMemoryRow{PeakMb: peak, LimitMb: limit}
	}
	for _, c := range []struct {
		repository string
		history    []store.ListStepMemoryRow
		want       int
	}{
		{"qits-projects-goservice", []store.ListStepMemoryRow{
			row(1980, 1984), row(1965, 1984), row(1878, 1984), row(1964, 1984)}, 2496},
		{"qits-bootstrap-gocli", []store.ListStepMemoryRow{row(883, 960)}, 1152},
		{"qits-workspace-godaemon", []store.ListStepMemoryRow{row(1116, 1216)}, 1408},
	} {
		if got, probing := checkout.LearnedWith(6000, c.history, plan.MemoryProbe); got != c.want || probing {
			t.Errorf("%s: %d MB (probe %v), want %d MB, no probe", c.repository, got, probing, c.want)
		}
	}
}

// qits-4007: without the memory probe a step learns what it learned
// before, a limit-bound one included.
func TestWithoutTheProbeAStepLearnsAsBefore(t *testing.T) {
	if got, probing := checkout.LearnedWith(6000, limitBound(), false); got != 6000 || probing || checkout.Learned(6000, limitBound()) != 6000 {
		t.Fatalf("ten 5967 MB peaks under 6000 MB ask 6000 MB, no probe: %d %v", got, probing)
	}
	for _, h := range [][]store.ListStepMemoryRow{
		nil, rows(532), rows(532, 600, 500), rows(1900, 1945, 1800), rows(5500, 5000, 5200),
		append([]store.ListStepMemoryRow{killedAt(2944)}, rows(2038, 2353, 2100)...),
		append([]store.ListStepMemoryRow{raisedAt(7900, 10000), killedAt(1088)}, rows(900, 900)...),
		append([]store.ListStepMemoryRow{probeAt(4700, 4800, false)}, limitBound()...),
		append([]store.ListStepMemoryRow{probeAt(4800, 4800, true)}, limitBound()...),
	} {
		got, probing := checkout.LearnedWith(6000, h, false)
		if probing || got != checkout.Learned(6000, h) {
			t.Errorf("%+v: %d %v, Learned says %d", h, got, probing, checkout.Learned(6000, h))
		}
	}
}

// qits-4007: with the probe, a clean command never teaches more than its
// limit when its peak tracked it, and a step whose peaks do not track
// their limit learns as before.
func TestWithTheProbeACleanRunNeverTeachesMoreThanItsLimit(t *testing.T) {
	// 4500 MB under a learned 4800 MB limit tracked it: before, it taught
	// 4500 MB and a quarter more.
	bound := []store.ListStepMemoryRow{{PeakMb: 4500, LimitMb: 4800}}
	if got, _ := checkout.LearnedWith(6000, bound, true); got > 4800 {
		t.Fatalf("a run limit-bound under 4800 MB taught %d MB", got)
	}
	if got := checkout.Learned(6000, bound); got != 5632 {
		t.Fatalf("without the probe it still teaches 5632 MB: %d", got)
	}
	for _, h := range [][]store.ListStepMemoryRow{
		rows(532), rows(532, 600, 500), rows(1900, 1945, 1800), rows(5000, 5000, 5200),
		{{PeakMb: 4000, LimitMb: 4800}},
		append([]store.ListStepMemoryRow{killedAt(2944)}, rows(2038, 2353, 2100)...),
	} {
		got, probing := checkout.LearnedWith(6000, h, true)
		if probing || got != checkout.Learned(6000, h) {
			t.Errorf("not limit-bound, %+v: %d %v, Learned says %d", h, got, probing, checkout.Learned(6000, h))
		}
	}
}

// qits-4007: a limit-bound step asks a probe, 80% of its limit rounded up
// to 64 MB; one that exits 0 lowers what it asks next, and it probes again
// only after LearnWindow commands.
func TestALimitBoundStepProbesBelowItsLimit(t *testing.T) {
	if got, probing := checkout.LearnedWith(6000, limitBound(), true); got != 4800 || !probing {
		t.Fatalf("ten 5967 MB peaks under 6000 MB probe at 4800 MB: %d %v", got, probing)
	}
	if got, probing := checkout.LearnedWith(6000, rows(5967), true); got != 4800 || !probing {
		t.Fatalf("one is enough: %d %v", got, probing)
	}
	if got, probing := checkout.LearnedWith(5000, []store.ListStepMemoryRow{{PeakMb: 4990, LimitMb: 5000}}, true); got != 4032 || !probing {
		t.Fatalf("80%% of 5000 MB rounded up to 64 MB is 4032 MB: %d %v", got, probing)
	}
	for _, peak := range []int32{4700, 3000} {
		h := append([]store.ListStepMemoryRow{probeAt(peak, 4800, false)}, limitBound()[:9]...)
		if got, probing := checkout.LearnedWith(6000, h, true); got != 4800 || probing {
			t.Fatalf("a probe at 4800 MB that peaked at %d MB and exited 0: asks %d MB (probe %v), want 4800", peak, got, probing)
		}
	}
	// Probing again waits until the probe left the window, then goes lower.
	held := []store.ListStepMemoryRow{probeAt(4700, 4800, false)}
	for range checkout.LearnWindow - 1 {
		held = append([]store.ListStepMemoryRow{{PeakMb: 4700, LimitMb: 4800}}, held...)
		if got, probing := checkout.LearnedWith(6000, held, true); got != 4800 || probing {
			t.Fatalf("%d commands after the probe: %d %v", len(held)-1, got, probing)
		}
	}
	held = append([]store.ListStepMemoryRow{{PeakMb: 4700, LimitMb: 4800}}, held...)
	if got, probing := checkout.LearnedWith(6000, held, true); got != 3840 || !probing {
		t.Fatalf("a window after the probe it probes at 3840 MB: %d %v", got, probing)
	}
	// A clean run under more, newer than the probe (a raise ran since),
	// is not capped by it.
	newer := append([]store.ListStepMemoryRow{{PeakMb: 3000, LimitMb: 6000}, probeAt(4700, 4800, false)}, limitBound()[:8]...)
	if got, _ := checkout.LearnedWith(6000, newer, true); got != 4800 {
		t.Fatalf("the most of a 3840 MB sample and capped 4800 MB ones: %d", got)
	}
}

// qits-4007: a probe that ran out of memory raises the figure as any kill
// does, and no probe runs while it is among the newest LearnWindow
// commands.
func TestAKilledProbeIsNotProbedAgainWithinTheWindow(t *testing.T) {
	// newest first, as ListStepMemory answers: n clean commands since the
	// probe killed at 4800 MB and its raise at 6000 MB, then older ones;
	// at most LearnWindow of them.
	after := func(n int) []store.ListStepMemoryRow {
		h := limitBound()[:n]
		h = append(h, raisedAt(5967, 6000), probeAt(4800, 4800, true))
		return append(h, limitBound()...)[:checkout.LearnWindow]
	}
	// Its raise, one command newer, holds the figure one command longer.
	for n := range checkout.LearnWindow {
		if got, probing := checkout.LearnedWith(6000, after(n), true); got != 6000 || probing {
			t.Fatalf("%d commands after the killed probe it asks 6000 MB, no probe: %d %v", n, got, probing)
		}
	}
	if got, probing := checkout.LearnedWith(6000, after(checkout.LearnWindow), true); got != 4800 || !probing {
		t.Fatalf("once the killed probe and its raise left the window it probes again: %d %v", got, probing)
	}
}

func TestThePeakIsReadFromTheLogsLastLineOnly(t *testing.T) {
	if mb, ok := checkout.PeakOf("built\nqits-release: memory peak 532 MB\n"); !ok || mb != 532 {
		t.Fatalf("%d %v", mb, ok)
	}
	if mb, ok := checkout.PeakOf("built\nqits-release: memory peak 532 MB\n" + checkout.LingeringMarker + "sleep (<1 MB)\n"); !ok || mb != 532 {
		t.Fatalf("with lingering footer: %d %v", mb, ok)
	}
	if mb, ok := checkout.PeakOf("built\nqits-release: memory peak 532 MB\n" + checkout.OtherProcessesMarker + "qemu 2048 MB\n" + checkout.LingeringMarker + "sleep (1 MB)\n"); !ok || mb != 532 {
		t.Fatalf("with both footers: %d %v", mb, ok)
	}
	if _, ok := checkout.PeakOf("qits-release: memory peak 532 MB\nmore output\n"); ok {
		t.Fatal("a peak line that is not the last one is not the step's")
	}
	if _, ok := checkout.PeakOf("qits-release: memory peak 532 MB\nmore output\n" + checkout.LingeringMarker + "sleep (<1 MB)\n"); ok {
		t.Fatal("arbitrary output before a footer must still reject the peak")
	}
	if _, ok := checkout.PeakOf(""); ok {
		t.Fatal("no log, no peak")
	}
}

// qits-5884: when an OOM kill happens, Measured reports the largest non-step
// processes in the container, and OtherProcessesOf extracts them.
func TestMeasuredReportsOtherProcessesOnOOMKill(t *testing.T) {
	cg := fakeCgroup(t)
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom 0\noom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// p2 writes a fake /proc entry with a custom process name.
	const fakeProcNamed = `pn() { mkdir -p "$QITS_MEMORY_PROC/$1"; printf 'HOME=/x\0%s\0' "$3" > "$QITS_MEMORY_PROC/$1/environ"; echo "$1 ($2) S ${5:-0} 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9 9999 $4 0 0" > "$QITS_MEMORY_PROC/$1/stat"; }
`
	pagesPerMB := 1048576 / os.Getpagesize()
	script := fakeProcNamed +
		"pn 1 init PATH=/bin " + strconv.Itoa(500*pagesPerMB) + "\n" +
		"pn 10 mystep \"" + checkout.MemoryTagEnv + "=$" + checkout.MemoryTagEnv + "\" " + strconv.Itoa(400*pagesPerMB) + "\n" +
		"pn 20 qemu-system-x86 " + checkout.MemoryTagEnv + "=OTHER1234567890 " + strconv.Itoa(2048*pagesPerMB) + "\n" +
		"pn 30 KotlinCompileDa PATH=/bin " + strconv.Itoa(1024*pagesPerMB) + "\n" +
		"pn 40 tiny PATH=/bin 10\n" +
		"echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n" +
		"echo 'oom 1\noom_kill 1' > \"$QITS_MEMORY_CGROUP/memory.events\"\n" +
		"exit 137\n"
	cmd := exec.Command("bash", "-c", checkout.Measured(script))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	out, _ := cmd.CombinedOutput()
	got := string(out)
	wantOthers := "qemu-system-x86 2048 MB, KotlinCompileDa 1024 MB"
	if others := checkout.OtherProcessesOf(got); others != wantOthers {
		t.Fatalf("OtherProcessesOf = %q, want %q\nfull output:\n%s", others, wantOthers, got)
	}
	if mb, ok := checkout.PeakOf(got); !ok || mb == 0 {
		t.Fatalf("PeakOf failed: %d %v\n%s", mb, ok, got)
	}
}

// qits-5884: an OOM-killed step includes the largest non-step processes from
// the container in its failure detail.
func TestOOMFailureDetailIncludesOtherProcesses(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procDir := t.TempDir()
	pagesPerMB := 1048576 / os.Getpagesize()
	if err := os.MkdirAll(filepath.Join(procDir, "20"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "20", "environ"), []byte("PATH=/bin\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	stat := "20 (qemu-system-x86) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9 9999 " + strconv.Itoa(1536*pagesPerMB) + " 0 0\n"
	if err := os.WriteFile(filepath.Join(procDir, "20", "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+procDir)
	steps := "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
		"      echo 'oom_kill 1' > \"$QITS_MEMORY_CGROUP/memory.events\"\n" +
		"      echo qits-test: oom\n" +
		"      exit 137\n"
	f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
	r, _ := f.folded()
	f.untilLong("the step failed", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
				return true
			}
		}
		return false
	})
	failed := f.testStep(r.ID)
	if !strings.Contains(detail(failed.Detail), "other processes in the container: qemu-system-x86 1536 MB") {
		t.Fatalf("expected other processes in detail, got: %q", detail(failed.Detail))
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

// qits-6123: GNU Bash 5.2 drops a SIGTERM delivered to a trapped subshell
// during a $(...) command substitution, which deadlocked Measured on fast
// steps when the parent's kill arrived during the sampler's first iteration.
func TestMeasuredFastStepsDoNotDeadlock(t *testing.T) {
	const iterations = 60
	const perStepTimeout = 5 * time.Second
	for _, shell := range []string{"bash", "dash"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Fatal(err)
			}
			t.Run("missing-cgroup", func(t *testing.T) {
				cg, proc := t.TempDir(), t.TempDir()
				env := append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+proc)
				for i := range iterations {
					ctx, cancel := context.WithTimeout(context.Background(), perStepTimeout)
					cmd := exec.CommandContext(ctx, shell, "-c", checkout.Measured("echo ran"))
					cmd.Env = env
					cmd.WaitDelay = time.Second
					out, err := cmd.CombinedOutput()
					ctxErr := ctx.Err()
					cancel()
					if ctxErr != nil {
						t.Fatalf("iter %d timed out (%v): %q", i, ctxErr, out)
					}
					if err != nil || strings.TrimSpace(string(out)) != "ran" {
						t.Fatalf("iter %d: err=%v out=%q", i, err, out)
					}
				}
			})
			t.Run("cgroup-share", func(t *testing.T) {
				cg := fakeCgroup(t)
				if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte("2726297600\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom 0\noom_kill 0\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				proc := t.TempDir()
				writeProc := func(pid, environ string, rssPages int) {
					t.Helper()
					dir := filepath.Join(proc, pid)
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "environ"), []byte("HOME=/x\x00"+environ+"\x00"), 0o644); err != nil {
						t.Fatal(err)
					}
					stat := pid + " (worker) S 0 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9 9999 " + strconv.Itoa(rssPages) + " 0 0\n"
					if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				// Another command holds 900 pages and an untagged process holds 300 pages,
				// so qits_share takes its slow path on every sample and yields 300/1200 of 2500 MiB = 625 MiB.
				writeProc("10", "PATH=/bin", 300)
				writeProc("20", checkout.MemoryTagEnv+"=0123456789ABCDEF", 900)
				env := append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+proc)
				for i := range iterations {
					ctx, cancel := context.WithTimeout(context.Background(), perStepTimeout)
					cmd := exec.CommandContext(ctx, shell, "-c", checkout.Measured("echo ok\nexit 7"))
					cmd.Env = env
					cmd.WaitDelay = time.Second
					out, err := cmd.CombinedOutput()
					ctxErr := ctx.Err()
					cancel()
					if ctxErr != nil {
						t.Fatalf("iter %d timed out (%v): %q", i, ctxErr, out)
					}
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
						t.Fatalf("iter %d: err=%v, want exit 7; out=%q", i, err, out)
					}
					got := string(out)
					if !strings.Contains(got, "ok\n") {
						t.Fatalf("iter %d: missing stdout: %q", i, got)
					}
					if mb, ok := checkout.PeakOf(got); !ok || mb != 625 {
						t.Fatalf("iter %d: peak = %d (%v), want 625; out=%q", i, mb, ok, got)
					}
				}
			})
		})
	}
}

// fakeProc writes a /proc entry for pid: its environment, its resident
// pages and its parent (none when not given).
const fakeProc = `p() { mkdir -p "$QITS_MEMORY_PROC/$1"; printf 'HOME=/x\0%s\0' "$2" > "$QITS_MEMORY_PROC/$1/environ"; echo "$1 (a (b) c) S ${4:-0} 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9 9999 $3 0 0" > "$QITS_MEMORY_PROC/$1/stat"; }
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
	// qits-4369: a process that carries no tag is its parent's command's. A
	// native-image build in a BuildKit RUN step (pid 12, started by runc 11
	// with an environment of its own) counts for the build, and no longer
	// for the command beside it.
	if got := run(mine + "p 12 PATH=/bin 2700 11\np 13 PATH=/bin 100 12\n" + other + grow); got < 1935 || got > 1940 {
		t.Fatalf("a build's RUN step is its own: 3100 of 4000 pages is 1937 MiB, not %d", got)
	}
	if got := run(mine + other + "p 21 PATH=/bin 2800 20\n" + grow); got < 186 || got > 189 {
		t.Fatalf("beside another command's RUN step it holds 300 of 4000 pages, 187 MiB, not %d", got)
	}
	// One of no command counts for each of them: never too little.
	if got := run(mine + other + "p 1 PATH=/bin 300\n" + grow); got != 1000 {
		t.Fatalf("a process of no command counts too: 600 of 1500 pages is 1000 MiB, not %d", got)
	}
}

// qits-4369: with the real /proc, a child started with an empty environment
// (as BuildKit starts a RUN step) is its command's: the command holds nearly
// the whole container beside another that only sleeps.
func TestAChildWithAnEnvironmentOfItsOwnIsItsCommands(t *testing.T) {
	cg := fakeCgroup(t)
	proc := t.TempDir()
	// Only the test's own processes, whatever else runs on the machine; the
	// container grows once both commands run.
	script := "ln -s /proc/$$ \"$QITS_MEMORY_PROC/$$\"\n" +
		`env -i bash -c 'x=$(head -c 100000000 /dev/zero | tr "\0" a); sleep 2; :' & h=$!` + "\n" +
		"ln -s /proc/$h \"$QITS_MEMORY_PROC/$h\"\n" +
		checkout.MemoryTagEnv + "=0123456789ABCDEF sleep 4 & o=$!\n" +
		"ln -s /proc/$o \"$QITS_MEMORY_PROC/$o\"\necho 2726297600 > \"$QITS_MEMORY_CGROUP/memory.current\"\nwait $h\n"
	cmd := exec.Command("bash", "-c", checkout.Measured(script))
	cmd.Env = append(os.Environ(), "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+proc)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if mb, ok := checkout.PeakOf(string(out)); !ok || mb < 2200 {
		t.Fatalf("its child holds 100 MB and more, the other command next to none, yet it learned %d of the container's 2500 MB: %s", mb, out)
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
	if again.State.String() != apigen.ReleaseStepStateSucceeded.String() || again.Attempt != 2 || again.MemoryMb == nil || *again.MemoryMb != 6000 {
		t.Fatalf("the step out of heap runs once more at 6000 MB: %+v", again)
	}
	raised := f.testStep(f.readyRequest())
	if raised.MemoryMb == nil || *raised.MemoryMb <= 896 {
		t.Fatalf("running out of heap raised what it learned above 896 MB: %v", raised.MemoryMb)
	}

	// qits-4007: the kernel killed a child of the command (go test's
	// binary, "signal: killed") and the command exited 1: memory.events
	// counted it, so it runs again at its declared figure too.
	if err := os.WriteFile(filepath.Join(cg, "child-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	child := f.testStep(f.readyRequest())
	if child.State.String() != apigen.ReleaseStepStateSucceeded.String() || child.Attempt != 2 || child.MemoryMb == nil || *child.MemoryMb != 6000 {
		t.Fatalf("the step whose child was killed runs once more at 6000 MB: %+v", child)
	}

	// A failed test is no memory error: it fails, under its learned figure.
	if err := os.WriteFile(filepath.Join(cg, "fail-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, _ := f.folded()
	f.untilLong("the step failed", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
				return true
			}
		}
		return false
	})
	failed := f.testStep(r.ID)
	if failed.Attempt != 1 || failed.MemoryMb == nil || *failed.MemoryMb == 6000 {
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
			if s.State.String() == apigen.ReleaseStepStateFailed.String() {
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
		if s := f.testStep(f.readyRequest()); s.MemoryMb == nil || *s.MemoryMb != 6000 {
			t.Fatalf("run %d without enough history asks its declared 6000 MB: %v", i+1, s.MemoryMb)
		}
	}
	learned := f.testStep(f.readyRequest())
	if learned.MemoryMb == nil || *learned.MemoryMb != 896 {
		t.Fatalf("after %d runs of a 600 MB peak it asks 896 MB: %v", checkout.LearnMinRuns, learned.MemoryMb)
	}

	// Killed under its learned figure: it runs again at 6000, charged to no attempt.
	if err := os.WriteFile(filepath.Join(cg, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	killed := f.testStep(f.readyRequest())
	if killed.State.String() != apigen.ReleaseStepStateSucceeded.String() || killed.Attempt != 2 || killed.MemoryMb == nil || *killed.MemoryMb != 6000 {
		t.Fatalf("the killed step runs once more at 6000 MB: %+v", killed)
	}
	raised := f.testStep(f.readyRequest())
	if raised.MemoryMb == nil || *raised.MemoryMb <= 896 || *raised.MemoryMb >= 6000 {
		t.Fatalf("the kill raised what it learned above 896 MB: %v", raised.MemoryMb)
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
	if learned.MemoryMb == nil || *learned.MemoryMb != 896 {
		t.Fatalf("after a 600 MB peak it asks 896 MB: %v", learned.MemoryMb)
	}
	for _, name := range []string{"oom-once", "big-once"} {
		if err := os.WriteFile(filepath.Join(cg, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	killed := f.testStep(f.readyRequest())
	if killed.State.String() != apigen.ReleaseStepStateSucceeded.String() || killed.Attempt != 2 || killed.MemoryMb == nil || *killed.MemoryMb != 12000 {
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
	if raised.MemoryMb == nil || *raised.MemoryMb != 9920 {
		t.Fatalf("the raise asks its 7900 MB peak and a quarter more, 9920 MB: %v", raised.MemoryMb)
	}
	if raised.Attempt != 1 {
		t.Fatalf("at 9920 MB it is not killed again: %+v", raised)
	}
}

// probeSteps declares 6000 MB and peaks at 6000 MiB (6100 less the
// cache) whatever its limit, as a JVM sized from it does; it is OOM-killed
// once when the test left oom-once there.
const probeSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/oom-once\" ]; then rm \"$QITS_MEMORY_CGROUP/oom-once\"; echo qits-test: oom; exit 137; fi\n" +
	"      echo 6396313600 > \"$QITS_MEMORY_CGROUP/memory.current\"\n"

// probeFixture is a fixture whose release.yml turns the memory probe on
// and whose test step is probeSteps' (qits-4007).
func probeFixture(t *testing.T) (*fixture, string) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release.yml", "artifacts: []\nmemory: { probe: true }\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", probeSteps)
	return f, cg
}

// probeRows counts the step's measured commands recorded as probes under
// limit MB, out of memory or not.
func (f *fixture) probeRows(limit int, oom bool) int {
	f.t.Helper()
	var n int
	if err := f.s.DB.QueryRow(f.ctx, "select count(*) from release_step_memory where step = 'test' and probe and limit_mb = $1 and oom_killed = $2",
		limit, oom).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// qits-4007: a step whose peak tracks its limit asks a probe at 80% of it;
// one that exits 0 is recorded as a probe and the step holds its figure.
func TestALimitBoundStepProbesAndHoldsWhatItsProbeShowed(t *testing.T) {
	f, _ := probeFixture(t)
	if s := f.testStep(f.readyRequest()); s.MemoryMb == nil || *s.MemoryMb != 6000 {
		t.Fatalf("the first run asks its declared 6000 MB: %v", s.MemoryMb)
	}
	probe := f.testStep(f.readyRequest())
	if probe.State.String() != apigen.ReleaseStepStateSucceeded.String() || probe.Attempt != 1 || probe.MemoryMb == nil || *probe.MemoryMb != 4800 {
		t.Fatalf("a peak of 6000 MB under 6000 MB probes at 4800 MB: %+v", probe)
	}
	if n := f.probeRows(4800, false); n != 1 {
		t.Fatalf("the probe at 4800 MB is recorded as one: %d", n)
	}
	held := f.testStep(f.readyRequest())
	if held.MemoryMb == nil || *held.MemoryMb != 4800 {
		t.Fatalf("after a probe that exited 0 at 4800 MB it asks 4800 MB: %v", held.MemoryMb)
	}
	if n := f.probeRows(4800, false); n != 1 {
		t.Fatalf("the run after the probe is no probe: %d", n)
	}
}

// qits-4007: a probe killed for its memory runs once more at its declared
// figure, charged to no attempt, and is not probed again within the window.
func TestAProbeKilledForItsMemoryRunsAgainAtItsDeclaredFigure(t *testing.T) {
	f, cg := probeFixture(t)
	f.readyRequest()
	if err := os.WriteFile(filepath.Join(cg, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	killed := f.testStep(f.readyRequest())
	if killed.State.String() != apigen.ReleaseStepStateSucceeded.String() || killed.Attempt != 2 || killed.MemoryMb == nil || *killed.MemoryMb != 6000 {
		t.Fatalf("the probe killed at 4800 MB runs once more at 6000 MB: %+v", killed)
	}
	if n := f.probeRows(4800, true); n != 1 {
		t.Fatalf("the killed probe is recorded as one: %d", n)
	}
	if n := f.probeRows(6000, false); n != 0 {
		t.Fatalf("its run again at 6000 MB is a raise, no probe: %d", n)
	}
	if again := f.testStep(f.readyRequest()); again.MemoryMb == nil || *again.MemoryMb != 6000 || again.Attempt != 1 {
		t.Fatalf("after a killed probe it asks 6000 MB, no probe: %+v", again)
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
			if s.Step == "test" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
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
	first := f.step(f.readyRequest(), apigen.ReleaseWorktreeKindFold.String(), "build image")
	if first.MemoryMb == nil || *first.MemoryMb != 4000 {
		t.Fatalf("its first build asks its declared 4000 MB: %v", first.MemoryMb)
	}
	second := f.step(f.readyRequest(), apigen.ReleaseWorktreeKindFold.String(), "build image")
	if second.MemoryMb == nil || *second.MemoryMb != 896 {
		t.Fatalf("after a 600 MB build it asks 896 MB: %v", second.MemoryMb)
	}
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d IMAGE_BUILD leases on the shared builder, want none", n)
	}
}
