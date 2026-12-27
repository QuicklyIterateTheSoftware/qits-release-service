package daemontarget_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// A step's row goes only once it is certain that its daemon has not the step: a
// Refused is sent again until it is acknowledged, and may be about an older
// offer than the one the daemon has just taken (qits-5338).

func (e *env) refuse(d *daemon, key string) {
	e.t.Helper()
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: key, Busy: true, Reason: "4 run"})
	d.ack(daemonproto.TypeRefused, key)
}

// The Refused of the first offer comes again after the second one was taken, and
// the connection ends before Started arrives.
func TestARepeatedRefusedKeepsTheRowOfANewerOffer(t *testing.T) {
	for _, build := range []bool{false, true} {
		for name, answer := range map[string]bool{"the daemon says it has the step": true, "the connection ends first": false} {
			t.Run(fmt.Sprintf("%s, a build %v", name, build), func(t *testing.T) {
				e := setupShared(t)
				x := target.Exec{ID: "step-1-1", Script: "true"}
				if build {
					x.Env = map[string]string{target.EnvSharedBuild: "img"}
				}
				var taken atomic.Bool
				asked := make(chan struct{}, 4)
				e.asked = func(string) (bool, bool) {
					if !taken.Load() {
						return false, true
					}
					asked <- struct{}{}
					return true, answer
				}
				c := e.start("a")
				e.stored(c, "a")
				d := e.connect(c, "a")
				for range 2 {
					got := e.runAsync(c.ID, x)
					d.run()
					if taken.Load() {
						break
					}
					e.refuse(d, x.ID)
					if r := <-got; !errors.Is(r.err, target.ErrBusy) {
						t.Fatal(r)
					}
					eventually(t, "the refusal is settled", func() bool {
						open, err := e.dt.OpenSteps(t.Context(), c.ID)
						return err == nil && len(open) == 0
					})
					taken.Store(true)
				}
				e.refuse(d, x.ID)
				select {
				case <-asked:
				case <-time.After(patience):
					t.Fatal("the daemon is not asked")
				}
				time.Sleep(100 * time.Millisecond) // the row would be gone by now
				e.drop(d, c)
				if r := e.rows(c.ID); len(r) != 1 || r[0].State != daemonhost.Offered || r[0].UnheldAt != nil {
					t.Fatalf("%+v", r)
				}
				if e.giveUp(c) {
					t.Fatal("given up under a step that runs")
				}
				// It says so once it is back.
				at := time.Now()
				e.connect(c, "a", daemonproto.Step{Key: x.ID, State: daemonproto.StateRunning, StartedAt: &at})
				e.waitRow(c.ID, x.ID, daemonhost.Running)
			})
		}
	}
}

// A step that was refused, and that the daemon says it has not, keeps no
// container when the daemon goes away: also a build, whose row stays.
func TestAnHonestRefusalKeepsNoContainer(t *testing.T) {
	for _, env := range []map[string]string{nil, {target.EnvSharedBuild: "img"}} {
		e := setupShared(t)
		c := e.start("a")
		e.stored(c, "a")
		d := e.connect(c, "a")
		got := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Env: env})
		d.run()
		e.refuse(d, "step-1-1")
		<-got
		eventually(t, "the refusal is settled", func() bool {
			open, err := e.dt.OpenSteps(t.Context(), c.ID)
			return err == nil && len(open) == 0
		})
		e.drop(d, c)
		if !e.giveUp(c) {
			t.Fatalf("not given up: %+v", e.rows(c.ID))
		}
	}
}

// A daemon that goes away between its Refused and its answer: the row stays, and
// with it the container, until it connects again.
func TestARefusalThatIsNotSettledKeepsTheContainer(t *testing.T) {
	e := setup(t)
	e.asked = func(string) (bool, bool) { return false, false }
	c := e.start("a")
	e.stored(c, "a")
	d := e.connect(c, "a")
	got := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true"})
	d.run()
	e.refuse(d, "step-1-1")
	<-got
	e.drop(d, c)
	if e.giveUp(c) {
		t.Fatal("given up though nobody knows")
	}
	e.drop(e.connect(c, "a"), c)
	if !e.giveUp(c) {
		t.Fatalf("%+v", e.rows(c.ID))
	}
}

// The daemon says that it has not the step while a newer offer is on its way: the
// row is that offer's.
func TestASettledRefusalKeepsANewerOffer(t *testing.T) {
	for _, env := range []map[string]string{nil, {target.EnvSharedBuild: "img"}} {
		e := setupShared(t)
		asked, answer := make(chan struct{}, 1), make(chan struct{})
		e.asked = func(string) (bool, bool) { asked <- struct{}{}; <-answer; return false, true }
		c := e.start("a")
		e.stored(c, "a")
		d := e.connect(c, "a")
		x := target.Exec{ID: "step-1-1", Script: "true", Env: env}
		got := e.runAsync(c.ID, x)
		d.run()
		e.refuse(d, x.ID)
		<-got
		select {
		case <-asked:
		case <-time.After(patience):
			t.Fatal("the daemon is not asked")
		}
		first := *e.rows(c.ID)[0].Offer
		e.runAsync(c.ID, x)
		eventually(t, "the second offer is stored", func() bool { return *e.rows(c.ID)[0].Offer != first })
		close(answer)
		d.run()
		time.Sleep(100 * time.Millisecond) // the row would be gone by now
		if r := e.rows(c.ID); len(r) != 1 || r[0].UnheldAt != nil {
			t.Fatalf("%+v", r)
		}
		e.drop(d, c)
		if e.giveUp(c) {
			t.Fatal("given up under a step that may run")
		}
	}
}

// What the daemon said and could not be stored makes its later word uncertain:
// the row stays until a Hello.
func TestNothingIsSettledOnceAFrameWasNotStored(t *testing.T) {
	e := setup(t)
	db := &deaf{DBTX: e.pool, missed: make(chan struct{})}
	e.replace(e.fake.Preparers, db)
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	e.stored(c, "a")
	d := e.connect(c, "a")
	got := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true"})
	d.run()
	<-got
	db.on.Store(true)
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	<-db.missed
	e.refuse(d, "step-1-1")
	time.Sleep(200 * time.Millisecond) // the row would be gone by now
	if r := e.rows(c.ID); len(r) != 1 || r[0].State != daemonhost.Offered {
		t.Fatalf("%+v", r)
	}
}

// A Hello that another process handles late says nothing of an offer, or a step
// that started, on the connection its daemon made since.
func TestALateHelloOfAnotherProcessKeepsWhatIsNewer(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	first, url := e.hub, e.url
	g := &gate{DBTX: e.pool, held: make(chan struct{}), open: make(chan struct{})}
	e.replace(e.fake.Preparers, g)
	late, _, err := e.dial(e.token("a").Token, daemonproto.Hello{LeaseID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	<-g.held
	second := e.hub
	e.hub, e.url, e.dt.Hub = first, url, first
	d := e.connect(c, "a")
	e.dt.OfferWait = 100 * time.Millisecond
	started := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	<-started
	offered := e.runAsync(c.ID, target.Exec{ID: "step-2-1", Script: "true"})
	d.run()
	<-offered
	close(g.open)
	if a, ok := late.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	eventually(t, "the late connection is reconciled", func() bool { return second.Connected(c.ID) })
	if r := e.rows(c.ID); len(r) != 2 || r[0].State != daemonhost.Running || r[1].State != daemonhost.Offered {
		t.Fatalf("%+v", r)
	}
}

// deaf is a database that cannot store that a step started.
type deaf struct {
	store.DBTX
	on     atomic.Bool
	missed chan struct{}
	once   sync.Once
}

func (f *deaf) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.on.Load() && strings.Contains(sql, "StartDaemonStep ") {
		f.once.Do(func() { close(f.missed) })
		return failedRow{}
	}
	return f.DBTX.QueryRow(ctx, sql, args...)
}

func (f *deaf) Begin(ctx context.Context) (pgx.Tx, error) {
	return f.DBTX.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	}).Begin(ctx)
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return errors.New("the database is away") }

// The sequence with a real daemon: it refuses the step, the acknowledgement does
// not reach it, and on its next connection it takes the step before the Refused
// that it repeats is read. That it started is never stored.
func TestARealDaemonsRepeatedRefused(t *testing.T) {
	e := setup(t)
	db := &deaf{DBTX: e.pool, missed: make(chan struct{})}
	e.replace(e.fake.Preparers, db)
	e.hub.ReadTimeout = time.Second
	c := e.start("a")
	e.stored(c, "a")
	p := newProxy(t, address(e.url))
	ran := filepath.Join(t.TempDir(), "ran")
	// It refuses a step with a secret file while its directory for them is no
	// tmpfs, as it says.
	x := target.Exec{ID: "step-1-1", Script: "echo x >> " + ran + "; sleep 60", Workdir: "/tmp",
		Env: map[string]string{"A_TOKEN": "secret-value"}, SecretFiles: true}
	var tmpfs atomic.Bool
	e.serveDaemon(c, p, func(d *stepdaemon.Daemon) {
		d.ShmRoot = t.TempDir()
		d.IsTmpfs = func(string) (bool, string) {
			if !tmpfs.Load() {
				p.deafen()
			}
			return tmpfs.Load(), "ext4"
		}
	})
	if _, err := e.dt.Run(t.Context(), c.ID, x); !errors.Is(err, target.ErrNotReady) || !strings.Contains(err.Error(), "tmpfs") {
		t.Fatal(err)
	}
	p.die()
	eventually(t, "the door gives the connection up", func() bool { return !e.hub.Connected(c.ID) })
	tmpfs.Store(true)
	db.on.Store(true)
	// Called before the door reads the frames after the Hello.
	e.hub.OnConnected = func() {
		go func() { _, _ = e.dt.Run(context.Background(), c.ID, x) }()
		eventually(t, "the step starts", func() bool { _, err := os.Stat(ran); return err == nil })
	}
	p.heal(address(e.url))
	select {
	case <-db.missed:
	case <-time.After(patience):
		t.Fatal("the daemon never says that the step started")
	}
	time.Sleep(200 * time.Millisecond) // the row would be gone by now
	p.die()
	eventually(t, "the door gives the connection up", func() bool { return !e.hub.Connected(c.ID) })
	if r := e.rows(c.ID); len(r) != 1 || r[0].State != daemonhost.Offered {
		t.Fatalf("%+v", r)
	}
	if e.giveUp(c) {
		t.Fatal("given up under a step that runs")
	}
	db.on.Store(false)
	e.hub.OnConnected = nil
	p.heal(address(e.url))
	e.waitRow(c.ID, x.ID, daemonhost.Running)
	if b, _ := os.ReadFile(ran); string(b) != "x\n" {
		t.Fatalf("ran: %q", b)
	}
	if err := e.dt.Cancel(t.Context(), c.ID, x.ID); err != nil {
		t.Fatal(err)
	}
	e.waitRow(c.ID, x.ID, daemonhost.Cancelled)
}

// A step whose end was asked for and that is wanted again under the same key is
// offered once the daemon says that it has not the offer before.
func TestAStepWantedAgainAfterItsEndIsOfferedAnew(t *testing.T) {
	for _, env := range []map[string]string{nil, {target.EnvSharedBuild: "img"}} {
		e := setupShared(t)
		e.dt.OfferWait = 100 * time.Millisecond
		c := e.start("a")
		e.stored(c, "a")
		d := e.connect(c, "a")
		x := target.Exec{ID: "step-1-1", Script: "true", Env: env}
		got := e.runAsync(c.ID, x)
		d.run()
		<-got
		if err := e.dt.Cancel(t.Context(), c.ID, x.ID); err != nil {
			t.Fatal(err)
		}
		if f, ok := d.next().(*daemonproto.Cancel); !ok || f.Key != x.ID {
			t.Fatal(f)
		}
		if _, err := e.dt.Run(t.Context(), c.ID, x); !errors.Is(err, target.ErrNotReady) || !strings.Contains(err.Error(), "the end of the step") {
			t.Fatal(err)
		}
		d.quiet()
		eventually(t, "the offer before is settled", func() bool {
			open, err := e.dt.OpenSteps(t.Context(), c.ID)
			return err == nil && len(open) == 0
		})
		got = e.runAsync(c.ID, x)
		d.run()
		<-got
		if r := e.rows(c.ID); len(r) != 1 || r[0].CancelRequestedAt != nil || r[0].UnheldAt != nil {
			t.Fatalf("%+v", r)
		}
	}
}
