package checkout_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-system-golib/leases"
)

const mirrorOff = "the node mirror does not serve its artifacts, git yet; a release command reads through it only, so it waits"

// refuseCommand makes the node fail the start of every command whose script
// holds marker with err; nil lets them start.
func (f *fixture) refuseCommand(marker string, err error) {
	f.broken.mu.Lock()
	defer f.broken.mu.Unlock()
	f.broken.refuses = func(e target.Exec) error {
		if err != nil && strings.Contains(e.Script, marker) {
			return err
		}
		return nil
	}
}

// waitOn is what the step's row says it waits on; "" when nothing.
func (f *fixture) waitOn(id int64) string {
	f.t.Helper()
	run, err := store.Open(f.s.DB).GetStepRun(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if run.WaitOn == nil {
		return ""
	}
	return *run.WaitOn
}

// A step waited for release memory, got it, and its node then does not start
// its command (qits-4386). The step says so instead of the memory it no
// longer waits for, and its request stays on its node although others have
// room and its own reports none: with the qits-system that answers a refusal
// 409 EXEC_REFUSED, and with the older one that answers it 502 EXEC_FAILED.
// A failure's own words never make it a wait for room.
func TestAStepItsNodeDoesNotStartSaysSoAndNeverMoves(t *testing.T) {
	refusal := func(status int, code, message string) error {
		return &leases.Refused{Op: "start a command in lease c", Status: status, Code: code, Message: message}
	}
	cases := []struct {
		name, starts, says string
		err                error
	}{
		{"the new qits-system's refusal", "the target cannot start the command yet; it waits: ", mirrorOff,
			fmt.Errorf("%w: %v", target.ErrNotReady, refusal(409, leases.CodeExecRefused, mirrorOff))},
		{"the old qits-system's refusal", "its node did not start the command: ", mirrorOff, refusal(502, "EXEC_FAILED", mirrorOff)},
		{"a failure that names memory and a builder", "its node did not start the command: ", "cannot allocate memory",
			refusal(502, "EXEC_FAILED", "cannot allocate memory for the builder")},
		{"no answer of the runner", "its node did not start the command: ", "may run", refusal(504, "EXEC_TIMEOUT", "command x may run: read it")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			tgt := onNodes(t, f, 2)
			clk := f.clock()
			tgt.Take(3000)
			f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
				"  - name: compile\n    memory: 1500\n    script: 'echo compile-ran'\n")
			r, _ := f.folded()
			id := r.ID
			f.until("compile waits for memory", f.compileWaits(id))
			compile := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile")
			if on := f.waitOn(compile.ID); on != "" {
				t.Fatalf("a wait for memory is on %q", on)
			}

			f.refuseCommand("compile-ran", c.err)
			f.sys.mu.Lock()
			f.sys.rooms = func(bool) []system.Room {
				return []system.Room{
					{TargetID: "target-1", Name: "workstation", FreeMB: 0},
					{TargetID: "target-2", Name: "laptop", FreeMB: 4000},
					{TargetID: "target-3", Name: "ws-proof", FreeMB: 4000},
				}
			}
			f.sys.mu.Unlock()
			tgt.Take(-3000)
			f.until("compile waits on its node", func() bool { return f.waitOn(compile.ID) == store.WaitOnNode })
			for range 20 {
				clk.add(20 * time.Second)
				f.pass()
			}
			s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile")
			if s.ID != compile.ID || s.State.String() != apigen.ReleaseStepStateLeased.String() || !strings.HasPrefix(detail(s.Detail), "Waiting: "+c.starts) ||
				!strings.Contains(detail(s.Detail), c.says) {
				t.Fatalf("%+v: %s", s, detail(s.Detail))
			}
			if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() || *v.TargetName != "target-1" {
				t.Fatalf("moved for room it did not wait for: %+v\n%s", v, f.describe())
			}

			f.refuseCommand("", nil)
			f.until("the request is ready", f.all(id, checkout.Ready))
			if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile"); s.ID != compile.ID || s.Attempt != 1 {
				t.Fatalf("%+v", s)
			}
			if on := f.waitOn(compile.ID); on != "" {
				t.Fatalf("a step that ran still waits on %q", on)
			}
			if n := ranScripts(tgt, "compile-ran"); n != 1 {
				t.Fatalf("compile ran %d times", n)
			}
			noExecTwice(t, tgt)
		})
	}
}

// A start refused for good fails its step, and one refused because the
// request's volume is lost with its node moves the request, as before
// (qits-4386): neither is a wait on the node.
func TestAStartRefusedForGoodOrLostIsNoWaitOnTheNode(t *testing.T) {
	t.Run("permanent", func(t *testing.T) {
		f, _, id := pipelined(t, 2, "echo refused-one")
		f.refuseCommand("", system.Refusal("start a command", 400, "BAD_REQUEST"))
		f.until("a step fails", func() bool {
			for _, s := range f.steps(id) {
				if s.State.String() == apigen.ReleaseStepStateFailed.String() {
					return strings.Contains(detail(s.Detail), "qits-system refused the step's lease")
				}
			}
			return false
		})
	})
	t.Run("lost", func(t *testing.T) {
		f, _, id := pipelined(t, 2, "echo refused-one")
		f.refuseCommand("", system.Refusal("start a command", 409, system.CodeVolumeLost))
		f.until("a step says its volume was lost", func() bool {
			for _, s := range f.steps(id) {
				if strings.HasPrefix(detail(s.Detail), "Its volume was lost with its node") {
					return true
				}
			}
			return false
		})
		for _, s := range f.steps(id) {
			if on := f.waitOn(s.ID); on != "" {
				t.Fatalf("%+v waits on %q", s, on)
			}
		}
	})
}
