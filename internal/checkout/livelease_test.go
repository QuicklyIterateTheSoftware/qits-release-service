package checkout_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// liveLeases is qits-system's live stream, heard by every process that follows it.
type liveLeases struct {
	mu   sync.Mutex
	open []leases.FollowOptions
}

func (l *liveLeases) FollowLeases(ctx context.Context, opts leases.FollowOptions) error {
	l.mu.Lock()
	l.open = append(l.open, opts)
	l.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (l *liveLeases) tell(c target.Container, states ...leases.LeaseState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, state := range states {
		limit := int64(c.GrantedMB) * leases.MB
		for _, o := range l.open {
			o.Lease(leases.Lease{ID: c.ID, SlotType: leases.SlotRelease, State: state, TargetID: c.TargetID,
				ReleaseMemory: &c.GrantedMB, MemoryLimitBytes: &limit})
		}
	}
}

func (l *liveLeases) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.open)
}

// passes counts the passes one Run made and says whether it waits now.
type passes struct {
	mu            sync.Mutex
	made, refused int
	idle          bool
}

func (p *passes) told(ran, idle bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idle = idle; ran {
		p.made++
	} else {
		p.refused++
	}
}

func (p *passes) count() (made, refused int, idle bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.made, p.refused, p.idle
}

// after calls wake, which must wake the Run of p, and waits until a pass that began after it is over. Run
// was idle before.
func (f *fixture) after(p *passes, wake func()) {
	f.t.Helper()
	before, _, _ := p.count()
	wake()
	f.within("the pass of the wake", func() bool {
		made, _, idle := p.count()
		return made > before && idle
	})
}

// byWakes runs s as main does, but its ticker never comes: only a wake makes it pass. The first pass,
// which Run makes on its own, is done when it returns.
func (f *fixture) byWakes(l *liveLeases, s *checkout.Service) *passes {
	f.t.Helper()
	p := &passes{}
	checkout.OnPassed(s, p.told)
	ctx, cancel := context.WithCancel(f.ctx)
	var wg sync.WaitGroup
	f.t.Cleanup(func() { cancel(); wg.Wait() })
	n := l.count()
	wg.Go(func() { s.Run(ctx, time.Hour) })
	wg.Go(func() { events.FollowLeases(ctx, l, events.LeaseOptions{OnWake: s.Kick, OnReleaseWake: func() {}}) })
	f.within("the leases are followed", func() bool { return l.count() > n })
	f.within("the first pass", func() bool { _, _, idle := p.count(); return idle })
	return p
}

// within waits for cond and passes nothing itself.
func (f *fixture) within(what string, cond func() bool) {
	f.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("never: %s\nsteps: %s", what, f.describe())
		}
	}
}

// commands are how many commands of a step's run were started.
func commands(tgt *targettest.Fake, run int64) (n int) {
	for _, r := range tgt.Ran() {
		if strings.HasPrefix(r.ExecID, "step-"+strconv.FormatInt(run, 10)+"-") {
			n++
		}
	}
	return n
}

const waitForGo = "while [ ! -f /workspace/go ]; do sleep 0.05; done"

func (f *fixture) runsOnce(tgt *targettest.Fake, id, step string) {
	f.t.Helper()
	s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), step)
	if n := commands(tgt, s.ID); s.State != apigen.ReleaseStepStateRunning || s.Attempt != 1 || n != 1 {
		f.t.Fatalf("%s is %s at attempt %d with %d commands, want RUNNING, 1 and 1", step, s.State, s.Attempt, n)
	}
}

// A step starts on the live state alone: no event, no tick. One process or the two of a deployment, it
// starts once, and no state that comes twice, late or wrong takes it back.
func TestAStepStartsOnTheLiveLeaseAlone(t *testing.T) {
	parallel(t)
	for name, processes := range map[string]int{"one process": 1, "two processes": 2} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tgt := f.usePipeline(2)
			tgt.Hold = true
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith(waitForGo))
			r, _ := f.folded()
			f.until("the fetch waits for its container", func() bool {
				return len(tgt.Requests()) == 1 && f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())()
			})
			l := &liveLeases{}
			f.byWakes(l, f.s)
			if processes == 2 {
				f.restart()
				f.byWakes(l, f.s)
			}
			tgt.Release()
			time.Sleep(300 * time.Millisecond)
			if !f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())() {
				t.Fatalf("the fetch started before anything was told: %s", f.describe())
			}
			c := tgt.Requests()[0]
			l.tell(c, leases.StateRunning)
			f.within("the fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))

			for range 3 {
				l.tell(c, leases.StateRunning, leases.StateQueued, leases.StateGranted, leases.StateExited, leases.StateEnded, leases.StateRunning)
				time.Sleep(100 * time.Millisecond)
			}
			f.runsOnce(tgt, r.ID, "fetch")
		})
	}
}

// The first pass after the container runs may be that of the process that did not ask for the step (a
// deployment, a restart): it starts the step itself, as no other wake may come (qits-5591).
func TestAStepStartsInTheFirstPassOfAnotherProcess(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	tgt.Hold = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith(waitForGo))
	r, _ := f.folded()
	f.until("the fetch waits for its container", func() bool {
		return len(tgt.Requests()) == 1 && f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())()
	})
	asker := f.s
	f.restart()
	tgt.Release()
	f.pass()
	f.runsOnce(tgt, r.ID, "fetch")

	// The process that asked still holds the command: it starts nothing twice.
	f.s = asker
	f.pass()
	f.pass()
	f.runsOnce(tgt, r.ID, "fetch")
}

// A wake that comes while another holder has the lock is not lost: that one may have read what it passes
// over before the change, and hear nothing of it (qits-5591).
func TestAWakeWhileTheLockIsTakenPassesOnceItIsFree(t *testing.T) {
	f := newFixture(t)
	p := f.byWakes(&liveLeases{}, f.s)
	unlock, ok, err := pglock.For(f.s.DB).Try(f.ctx, "checkout-pass")
	if err != nil || !ok {
		t.Fatalf("the pass's lock: %v %v", ok, err)
	}
	made, refused, _ := p.count()
	f.s.Kick()
	f.within("the pass is refused", func() bool { _, n, _ := p.count(); return n > refused })
	if n, _, _ := p.count(); n != made {
		t.Fatal("a pass ran while the lock was taken")
	}
	unlock()
	f.within("the pass is made", func() bool { n, _, _ := p.count(); return n > made })
}

// A command that waits for memory starts once the limit is applied, as the stream tells it.
func TestAStepStartsOnTheLiveLimitAlone(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(strings.Replace(stepsWith(waitForGo),
		"memory: 100", "memory: 1500", 1), "script: 'true'", "script: 'sleep 600'", 1))
	r, _ := f.folded()
	tgt.Capacity = 2500
	f.until("the fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	tgt.Take(1100)
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the build waits for memory", func() bool {
		c := tgt.Requests()[0]
		return c.RequestedMB == 1500 && c.GrantedMB < 1500
	})
	l := &liveLeases{}
	p := f.byWakes(l, f.s)
	f.after(p, func() { l.tell(tgt.Requests()[0], leases.StateRunning) }) // known, with the limit it had
	tgt.Take(-1100)
	time.Sleep(300 * time.Millisecond)
	if f.stepIs(r.ID, "build", apigen.ReleaseStepStateRunning.String())() {
		t.Fatal("the build started before anything was told")
	}
	c := tgt.Requests()[0]
	c.GrantedMB = 1500
	l.tell(c, leases.StateRunning)
	f.within("the build runs", f.stepIs(r.ID, "build", apigen.ReleaseStepStateRunning.String()))
	f.runsOnce(tgt, r.ID, "build")
}

// A step that is cancelled, or whose fold is replaced, while its container's end is told stays what it is:
// the end is no failure of the step, and starts nothing again.
func TestALiveEndAgainstACancelAndANewFold(t *testing.T) {
	f, tgt, id := pipelined(t, 2, waitForGo)
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	run := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	c := tgt.Requests()[0]
	l := &liveLeases{}
	f.byWakes(l, f.s)

	if _, err := f.s.Cancel(f.ctx, id, run.ID, "a person", "not wanted"); err != nil {
		t.Fatal(err)
	}
	l.tell(c, leases.StateRunning, leases.StateExited, leases.StateEnding, leases.StateEnded, leases.StateRunning)
	time.Sleep(300 * time.Millisecond)
	if n := commands(tgt, run.ID); n != 1 || f.failure(run.ID) != checkout.FailCancelled || f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch").ID != run.ID {
		t.Fatalf("%d commands, failed for %q: %s", n, f.failure(run.ID), f.describe())
	}

	// The new fold's fetch runs, and the old container's end comes after that.
	f.fold(f.request(id), requests.Folded, nil)
	wakes := func(state string) func() bool {
		return func() bool { f.s.Kick(); return f.stepIs(id, "fetch", state)() }
	}
	f.within("the new fold's fetch runs", wakes(apigen.ReleaseStepStateRunning.String()))
	l.tell(c, leases.StateEnding, leases.StateEnded, leases.StateExited)
	time.Sleep(300 * time.Millisecond)
	f.runsOnce(tgt, id, "fetch")
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.within("the new fold is ready", func() bool { f.s.Kick(); return f.all(id, checkout.Ready)() })
}

// A container that ended while nobody listened: the first connect after the start wakes the pass that
// finds it, and the step runs again.
func TestAnEndMissedOverARestartIsFoundOnTheFirstConnect(t *testing.T) {
	f, tgt, id := pipelined(t, 2, waitForGo)
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	f.restart()
	l := &liveLeases{}
	f.byWakes(l, f.s) // its first pass finds the container alive
	tgt.Lose(tgt.Requests()[0].ID)
	l.mu.Lock()
	ready := l.open[0].Ready
	l.mu.Unlock()
	f.within("the fetch runs again", func() bool {
		ready() // each connect wakes one pass
		return len(tgt.Requests()) == 2 && f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String())()
	})
}
