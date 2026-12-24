package checkout_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// countingTarget counts the state reads of each command, takes a while to
// answer each, and keeps the most reads that ran at once.
type countingTarget struct {
	target.Target
	mu            sync.Mutex
	reads         map[string]int
	running, most int
}

func (c *countingTarget) State(ctx context.Context, id, exec string) (target.ExecState, error) {
	c.mu.Lock()
	c.reads[id+"/"+exec]++
	c.running++
	c.most = max(c.most, c.running)
	c.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	defer func() {
		c.mu.Lock()
		c.running--
		c.mu.Unlock()
	}()
	return c.Target.State(ctx, id, exec)
}

// reset forgets what was counted.
func (c *countingTarget) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads, c.most = map[string]int{}, 0
}

// check fails t unless reads overlapped, at most 8 at once, and no command
// was read twice.
func (c *countingTarget) check(t *testing.T, when string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.most < 2 || c.most > 8 {
		t.Fatalf("%s: at most %d state reads ran at once: %v", when, c.most, c.reads)
	}
	for key, n := range c.reads {
		if n > 1 {
			t.Fatalf("%s: %s was read %d times in one pass: %v", when, key, n, c.reads)
		}
	}
}

// qits-4220: a pass reads the states of the commands it follows at once,
// at most 8 at a time, and each at most once: after a restart too, when it
// also reads back what runs in each container (recover).
func TestAPassReadsTheCommandsStatesAtOnceAndEachOnce(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	ownVolumes(t, tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("while [ ! -f /workspace/go ]; do sleep 0.05; done"))
	var ids []string
	for range 3 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
	}
	f.untilLong("every fetch runs", func() bool {
		for _, id := range ids {
			if !f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String())() {
				return false
			}
		}
		return true
	})
	ct := &countingTarget{Target: f.broken.Target}
	f.broken.Target = ct
	ct.reset()
	f.pass()
	ct.check(t, "a pass")
	ct.reset()
	f.restart()
	f.pass()
	ct.check(t, "a pass after a restart")
	for _, id := range ids {
		if err := os.WriteFile(filepath.Join(tgt.Volume(f.view(id).Volume.WorkKey), "go"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.untilLong("every request is ready", func() bool {
		for _, id := range ids {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
}
