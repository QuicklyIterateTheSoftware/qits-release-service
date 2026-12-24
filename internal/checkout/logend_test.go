package checkout_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// hugeLogSteps print 16 MiB of pact warnings and fail at the end, as
// qpros-rr-25's golden-recordings-maven did; without exit 1 the step
// memory is learned from its last line.
const hugeLogSteps = "build:\n  - name: test\n    memory: 100\n    script: |\n" +
	"      echo '[INFO] Scanning for projects...'\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n" +
	"      yes 'WARN  [au.com.dius.pact.provider.DefaultTestResultAccumulator] (main)     qits work design get: getRefinementDesign' | head -c 16777216\n" +
	"      echo\n      echo '[ERROR] Tests run: 9, Failures: 1, Errors: 0, Skipped: 0'\n" +
	"      echo '[INFO] BUILD FAILURE'\n      exit 1\n"

// qits-3984: the end of a command's log, where the failure is, is read by
// seeking to it: 16 MiB at 64 KiB a page is 256 pages, and the read takes
// its first 32 pages, the seeks and the last 2 MiB (qits-4008: what every
// step keeps of its end), not all of them; the pass is never held by a
// huge log.
func TestTheEndOfAHugeLogIsReadBySeeking(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	tgt.PageBytes = 64 << 10
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", hugeLogSteps)
	r, _ := f.folded()
	f.untilLong("the step failed", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
				return true
			}
		}
		return false
	})
	s := f.testStep(r.ID)
	tail := text(f.run(s).LogTail)
	if !strings.HasPrefix(tail, "[INFO] Scanning for projects...") ||
		!strings.Contains(tail, "the middle of the log, unread, cut here] …\n") ||
		!strings.Contains(tail, "[ERROR] Tests run: 9, Failures: 1") || !strings.Contains(tail, "[INFO] BUILD FAILURE\n") ||
		strings.Contains(tail, "the rest of the log, unread") {
		t.Fatalf("the kept log has no end: %d bytes, ending %q", len(tail), tail[max(len(tail)-300, 0):])
	}
	if reads := tgt.LogReads(); reads > 32+48+34 {
		t.Fatalf("%d pages read for one log", reads)
	}
	// What it keeps of its log (qits-4008): the 2 MiB it read from the
	// start, the line where the middle was left out and the 2 MiB of its
	// end, the failure in it.
	whole, err := store.New(f.s.DB).GetStepLog(f.ctx, s.ID)
	if err != nil || !whole.Cut || !strings.HasPrefix(whole.Text, "[INFO] Scanning for projects...") ||
		!strings.Contains(whole.Text, "the middle of the log, unread, cut here] …\n") || !strings.Contains(whole.Text, "[INFO] BUILD FAILURE\n") ||
		len(whole.Text) < 4<<20-(256<<10) || len(whole.Text) > 4<<20+(256<<10) {
		t.Fatalf("the whole log: %d bytes, cut %v, %v", len(whole.Text), whole.Cut, err)
	}
	// A failed test teaches no peak (qits-4007): the next test reads one.
	req, err := store.New(f.s.DB).GetRequest(f.ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.New(f.s.DB).ListStepMemory(f.ctx, store.ListStepMemoryParams{
		RepoID: req.RepoID, Phase: "build", Step: "test", Owner: s.Owner, Limit: 10})
	if err != nil || len(rows) != 0 {
		t.Fatalf("a failed test taught a peak: %v %v", rows, err)
	}
}

// A step that succeeds with a huge log has its peak read from its last
// page, found by seeking too: the one read that keeps its log (qits-4008).
func TestThePeakOfAHugeLogIsReadBySeeking(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	tgt.PageBytes = 64 << 10
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(hugeLogSteps, "      exit 1\n", "", 1))
	id := f.readyRequest()
	if reads := tgt.LogReads(); reads > 32+48+34 {
		t.Fatalf("%d pages read for one log", reads)
	}
	req, err := store.New(f.s.DB).GetRequest(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.New(f.s.DB).ListStepMemory(f.ctx, store.ListStepMemoryParams{
		RepoID: req.RepoID, Phase: "build", Step: "test", Owner: f.testStep(id).Owner, Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].PeakMb != 600 {
		t.Fatalf("no peak learned: %v %v", rows, err)
	}
}
