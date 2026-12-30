package imagebuilder_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// What two calls at once do to a builder, and what one does to it that waits.

// waits runs f beside the test and returns once f waits for a lock in the database or
// has ended; done ends with f.
func (e *env) waits(f func()) (done chan struct{}) {
	e.t.Helper()
	done = make(chan struct{})
	go func() { defer close(done); f() }()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Millisecond) {
		select {
		case <-done:
			return done
		default:
		}
		var waiting bool
		e.must(e.s.DB.QueryRow(e.t.Context(), `select exists (select 1 from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock' and query like '%release_image_builder%')`).Scan(&waiting))
		if waiting {
			return done
		}
		if time.Now().After(deadline) {
			e.t.Fatal("it neither waits nor ends")
		}
	}
}

func (e *env) locked() (*store.Queries, pgx.Tx) {
	e.t.Helper()
	tx, err := e.s.DB.Begin(e.t.Context())
	e.must(err)
	e.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	q := store.Open(tx)
	_, err = q.LockImageBuilder(e.t.Context(), node)
	e.must(err)
	return q, tx
}

func TestABuildDoesNotStartWhileAnExchangeIsDecided(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	q, tx := e.locked()
	var got string
	var err error
	done := e.waits(func() { got, _, err = e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x") })
	e.must(q.SetImageBuilderExchanging(t.Context(), store.SetImageBuilderExchangingParams{NodeID: node, ContainerID: e.row().ContainerID, Exchanging: true, Now: e.clock.now()}))
	e.must(tx.Commit(t.Context()))
	<-done
	if !errors.Is(err, target.ErrNoSharedBuilder) {
		t.Errorf("a build started in a builder that is exchanged: %q %v", got, err)
	}
}

func TestAnExchangeSeesABuildThatIsJustStarting(t *testing.T) {
	for name, change := range map[string]func(e *env){
		"exchange":   func(e *env) { e.image = "registry/tools@sha256:2"; e.converge(); e.clock.pass(3 * time.Minute) },
		"switch off": func(e *env) { e.disable() },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.request("a1", "lease-1", node)
			e.up()
			change(e)
			q, tx := e.locked()
			done := e.waits(func() { _ = e.s.Converge(t.Context()) })
			e.must(q.BeginSharedBuild(t.Context(), store.BeginSharedBuildParams{LeaseID: "lease-1", BuildID: "b1", ContainerID: e.row().ContainerID,
				RequestID: "a1", Image: "x", StartedAt: e.clock.now()}))
			e.must(tx.Commit(t.Context()))
			<-done
			if e.nodes.count("put") != 1 || e.nodes.count("give up") != 0 {
				t.Errorf("the builder went under a build that had just started: %q", e.nodes.calls)
			}
		})
	}
}

func TestOneProcessAtATimeLooksAtABuilder(t *testing.T) {
	e := setup(t)
	second := e.process(secondPool(t, e.s.DB))
	e.enable()
	calls := -1
	e.nodes.before["put"] = func() {
		delete(e.nodes.before, "put")
		before := e.nodes.count("get")
		e.must(second.Converge(t.Context()))
		calls = e.nodes.count("get") - before
	}
	e.converge()
	if calls != 0 {
		t.Errorf("a second process asked nodes-control %d times while the first one requested the builder", calls)
	}
}

// The setting changes between the look at it and the request.
func TestABuilderSwitchedOffWhileItIsAskedForIsNotRequested(t *testing.T) {
	e := setup(t)
	login := e.s.Login
	e.s.Login = func(ctx context.Context, id string) (*nodescontrol.RegistryLogin, error) {
		e.disable()
		return login(ctx, id)
	}
	e.enable()
	e.converge()
	e.converge()
	if rows, _ := e.s.List(t.Context()); e.nodes.count("put") != 0 || len(rows) != 0 {
		t.Errorf("a node that is off got a builder: %q %+v", e.nodes.calls, rows)
	}
}

// Switched on again while nodes-control gives the builder up.
func TestNoBuildGetsABuilderThatIsBeingGivenUp(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	id := e.row().ContainerID
	e.disable()
	var err error
	e.nodes.before["give up"] = func() {
		delete(e.nodes.before, "give up")
		e.enable()
		if e.s.Ready(t.Context(), node) {
			t.Error("it is usable while it is given up")
		}
		_, _, err = e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x")
	}
	// Its answer is lost, too: the next look goes on with it.
	e.nodes.lose["give up"] = true
	e.converge()
	delete(e.nodes.lose, "give up")
	if !errors.Is(err, target.ErrNoSharedBuilder) {
		t.Errorf("a build got the builder that is given up: %v", err)
	}
	e.converge()
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if live := e.nodes.live(); !e.nodes.givenUp[id] || len(live) != 1 || live[0] == id || live[0] != e.row().ContainerID || !e.s.Ready(t.Context(), node) {
		t.Errorf("after switching on again there are %q; %+v", live, e.row())
	}
	if !slices.Contains(e.daemon.forgotten, id) {
		t.Error("the token of the old builder stays")
	}
}

func TestABuildNobodyEndsCountsForTenMinutes(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "x")
	for pass, open := range map[time.Duration]int32{9 * time.Minute: 1, 11 * time.Minute: 0} {
		e.exec(`update release_shared_build set started_at = $1, ended_at = null`, e.clock.now().Add(-pass))
		e.converge()
		if rows, _ := e.s.List(t.Context()); rows[0].Builds != open {
			t.Errorf("after %s there are %d open builds, want %d", pass, rows[0].Builds, open)
		}
	}
}

func TestAStoppedBuilderStaysStopped(t *testing.T) {
	for name, stop := range map[string]func(c *nodescontrol.Container){
		"stopped": func(c *nodescontrol.Container) {
			c.State, c.Wanted = nodescontrol.StateStopped, nodescontrol.StateStopped
		},
		"exited while it stops": func(c *nodescontrol.Container) {
			c.State, c.Wanted = nodescontrol.StateExited, nodescontrol.StateStopped
		},
		"stopped, asked to run": func(c *nodescontrol.Container) { c.State = nodescontrol.StateStopped },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.up()
			stop(e.nodes.containers[e.row().ContainerID])
			e.image = "registry/tools@sha256:2"
			mb := int32(8192)
			e.must(e.s.Enable(t.Context(), node, &mb, "somebody"))
			for range 3 {
				e.clock.pass(3 * time.Minute)
				e.converge()
			}
			if e.nodes.count("put") != 1 || e.nodes.count("start") != 0 || e.nodes.count("memory") != 0 || e.s.Ready(t.Context(), node) {
				t.Errorf("somebody stopped it, and it was asked for: %q", e.nodes.calls)
			}
		})
	}
}

// The answer to an exchange was lost, and then the old request is wanted again: what
// runs is the new one, so the exchange has to be asked for all the same.
func TestAnExchangeWhoseAnswerWasLostIsTakenBack(t *testing.T) {
	e := setup(t)
	e.up()
	old := e.image
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.nodes.lose["put"] = true
	e.converge()
	delete(e.nodes.lose, "put")
	if e.nodes.last.Image != e.image || !e.row().Exchanging {
		t.Fatalf("no exchange was begun: %+v", e.row())
	}
	e.image = old
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if e.nodes.last.Image != old || e.nodes.count("put") != 3 || !e.s.Ready(t.Context(), node) {
		t.Errorf("the builder stays as it was exchanged: %q %+v", e.nodes.last.Image, e.row())
	}
}

func TestAMemoryChangeKeepsTheAddress(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	address := e.up()
	mb := int32(8192)
	e.must(e.s.Enable(t.Context(), node, &mb, "x"))
	e.converge()
	if e.nodes.count("memory") != 1 || e.begin("lease-1", "b1", "x") != address {
		t.Errorf("not usable after a memory change: %+v", e.row())
	}
	// A new generation has no address before its name is known.
	e.end("lease-1", "b1")
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	if r := e.row(); r.Address != "" || e.nodes.count("put") != 2 {
		t.Errorf("after an exchange it is %+v", r)
	}
}

func TestTheMemoryChangesWhileAnUpdateWaits(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "x")
	e.image = "registry/tools@sha256:2"
	e.converge()
	mb := int32(8192)
	e.must(e.s.Enable(t.Context(), node, &mb, "x"))
	e.clock.pass(5 * time.Minute)
	e.converge()
	if n := e.nodes.count("memory"); n != 1 || e.nodes.count("put") != 1 {
		t.Errorf("the memory was changed %d times while a build holds the update up", n)
	}
}

// The builder ended while an update waits, and a build that began in it goes on in its
// request's own.
func TestAnEndedBuilderIsExchangedAtOnce(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "x")
	e.image = "registry/tools@sha256:2"
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if e.nodes.count("put") != 2 || e.nodes.last.Image != e.image || !e.s.Ready(t.Context(), node) {
		t.Errorf("an ended builder is %+v, asked for with %q", e.row(), e.nodes.calls)
	}
}

func TestABuildWhoseAskFailedStaysOpenForTenMinutes(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.runner.err = target.ErrNotReady
	_, _, _ = e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x")
	e.runner.err = target.ErrNoSharedBuilder
	_, _, _ = e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x")
	e.clock.pass(11 * time.Minute)
	e.converge()
	if rows, _ := e.s.List(t.Context()); rows[0].Builds != 0 {
		t.Error("it is still open after 11 minutes")
	}
}

// Two versions of the service that want two containers, in turns.
func TestTwoVersionsDoNotExchangeInTurns(t *testing.T) {
	e := setup(t)
	e.up()
	for i := range 40 {
		e.image = []string{"registry/tools@sha256:1", "registry/tools@sha256:2"}[i%2]
		e.clock.pass(15 * time.Second)
		e.converge()
	}
	if n := e.nodes.count("put"); n != 1 {
		t.Errorf("exchanged %d times", n-1)
	}
}

func TestALateRequestAfterOffIsWaitedFor(t *testing.T) {
	e := setup(t)
	e.nodes.refuse["put"] = errLost
	e.enable()
	e.converge()
	delete(e.nodes.refuse, "put")
	e.disable()
	e.converge()
	if rows, _ := e.s.List(t.Context()); len(rows) != 1 {
		t.Fatal("the row went while the request may be on its way")
	}
	e.clock.pass(2 * time.Minute)
	e.converge()
	if rows, _ := e.s.List(t.Context()); len(rows) != 0 {
		t.Errorf("the row stays: %+v", rows)
	}
}
