package daemontarget_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// stored writes c's row as internal/checkout does, with no request.
func (e *env) stored(c target.Container, owner string) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.t.Context(), "alter table release_container drop constraint if exists release_container_request_id_fkey"); err != nil {
		e.t.Fatal(err)
	}
	q := store.Open(e.pool)
	r, err := q.InsertContainer(e.t.Context(), store.InsertContainerParams{RequestID: "req-" + owner, OwnerRef: owner, Image: tools, FoldGeneration: 1, CreatedAt: time.Now()})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := q.SetContainerID(e.t.Context(), store.SetContainerIDParams{ID: r.ID, ContainerID: &c.ID, UpdatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) giveUp(c target.Container) bool {
	e.t.Helper()
	given, err := e.dt.GiveUp(e.t.Context(), c.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return given
}

// blocked says that nothing comes from ch for a while.
func blocked[T any](t *testing.T, ch <-chan T) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("it did not wait: %+v", v)
	case <-time.After(300 * time.Millisecond):
	}
}

// drop ends d's connection and waits until the door knows it.
func (e *env) drop(d *daemon, c target.Container) {
	e.t.Helper()
	_ = d.c.CloseNow()
	eventually(e.t, "the connection is gone", func() bool { return !e.hub.Connected(c.ID) })
}

func ending(err error) bool {
	return errors.Is(err, target.ErrNotReady) && strings.Contains(err.Error(), "being ended")
}

// A container that was given up is offered nothing: not a step, not a build,
// not an offer again after a reconnect.
func TestAContainerGivenUpGetsNoOffer(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	e.stored(c, "a")
	if !e.giveUp(c) || !e.giveUp(c) {
		t.Fatal("not given up")
	}
	d := e.connect(c, "a")
	if _, err := e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-1-1", Script: "true"}); !ending(err) {
		t.Fatal(err)
	}
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !ending(err) {
		t.Fatal(err)
	}
	d.quiet()
	if r := e.rows(c.ID); len(r) != 0 {
		t.Fatalf("%+v", r)
	}
	e.want()
	// While its daemon is connected no container is given up.
	other := e.start("b")
	e.stored(other, "b")
	e.connect(other, "b")
	if e.giveUp(other) {
		t.Fatal("given up with its daemon")
	}
}

// An offer whose daemon went before it answered keeps the container, until the
// daemon connects again without it. Then it is offered again, but not to a
// container given up meanwhile.
func TestAReconnectSendsNoOfferToAContainerGivenUp(t *testing.T) {
	for _, given := range []bool{false, true} {
		e := setup(t)
		e.dt.OfferWait = 100 * time.Millisecond
		c := e.start("a")
		e.stored(c, "a")
		x := target.Exec{ID: "step-1-1", Script: "true"}
		d := e.connect(c, "a")
		got := e.runAsync(c.ID, x)
		d.run()
		e.drop(d, c)
		<-got
		if e.giveUp(c) {
			t.Fatal("given up with an offer out")
		}
		if given {
			// The mark alone, as if the decision had come first.
			if _, err := e.pool.Exec(t.Context(), "update release_container set daemon_given_up_at = now() where container_id = $1", c.ID); err != nil {
				t.Fatal(err)
			}
		}
		again := e.connect(c, "a")
		if r := e.rows(c.ID); len(r) != 0 {
			t.Fatalf("%+v", r)
		}
		again.quiet()
		_, err := e.dt.Run(t.Context(), c.ID, x)
		if given {
			if !ending(err) {
				t.Fatal(err)
			}
			again.quiet()
		} else if r := again.run(); r.Key != x.ID {
			t.Fatalf("%+v", r)
		}
	}
}

// An offer that is being stored holds the decision, which then finds it.
func TestTheOfferComesFirst(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	e.stored(c, "a")
	in, let := make(chan struct{}), make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(let) }) }
	defer letGo()
	offered := make(chan error, 1)
	go func() {
		offered <- daemonhost.Offering(t.Context(), e.pool, c.ID, func(q *store.Queries) error {
			_, err := q.OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: c.ID, Key: "step-1-1"})
			close(in)
			<-let
			return err
		})
	}()
	<-in
	given := make(chan bool, 1)
	go func() {
		g, err := daemonhost.GiveUp(t.Context(), e.pool, c.ID, time.Now())
		given <- g || err != nil
	}()
	blocked(t, given)
	letGo()
	if err := <-offered; err != nil {
		t.Fatal(err)
	}
	if <-given {
		t.Fatal("given up beside an offer")
	}
}

// A decision that is being stored holds the offers, which then find it.
func TestTheDecisionComesFirst(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	e.stored(c, "a")
	d := e.connect(c, "a")
	for _, x := range []target.Exec{{ID: "step-2-1", Script: "true"}, build()} {
		if _, err := e.pool.Exec(t.Context(), "update release_container set daemon_given_up_at = null"); err != nil {
			t.Fatal(err)
		}
		// GiveUp's own statements, stopped before its commit.
		tx, err := e.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		q := store.Open(tx)
		row, err := q.LockLiveContainer(t.Context(), &c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.GiveUpContainer(t.Context(), store.GiveUpContainerParams{ID: row.ID, GivenUpAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		got := e.runAsync(c.ID, x)
		blocked(t, got)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r := <-got; !ending(r.err) {
			t.Fatalf("%s: %+v", x.ID, r)
		}
	}
	d.quiet()
	if r := e.rows(c.ID); len(r) != 0 {
		t.Fatalf("%+v", r)
	}
}

// A step with no stored end keeps its container: one that runs, and one whose
// offer has no answer. One that ended does not, nor one whose end was asked
// for a minute ago, which its daemon can no longer say.
func TestAStepWithNoEndKeepsItsContainer(t *testing.T) {
	for _, state := range []string{"OFFERED", "RUNNING", "EXITED"} {
		e := setupShared(t)
		c := e.start("a")
		e.stored(c, "a")
		d := e.connect(c, "a")
		got := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true"})
		d.run()
		if state != "OFFERED" {
			d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
			<-got
		}
		if state == "EXITED" {
			code, at := 0, time.Now()
			d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: "step-1-1", State: daemonproto.StateExited, ExitCode: &code, EndedAt: &at}})
		}
		e.waitRow(c.ID, "step-1-1", state)
		e.drop(d, c)
		if given := e.giveUp(c); given != (state == "EXITED") {
			t.Fatalf("%s: given up %v", state, given)
		}
		if state == "EXITED" {
			continue
		}
		open, err := e.dt.OpenSteps(t.Context(), c.ID)
		if err != nil || len(open) != 1 || open[0] != (target.OpenStep{Key: "step-1-1", Offered: state == "OFFERED"}) {
			t.Fatalf("%+v %v", open, err)
		}
		if err := e.dt.Withdraw(t.Context(), c.ID, "step-1-1"); err != nil {
			t.Fatal(err)
		}
		if asked := e.rows(c.ID)[0].CancelRequestedAt != nil; asked != (state == "OFFERED") {
			t.Fatalf("%s: a withdrawal asked for the end: %v", state, asked)
		}
		_ = e.dt.Cancel(t.Context(), c.ID, "step-1-1")
		e.later(50 * time.Second)
		if e.giveUp(c) {
			t.Fatal("given up while the offer may be on its way")
		}
		e.later(11 * time.Second)
		if !e.giveUp(c) {
			t.Fatal("a stopped step keeps its container")
		}
	}
}

// The door says why it refused a container's daemon last, until it admits it.
func TestTheDoorRemembersARefusal(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	if s := e.dt.Daemon(c.ID, "a"); s != (target.Daemon{}) {
		t.Fatalf("%+v", s)
	}
	if _, _, err := e.dial(e.token("a").Token, daemonproto.Hello{LeaseID: "another"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); e.dt.Daemon(c.ID, "a").Refused == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no refusal")
		}
	}
	d := e.connect(c, "a")
	if s := e.dt.Daemon(c.ID, "a"); s.Refused != "" || !s.Connected || s.Seen.IsZero() {
		t.Fatalf("%+v", s)
	}
	_ = d.c.CloseNow()
	for e.hub.Connected(c.ID) {
		time.Sleep(time.Millisecond)
	}
	if s := e.dt.Daemon(c.ID, "a"); s.Seen.IsZero() {
		t.Fatalf("%+v", s)
	}
}
