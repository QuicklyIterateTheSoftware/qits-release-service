package checkout_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// tokenFixture is a folded request on the pipeline runner whose tokens die
// when they are deleted, as at the real git host (qits-4732). Every command
// waits, before it does anything, until open is called.
type tokenFixture struct {
	*fixture
	id      string
	gate    string
	starved atomic.Bool
}

func newTokenFixture(t *testing.T) *tokenFixture {
	t.Helper()
	f := &tokenFixture{fixture: newFixture(t)}
	f.creds.mortal, f.creds.values = f.srv, map[string]string{}
	f.usePipeline(4)
	dir := t.TempDir()
	f.gate = filepath.Join(dir, "open")
	wait := filepath.Join(dir, "wait.sh")
	if err := os.WriteFile(wait, []byte("while [ ! -e '"+f.gate+"' ]; do sleep 0.02; done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.tgt.Env = append(f.tgt.Env, "BASH_ENV="+wait)
	f.broken.starved = f.starved.Load
	r, _ := f.folded()
	f.id = r.ID
	return f
}

// open lets the commands run.
func (f *tokenFixture) open() {
	f.t.Helper()
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// hooks sets what happens around the start of a command, and once a token
// is issued.
func (f *tokenFixture) hooks(issued, before func(), after func() error) {
	f.creds.mu.Lock()
	f.creds.issued = issued
	f.creds.mu.Unlock()
	f.broken.mu.Lock()
	f.broken.before, f.broken.after = before, after
	f.broken.mu.Unlock()
}

// fetched wants the checkout, the first command with a token, done in one
// attempt and one command, and no token left once nothing runs.
func (f *tokenFixture) fetched() {
	f.t.Helper()
	f.open()
	f.until("the checkout ends", func() bool {
		s := f.step(f.id, apigen.ReleaseWorktreeKindFold.String(), dsl.CheckoutStepName)
		return s.State.String() == apigen.ReleaseStepStateSucceeded.String() || s.State.String() == apigen.ReleaseStepStateFailed.String()
	})
	s := f.step(f.id, apigen.ReleaseWorktreeKindFold.String(), dsl.CheckoutStepName)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || s.Attempt != 1 {
		f.t.Fatalf("the checkout is %s after %d attempts: %s", s.State, s.Attempt, detail(s.Detail))
	}
	f.ranIn(f.id, dsl.CheckoutStepName)
	f.until("the request is ready", f.all(f.id, checkout.Ready))
	c := f.clock()
	c.add(checkout.OrphanAge + 1e9)
	f.pass()
	if n := f.creds.liveCount(); n != 0 {
		f.t.Fatalf("%d tokens left behind", n)
	}
}

// checkoutIs says whether the fold's checkout is in state.
func (f *tokenFixture) checkoutIs(state string) func() bool {
	return f.stepIs(f.id, dsl.CheckoutStepName, state)
}

// An ask of a step with a token is cut off at each of its points, and asked
// again by the same process and by a new one: the command that runs has a
// token that lives (qits-4732).
func TestAnAskCutOffLeavesItsCommandALivingToken(t *testing.T) {
	parallel(t)
	cuts := map[string]func(f *tokenFixture, cut func()){
		"token issued and not stored":           func(f *tokenFixture, cut func()) { f.hooks(cut, nil, nil) },
		"token stored and command not started":  func(f *tokenFixture, cut func()) { f.hooks(nil, cut, nil) },
		"command started and answer not stored": func(f *tokenFixture, cut func()) { f.hooks(nil, nil, func() error { cut(); return nil }) },
		"command started and answer never came": func(f *tokenFixture, cut func()) {
			f.hooks(nil, nil, func() error { cut(); return errors.New("connection reset") })
		},
	}
	for name, at := range cuts {
		for again, restart := range map[string]bool{"the same process": false, "a new process": true} {
			t.Run(name+"/"+again, func(t *testing.T) {
				f := newTokenFixture(t)
				ctx, cancel := context.WithCancel(f.ctx)
				defer cancel()
				at(f, cancel)
				for i := 0; ctx.Err() == nil; i++ {
					if i > 20 {
						t.Fatalf("no step was asked for:%s", f.describe())
					}
					_ = f.s.Pass(ctx)
				}
				f.hooks(nil, nil, nil)
				if restart {
					f.restart()
				}
				f.pass()
				f.pass()
				f.fetched()
			})
		}
	}
}

// The start of a command that ran and whose answer never came, with the
// process alive: the next pass finds the command, with its token.
func TestAStartWithoutAnAnswerKeepsItsToken(t *testing.T) {
	f := newTokenFixture(t)
	f.hooks(nil, nil, func() error { return errors.New("connection reset") })
	f.until("the checkout is asked for", func() bool { return len(f.tgt.Ran()) > 0 })
	f.hooks(nil, nil, nil)
	f.fetched()
}

// The case of 2026-12-22 13:53:25Z (qworo-rr-85, step 213088): the old
// process holds a step for release memory; the new one, which cannot see
// that, asks for it anew with a new token and holds it too. Whichever starts
// it, the command has the token that lives.
func TestTwoProcessesHoldOneStep(t *testing.T) {
	parallel(t)
	for _, first := range []string{"the old process", "the new process"} {
		t.Run(first+" starts it", func(t *testing.T) {
			f := newTokenFixture(t)
			f.starved.Store(true)
			f.until("the old process holds it", f.checkoutIs(apigen.ReleaseStepStateLeased.String()))
			old := f.s
			f.restart()
			// It asks anew, with another token, and holds the step in the same pass (qits-5591).
			id := f.step(f.id, apigen.ReleaseWorktreeKindFold.String(), dsl.CheckoutStepName).ID
			token := func() string {
				run, err := f.q.GetStepRun(f.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return detail(run.CredentialID)
			}
			before := token()
			f.pass()
			if !f.checkoutIs(apigen.ReleaseStepStateLeased.String())() || token() == before {
				t.Fatalf("the new process does not hold it with a token of its own: %s", f.describe())
			}
			fresh := f.s
			f.starved.Store(false)
			turns := []*checkout.Service{old, fresh}
			if first == "the new process" {
				turns = []*checkout.Service{fresh, old}
			}
			for range 3 {
				for _, f.s = range turns {
					f.pass()
				}
			}
			f.s = fresh
			f.fetched()
		})
	}
}

// A process that lost its advisory lock goes on with its pass while another
// one passes: it starts no command with the token the other one replaced.
func TestAProcessThatLostItsLockStartsNoReplacedToken(t *testing.T) {
	f := newTokenFixture(t)
	f.starved.Store(true)
	f.until("the checkout is held", f.checkoutIs(apigen.ReleaseStepStateLeased.String()))
	old := f.s
	// A pool of its own: a second process.
	pool, err := db.Open(f.ctx, old.DB.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f.restart()
	f.s.DB = pool
	fresh := f.s
	f.starved.Store(false)
	entered, inside := false, false
	f.broken.starved = func() bool {
		if entered {
			// The new process only holds the command: no memory for it yet.
			return inside
		}
		entered, inside = true, true
		// The old process is about to start its command: its lock goes.
		var n int
		if err := pool.QueryRow(f.ctx, `select count(*) from (
			select pg_terminate_backend(pid) as terminated from pg_locks
			where locktype = 'advisory' and granted
			and database = (select oid from pg_database where datname = current_database())
			and (classid::bigint << 32 | objid::bigint) = hashtextextended(current_schema() || ':checkout-pass', 0)
		) t where terminated`).Scan(&n); err != nil {
			t.Error(err)
		} else if n != 1 {
			t.Errorf("terminated %d lock backends, want 1", n)
		}
		for range 2 {
			if err := fresh.Pass(f.ctx); err != nil {
				t.Error(err)
			}
		}
		inside = false
		return false
	}
	f.s = old
	f.pass()
	if !entered {
		t.Fatal("the old process never came to the start")
	}
	f.pass()
	f.s = fresh
	f.fetched()
}

// A target that does not answer whether the command of an ask runs: the
// token stays until it does.
func TestATokenStaysWhileItIsUnknownWhetherItsCommandRuns(t *testing.T) {
	f := newTokenFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.hooks(nil, nil, func() error { cancel(); return nil })
	for ctx.Err() == nil {
		_ = f.s.Pass(ctx)
	}
	f.hooks(nil, nil, nil)
	f.restart()
	before := f.creds.liveCount()
	f.broken.breakNext("State", 1)
	f.pass()
	s := f.step(f.id, apigen.ReleaseWorktreeKindFold.String(), dsl.CheckoutStepName)
	if s.State.String() != apigen.ReleaseStepStateStarting.String() || !strings.Contains(detail(s.Detail), "asked again") || f.creds.liveCount() != before || len(f.creds.deleted) != 0 {
		t.Fatalf("%s %s, %d tokens, deleted %v", s.State, detail(s.Detail), f.creds.liveCount(), f.creds.deleted)
	}
	f.fetched()
}

// A step superseded after its ask was cut off: its command, which no answer
// names, is found and stopped before its token goes.
func TestASupersededAskThatWasCutOffStopsItsCommand(t *testing.T) {
	f := newTokenFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.hooks(nil, nil, func() error { cancel(); return nil })
	for ctx.Err() == nil {
		_ = f.s.Pass(ctx)
	}
	f.hooks(nil, nil, nil)
	f.restart()
	f.setState(f.id, "WITHDRAWN", nil)
	f.until("the step is superseded", f.checkoutIs(apigen.ReleaseStepStateSuperseded.String()))
	ran := f.tgt.Ran()
	st, err := f.tgt.State(f.ctx, ran[0].ContainerID, ran[0].ExecID)
	if err != nil || st.State == target.ExecRunning {
		t.Fatalf("its command is %s, %v", st.State, err)
	}
}
