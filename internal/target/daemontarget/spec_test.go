package daemontarget_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/target/systemtarget"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// platform is a qits-system with two preparers, p-1 on t-1 and p-2 on t-2,
// and the database every process shares.
type platform struct {
	t    *testing.T
	pool *db.Pool
	idp  *testkit.Idp
	tk   *tokens
	sys  *targettest.PreparerSpecs
}

func newPlatform(t *testing.T) *platform {
	t.Helper()
	idp := testkit.NewIdp(t)
	return &platform{t: t, pool: testkit.Database(t), idp: idp,
		tk:  &tokens{t: t, idp: idp, live: map[string]idptokens.Live{}, minted: map[string]string{}},
		sys: &targettest.PreparerSpecs{On: map[string]string{"t-1": "p-1", "t-2": "p-2"}}}
}

// process is one qits-release: its own hub and door, and the image it wants.
type process struct {
	*env
	image string
}

func (p *platform) process(image string) *process {
	p.t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pr := &process{image: image}
	inner := systemtarget.New(p.sys, leases.LeaseSpec{Image: "tools"})
	inner.Pin = func(context.Context) (string, error) { return pr.image, nil }
	inner.RefreshEvery, inner.Logger = time.Nanosecond, log
	hub := &daemonhost.Hub{DB: p.pool, Preparers: inner.Preparers, Log: log, Lifetime: p.t.Context()}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, p.idp.Validator().Middleware()(hub))
	srv := httptest.NewServer(mux)
	p.t.Cleanup(srv.Close)
	pr.env = &env{t: p.t, pool: p.pool, idp: p.idp, tokens: p.tk, hub: hub, url: "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path}
	pr.dt = &daemontarget.Target{Inner: inner, Hub: hub, DB: p.pool, Tokens: p.tk, Logger: log, URL: "wss://door", OfferWait: 2 * time.Second}
	return pr
}

// pass is what a checkout pass asks of the target when nothing runs.
func (p *process) pass() error {
	p.t.Helper()
	if err := p.dt.SyncPreparer(p.t.Context(), true); err != nil {
		return err
	}
	return p.dt.SyncPreparer(p.t.Context(), false)
}

func (p *process) passes() {
	p.t.Helper()
	if err := p.pass(); err != nil {
		p.t.Fatal(err)
	}
}

// joins connects the daemon of lease's container, made from spec ("": it
// names none), in place of the one before.
func (p *process) joins(lease, spec string, steps ...daemonproto.Step) *daemon {
	p.t.Helper()
	before, _ := p.hub.Peer(lease)
	d, _, err := p.dial(p.token(daemonhost.PreparerOwnerRef).Token, daemonproto.Hello{LeaseID: lease, Spec: spec, Steps: steps})
	if err != nil {
		p.t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		p.t.Fatal("no hello ack")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if now, ok := p.hub.Peer(lease); ok && !now.At.Equal(before.At) {
			return d
		}
		if time.Now().After(deadline) {
			p.t.Fatal("the connection is never registered")
		}
	}
}

// ofLease is the target a preparer lease runs on.
func ofLease(lease string) string { return "t-" + strings.TrimPrefix(lease, "p-") }

func preparerStep(id string) target.Exec {
	return target.Exec{ID: id, Script: "true", Workdir: "/work/rel-a", WorkKey: "rel-a"}
}

// runs wants the preparer to take the step id through d.
func (p *process) runs(lease string, d *daemon, id string) {
	p.t.Helper()
	c, err := p.dt.Preparer(p.t.Context(), ofLease(lease))
	if err != nil || c.State != target.Running || c.ID != lease {
		p.t.Fatalf("%s is %+v %v", lease, c, err)
	}
	ch := p.runAsync(lease, preparerStep(id))
	if r := d.run(); r.Key != id {
		p.t.Fatal(r.Key)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: id, StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, id)
	if got := <-ch; got.err != nil || got.s.State != target.ExecRunning {
		p.t.Fatal(got)
	}
}

// holds wants the preparer to be exchanged: it is QUEUED, says why, keeps its id, and
// nothing is offered to d, also to a Run that asked before.
func (p *process) holds(lease string, d *daemon, id string) {
	p.t.Helper()
	c, err := p.dt.Preparer(p.t.Context(), ofLease(lease))
	if err != nil || c.State != target.Queued || c.ID != lease || c.TargetID != ofLease(lease) || c.Detail != target.ReplacingDetail || c.Root != systemtarget.PreparerRoot {
		p.t.Fatalf("%s is %+v %v", lease, c, err)
	}
	if _, err := p.dt.Run(p.t.Context(), lease, preparerStep(id)); !errors.Is(err, target.ErrReplacing) || !errors.Is(err, target.ErrNotReady) {
		p.t.Fatal(err)
	}
	eventually(p.t, "the row of the held step goes", func() bool {
		return !slices.ContainsFunc(p.rows(lease), func(r store.ReleaseDaemonStep) bool { return r.Key == id })
	})
	select {
	case f := <-d.frames:
		p.t.Fatalf("the old container was sent %#v", f)
	default:
	}
}

func (p *process) row() store.ReleasePreparerSpec {
	p.t.Helper()
	r, err := store.Open(p.pool).GetPreparerSpec(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

// settled says every row of a step is long ago, so no put waits for one.
func (p *platform) settled() {
	p.t.Helper()
	if _, err := p.pool.Exec(p.t.Context(), "update release_daemon_step set created_at = created_at - interval '31 seconds', offered_at = offered_at - interval '31 seconds'"); err != nil {
		p.t.Fatal(err)
	}
}

func (p *platform) mark() string { return p.sys.Env(daemonproto.EnvPreparerSpec) }

// accepted wants the row to say what qits-system holds.
func (p *process) accepted(sys *platform) {
	p.t.Helper()
	r := p.row()
	if r.SpecHash == nil || *r.SpecHash != sys.sys.Hash() || r.Mark != sys.mark() || p.dt.PreparerPendingUpdate() {
		p.t.Fatalf("not accepted: %+v, pending %v", r, p.dt.PreparerPendingUpdate())
	}
}

// The reproduction of qits-5451: a new spec is put, the lease keeps its id and
// the old container's daemon is still connected. No step starts there. Each
// node starts again once its own new container's daemon is connected.
func TestAStepWaitsForTheNewContainer(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	one := p.mark()
	d1, d2 := a.joins("p-1", one), a.joins("p-2", one)
	a.runs("p-1", d1, "step-1-1")
	p.settled()
	before := a.row()
	a.passes()
	if r := a.row(); !r.PutAt.Equal(before.PutAt) || r.Mark != before.Mark || r.SpecHash == nil || p.sys.Puts() != 1 {
		t.Fatalf("the same spec was put again: %+v, was %+v", a.row(), before)
	}

	a.image = "img@2"
	a.passes()
	a.accepted(p)
	if p.mark() == one {
		t.Fatal("another image has the same mark")
	}
	a.holds("p-1", d1, "step-2-1")
	a.holds("p-2", d2, "step-3-1")
	// What runs there is still read, though no other starts.
	if s, err := a.dt.State(t.Context(), "p-1", "step-1-1"); err != nil || s.State != target.ExecRunning {
		t.Fatal(s, err)
	}
	if s, err := a.dt.Run(t.Context(), "p-1", preparerStep("step-1-1")); err != nil || s.State != target.ExecRunning {
		t.Fatal(s, err)
	}
	if on, err := a.dt.PreparersOnSpec(t.Context()); err != nil || len(on) != 2 || on[0].On || on[1].On {
		t.Fatal(on, err)
	}

	// p-2 is exchanged; p-1 never is.
	d2 = a.joins("p-2", p.mark())
	a.runs("p-2", d2, "step-3-1")
	a.holds("p-1", d1, "step-2-1")

	// Another process on the same database, during the exchange.
	b := p.process("img@2")
	b1 := b.joins("p-1", one)
	b.holds("p-1", b1, "step-2-1")
	b1 = b.joins("p-1", p.mark())
	b.runs("p-1", b1, "step-2-1")
}

// A step whose Preparer was asked before a replica's put is held by Run, which
// looks again once its row is stored.
func TestARunThatAskedBeforeThePutIsHeld(t *testing.T) {
	p := newPlatform(t)
	a, b := p.process("img@1"), p.process("img@1")
	a.passes()
	b.passes()
	b.asked = func(key string) (bool, bool) { return key == "taken", true }
	d := b.joins("p-1", p.mark())
	if c, err := b.dt.Preparer(t.Context(), "t-1"); err != nil || c.State != target.Running {
		t.Fatal(c, err)
	}
	a.image = "img@2"
	a.passes()
	if _, err := b.dt.Run(t.Context(), "p-1", preparerStep("step-1-1")); !errors.Is(err, target.ErrReplacing) {
		t.Fatal(err)
	}
	if len(b.rows("p-1")) != 0 {
		t.Fatal(b.rows("p-1"))
	}
	// A retry that finds the row of its own earlier offer looks too.
	if _, err := store.Open(p.pool).OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: "p-1", Key: "step-1-1"}); err != nil {
		t.Fatal(err)
	}
	b.holds("p-1", d, "step-1-1")
	// One that the daemon has keeps its row.
	if _, err := store.Open(p.pool).OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: "p-1", Key: "taken"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.dt.Run(t.Context(), "p-1", preparerStep("taken")); !errors.Is(err, target.ErrReplacing) {
		t.Fatal(err)
	}
	d.quiet()
	if r := b.rows("p-1"); len(r) != 1 || r[0].Key != "taken" {
		t.Fatalf("%+v", r)
	}
}

// A daemon older than the mark names no spec: it counts once it connected
// after the put.
func TestADaemonThatNamesNoSpec(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	d := a.joins("p-1", "")
	a.runs("p-1", d, "step-1-1")
	p.settled()
	a.image = "img@2"
	a.passes()
	a.holds("p-1", d, "step-2-1")
	a.runs("p-1", a.joins("p-1", ""), "step-2-1")
}

// A replica just started a command, or is about to: the new spec is written
// down and not put, for 30 seconds at most.
func TestAPutWaitsForACommandThatJustStarted(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	d := a.joins("p-1", p.mark())
	q := store.Open(p.pool)
	for _, state := range []string{daemonhost.Offered, daemonhost.Running} {
		if _, err := q.OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: "p-2", Key: state}); err != nil {
			t.Fatal(err)
		}
		if state == daemonhost.Running {
			now := time.Now()
			if _, err := q.StartDaemonStep(t.Context(), store.StartDaemonStepParams{LeaseID: "p-2", Key: state, StartedAt: &now}); err != nil {
				t.Fatal(err)
			}
		}
		puts := p.sys.Puts()
		a.image += "x"
		for range 2 {
			if err := a.pass(); !errors.Is(err, target.ErrUpdateWaits) {
				t.Fatal(state, err)
			}
		}
		if p.sys.Puts() != puts || !a.dt.PreparerPendingUpdate() || a.row().SpecHash != nil {
			t.Fatalf("%s: put under a command that just started", state)
		}
		a.holds("p-1", d, "step-9-1")
		p.settled()
		a.passes()
		a.accepted(p)
	}
	// An old row whose step is offered again counts from then.
	if _, err := q.OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: "p-2", Key: "again"}); err != nil {
		t.Fatal(err)
	}
	p.settled()
	if _, err := q.OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: "p-2", Key: "again"}); err != nil {
		t.Fatal(err)
	}
	a.image += "x"
	if err := a.pass(); !errors.Is(err, target.ErrUpdateWaits) {
		t.Fatal(err)
	}
	p.settled()
	a.passes()
	// A request's own step is no preparer's.
	lease := "ctr-1"
	if _, err := q.InsertDaemonToken(t.Context(), store.InsertDaemonTokenParams{OwnerRef: "r", TokenID: "x", Subject: "x", Token: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetDaemonTokenLease(t.Context(), store.SetDaemonTokenLeaseParams{OwnerRef: "r", LeaseID: &lease}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.OfferDaemonStep(t.Context(), store.OfferDaemonStepParams{LeaseID: lease, Key: "s"}); err != nil {
		t.Fatal(err)
	}
	a.image = "img@9"
	a.passes()
}

// An offer the old container did not answer is not sent to it again when it
// reconnects during the exchange, and the Run that waits is told at once.
func TestAReconnectedOldDaemonGetsNoOffer(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	one := p.mark()
	d := a.joins("p-1", one)
	if _, err := a.dt.Preparer(t.Context(), "t-1"); err != nil {
		t.Fatal(err)
	}
	a.dt.OfferWait = time.Minute
	ch := a.runAsync("p-1", preparerStep("step-1-1"))
	d.run()
	p.settled()
	a.image = "img@2"
	a.passes()
	_ = d.c.Close(websocket.StatusNormalClosure, "")
	d = a.joins("p-1", one)
	select {
	case got := <-ch:
		if !errors.Is(got.err, target.ErrNotReady) {
			t.Fatal(got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run still waits")
	}
	d.quiet()
	a.holds("p-1", d, "step-1-1")
	a.runs("p-1", a.joins("p-1", p.mark()), "step-1-1")
}

// The put failed after its row was written: nothing starts until a later pass
// put it and qits-system accepted it. Then the image goes back before it was
// ever put: that, too, is put, and the container that ran all along goes on.
func TestAPutThatFailsIsMadeAgain(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	one := p.mark()
	d1, d2 := a.joins("p-1", one), a.joins("p-2", "")
	at := a.row().PutAt
	a.image = "img@2"
	p.sys.Fail(true, false)
	for range 2 {
		if err := a.pass(); err == nil || !a.dt.PreparerPendingUpdate() {
			t.Fatal(err, a.dt.PreparerPendingUpdate())
		}
		a.holds("p-1", d1, "step-1-1")
		a.holds("p-2", d2, "step-2-1")
	}
	a.image = "img@1"
	p.sys.Fail(false, false)
	a.passes()
	a.accepted(p)
	if p.mark() != one || !a.row().PutAt.Equal(at) {
		t.Fatalf("%+v, put at %s", a.row(), at)
	}
	a.runs("p-1", d1, "step-1-1")
	a.runs("p-2", d2, "step-2-1") // it names no spec, and nothing was exchanged

	p.settled()
	a.image = "img@3"
	p.sys.Fail(true, false)
	if err := a.pass(); err == nil {
		t.Fatal("no error")
	}
	p.sys.Fail(false, false)
	a.passes()
	a.accepted(p)
	a.holds("p-1", d1, "step-3-1")
	a.holds("p-2", d2, "step-4-1")
	a.runs("p-1", a.joins("p-1", p.mark()), "step-3-1")
}

// The process ended between the row and the put, or between the put and
// storing its hash. A new one, and one that lives and owes nothing itself,
// put their spec, and the steps run. Two live ones do not alternate.
func TestAnUnacceptedSpecIsPutByAnyProcess(t *testing.T) {
	for name, c := range map[string]struct{ lose, lives bool }{
		"not put, a new process":          {},
		"not put, a live process":         {lives: true},
		"hash not stored, a new process":  {lose: true},
		"hash not stored, a live process": {lose: true, lives: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlatform(t)
			dead := p.process("img@1")
			dead.passes()
			one := p.mark()
			b := p.process("img@1")
			if c.lives {
				b.passes()
				if b.dt.PreparerPendingUpdate() {
					t.Fatal("it owes something")
				}
			}
			dead.image = "img@2"
			p.sys.Fail(true, c.lose)
			if err := dead.pass(); err == nil || dead.row().SpecHash != nil {
				t.Fatal(err, dead.row())
			}
			p.sys.Fail(false, false)
			b.image = "img@2"
			if c.lives && !c.lose {
				// The dead one was of another version: this one wants what it
				// put before, and only the row makes it put that.
				b.image = "img@1"
			}
			d := b.joins("p-1", one)
			if b.image != "img@1" {
				b.holds("p-1", d, "step-1-1")
			}
			if err := b.dt.SyncPreparer(t.Context(), true); err != nil || !b.dt.PreparerPendingUpdate() {
				t.Fatal("nothing is owed", err)
			}
			b.passes()
			b.accepted(p)
			if b.image == "img@1" {
				b.runs("p-1", d, "step-1-1")
			} else {
				b.holds("p-1", d, "step-1-1")
				b.runs("p-1", b.joins("p-1", p.mark()), "step-1-1")
			}

			// Another live process finds nothing owed.
			puts, mark := p.sys.Puts(), p.mark()
			e := p.process(b.image)
			e.passes()
			p.settled()
			if n := p.sys.Puts(); n > puts+1 {
				t.Fatal(n) // a new process puts its spec once (qits-5444)
			}
			puts = p.sys.Puts()
			for range 3 {
				b.passes()
				e.passes()
			}
			if p.sys.Puts() != puts || p.mark() != mark {
				t.Fatal("two processes put in turns", p.sys.Puts(), puts)
			}
		})
	}
}

// A rollback to a version without the mark puts another spec, and this version
// puts its own again: the row, though of the same mark, begins anew.
func TestRollbackAndForward(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	first := a.row()
	p.sys.Take(leases.LeaseSpec{Image: "img@0"})
	d := a.joins("p-1", "") // the container of the version without the mark
	a.runs("p-1", d, "step-1-1")
	p.settled()

	b := p.process("img@1")
	d = b.joins("p-1", "")
	b.runs("p-1", d, "step-2-1") // the row speaks of another spec
	p.settled()
	b.passes()
	b.accepted(p)
	if r := b.row(); r.Mark != first.Mark || !r.PutAt.After(first.PutAt) {
		t.Fatalf("%+v, was %+v", r, first)
	}
	b.holds("p-1", d, "step-3-1")
	b.runs("p-1", b.joins("p-1", p.mark()), "step-3-1")
}

// A row that cannot be written keeps the spec from being put.
func TestNoPutWithoutItsRow(t *testing.T) {
	p := newPlatform(t)
	a := p.process("img@1")
	a.passes()
	if _, err := p.pool.Exec(t.Context(), "alter table release_preparer_spec add constraint broken check (mark = '') not valid"); err != nil {
		t.Fatal(err)
	}
	a.image = "img@2"
	if err := a.pass(); err == nil || p.sys.Puts() != 1 || !a.dt.PreparerPendingUpdate() {
		t.Fatal(err, p.sys.Puts())
	}
	if _, err := p.pool.Exec(t.Context(), "alter table release_preparer_spec drop constraint broken"); err != nil {
		t.Fatal(err)
	}
	a.passes()
	a.accepted(p)
}

// The hub wakes whoever waits when a daemon connects, a request's or a
// preparer's: without it a step in a container that just started would wait for
// the next tick (qits-5338).
func TestADaemonThatConnectsWakes(t *testing.T) {
	e := setup(t)
	woken := make(chan struct{}, 4)
	e.hub.OnConnected = func() { woken <- struct{}{} }
	wakes := func() {
		t.Helper()
		select {
		case <-woken:
		case <-time.After(5 * time.Second):
			t.Fatal("not woken")
		}
	}
	e.connect(e.start("a"), "a")
	wakes()
	c, err := e.dt.Preparer(t.Context(), "target-1")
	if err != nil {
		t.Fatal(err)
	}
	e.connect(c, daemonhost.PreparerOwnerRef)
	wakes()
}
