package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// qits-4050, the replay of qrels-rr-154 step 100144: the build-and-test
// command exited 1 after go test's timeout. Its memory was given back at
// once, before its log was read; the container's limit fell under what the
// processes it left behind used, the kernel killed the container, and the
// log went with it. The command now keeps its memory until its step is
// ended, after the log is read: the failed step keeps its log.
func TestAFailedStepKeepsItsLogWhenTheGiveBackKillsItsContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	ran := filepath.Join(t.TempDir(), "ran")
	tgt.ShrinkKills = func(_ target.Container, _ int) bool {
		_, err := os.Stat(ran)
		return err == nil
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n  - name: test\n    memory: 1000\n    script: |\n"+
		"      echo 'panic: test timed out after 10m0s'\n"+
		"      touch '"+ran+"'\n"+
		"      exit 1\n")
	r, _ := f.folded()
	var test checkout.StepView
	f.untilLong("the test step ended", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "test" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
				test = s
				return true
			}
		}
		return false
	})
	run := f.run(test)
	if tail := text(run.LogTail); !strings.Contains(tail, "panic: test timed out after 10m0s") || strings.HasPrefix(tail, checkout.UnreadLogPrefix) {
		t.Fatalf("the failed step kept no log: %q\n%s", tail, detail(test.Detail))
	}
	p, err := f.s.StepLog(f.ctx, r.ID, test.ID, "")
	if err != nil || !strings.Contains(p.Text, "panic: test timed out after 10m0s") {
		t.Fatalf("%+v %v", p, err)
	}
	// The give-back after the read still kills the container: once the report
	// step, which runs in it after the failure (qits-5225), leaves it idle.
	f.untilLong("the give-back killed the container", func() bool {
		for _, c := range tgt.Requests() {
			if c.State == target.Ended {
				return true
			}
		}
		return false
	})
}
