package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/target/systemtarget"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// The exchange of the preparers' containers as a checkout pass sees it
// (qits-5451): the pipeline on the real daemontarget, systemtarget and hub.

// preparerTokens commissions the preparers' one token.
type preparerTokens struct {
	t   *testing.T
	idp *testkit.Idp
}

func (p preparerTokens) Commission(context.Context, string, string, map[string]string, []string, time.Duration) (idptokens.Issued, error) {
	return idptokens.Issued{TokenID: "tok-1", Subject: "daemon-1", Token: p.idp.MintWith(p.t, map[string]any{"sub": "daemon-1"})}, nil
}
func (preparerTokens) Delete(context.Context, string) bool           { return true }
func (preparerTokens) List(context.Context) ([]idptokens.Live, bool) { return nil, true }

// preparersOf is the fixture's target whose preparers are systemtarget's.
type preparersOf struct {
	*brokenTarget
	sys *systemtarget.Target
}

func (p preparersOf) Preparer(ctx context.Context, id string) (target.Container, error) {
	c, err := p.sys.Preparer(ctx, id)
	if err != nil || c.ID == "" {
		return c, err
	}
	box, err := p.brokenTarget.Preparer(ctx, id)
	box.SpecHash = c.SpecHash
	return box, err
}
func (p preparersOf) Preparers(ctx context.Context) ([]target.Container, error) {
	all, err := p.sys.Preparers(ctx)
	if err != nil {
		return nil, err
	}
	boxes, err := p.brokenTarget.Preparers(ctx)
	for i := range boxes {
		if len(all) > 0 {
			boxes[i].SpecHash = all[0].SpecHash
		}
	}
	return boxes, err
}
func (p preparersOf) SyncPreparer(ctx context.Context, busy bool) error {
	return p.sys.SyncPreparer(ctx, busy)
}
func (p preparersOf) PreparerPendingUpdate() bool            { return p.sys.PreparerPendingUpdate() }
func (p preparersOf) SetPreparerEnv(env map[string]string)   { p.sys.SetPreparerEnv(env) }
func (p preparersOf) RecordPreparer(r target.PreparerRecord) { p.sys.RecordPreparer(r) }

// exchanging is a fixture whose one preparer, on target-1, is exchanged.
type exchanging struct {
	*fixture
	specs *targettest.PreparerSpecs
	idp   *testkit.Idp
	lease string
	url   string
	hub   *daemonhost.Hub
	// image is the newest tools image.
	image string
}

func newExchanging(t *testing.T) *exchanging {
	t.Helper()
	x := &exchanging{fixture: newFixture(t), idp: testkit.NewIdp(t), image: "img@1"}
	c, err := x.usePipeline(4).Preparer(x.ctx, "target-1")
	if err != nil {
		t.Fatal(err)
	}
	x.lease = c.ID
	x.specs = &targettest.PreparerSpecs{On: map[string]string{"target-1": c.ID}}
	x.process()
	return x
}

// process is a new qits-release on the same database and qits-system.
func (x *exchanging) process() {
	x.t.Helper()
	x.restart()
	sys := systemtarget.New(x.specs, leases.LeaseSpec{Image: "tools"})
	sys.Pin = func(context.Context) (string, error) { return x.image, nil }
	sys.RefreshEvery, sys.Logger = time.Nanosecond, x.s.Log
	x.hub = &daemonhost.Hub{DB: x.s.DB, Preparers: sys.Preparers, Log: x.s.Log, Lifetime: x.t.Context(), OnConnected: x.s.Kick}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, x.idp.Validator().Middleware()(x.hub))
	srv := httptest.NewServer(mux)
	x.t.Cleanup(srv.Close)
	x.url = "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path
	x.s.UsePipeline(&daemontarget.Target{Inner: preparersOf{x.broken, sys}, Hub: x.hub, DB: x.s.DB,
		Tokens: preparerTokens{x.t, x.idp}, Logger: x.s.Log, URL: "wss://door"}, 4)
}

// container is a preparer's daemon: it starts every step it is offered.
type container struct {
	mu   sync.Mutex
	keys []string
}

func (c *container) took() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.keys)
}

// joins connects the daemon of a container made from spec.
func (x *exchanging) joins(spec string) *container {
	x.t.Helper()
	tok, err := store.Open(x.s.DB).GetDaemonToken(x.ctx, daemonhost.PreparerOwnerRef)
	if err != nil {
		x.t.Fatal(err)
	}
	before, _ := x.hub.Peer(x.lease)
	ws, _, err := websocket.Dial(x.ctx, x.url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok.Token}}})
	if err != nil {
		x.t.Fatal(err)
	}
	ws.SetReadLimit(16 << 20)
	x.t.Cleanup(func() { _ = ws.CloseNow() })
	send := func(v any) {
		b, _ := daemonproto.Encode(v)
		_ = ws.Write(context.Background(), websocket.MessageText, b)
	}
	c := &container{}
	send(daemonproto.Hello{Type: daemonproto.TypeHello, LeaseID: x.lease, Spec: spec, Steps: []daemonproto.Step{}})
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			if f, _ := daemonproto.Decode(b); f != nil {
				if r, ok := f.(*daemonproto.Run); ok {
					c.mu.Lock()
					c.keys = append(c.keys, r.Key)
					c.mu.Unlock()
					send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: r.Key, StartedAt: time.Now()})
				}
			}
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if now, ok := x.hub.Peer(x.lease); ok && !now.At.Equal(before.At) {
			return c
		}
		if time.Now().After(deadline) {
			x.t.Fatal("the daemon never connects")
		}
	}
}

func (x *exchanging) mark() string { return x.specs.Env(daemonproto.EnvPreparerSpec) }

func (x *exchanging) accepted() bool {
	r, err := store.Open(x.s.DB).GetPreparerSpec(x.ctx)
	return err == nil && r.SpecHash != nil && *r.SpecHash == x.specs.Hash() && r.Mark == x.mark()
}

// checkoutIs says whether the request's checkout is in state and says words.
func (x *exchanging) checkoutIs(id, state, words string) func() bool {
	return func() bool {
		return x.stepIs(id, "checkout", state)() &&
			strings.Contains(detail(x.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout").Detail), words)
	}
}

var (
	stepLeased  = apigen.ReleaseStepStateLeased.String()
	stepRunning = apigen.ReleaseStepStateRunning.String()
)

// A step waits while its node's container is exchanged, says so, is no refusal
// of its volume, and starts at once when the new container's daemon connects:
// Run is woken, its next tick is an hour away.
func TestAHeldStepStartsOnceTheNewContainerIsConnected(t *testing.T) {
	x := newExchanging(t)
	x.pass()
	x.pass()
	old := x.joins(x.mark())
	x.image = "img@2"
	x.pass()
	if !x.accepted() {
		t.Fatal("the new spec is not put")
	}
	r, _ := x.folded()
	x.until("the checkout is held", x.checkoutIs(r.ID, stepLeased, "Waiting: "+target.ReplacingDetail))
	run, err := x.q.GetStepRun(x.ctx, x.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout").ID)
	if err != nil || run.VolumeRefusedAt != nil || run.WaitOn != nil {
		t.Fatalf("%+v %v", run, err)
	}

	ctx, stop := context.WithCancel(x.ctx)
	done := make(chan struct{})
	go func() { defer close(done); x.s.Run(ctx, time.Hour) }()
	defer func() { stop(); <-done }()
	fresh := x.joins(x.mark())
	for deadline := time.Now().Add(20 * time.Second); len(fresh.took()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("nothing starts: %s", x.describe())
		}
	}
	if got := old.took(); len(got) != 0 {
		t.Fatalf("the old container was given %v", got)
	}
}

// The put fails after its row was written, and the step waits. A later pass, or
// a new process when this one ended there, puts it again: the held step runs
// nothing and does not hold that up. The same when only the answer was lost.
func TestASpecThatWasNotAcceptedIsPutByALaterPass(t *testing.T) {
	parallel(t)
	for _, lose := range []bool{false, true} {
		for _, restarts := range []bool{false, true} {
			t.Run(fmt.Sprintf("answer lost %v, new process %v", lose, restarts), func(t *testing.T) {
				x := newExchanging(t)
				x.pass()
				x.pass()
				one := x.mark()
				old := x.joins(one)
				x.image = "img@2"
				x.specs.Fail(true, lose)
				r, _ := x.folded()
				x.until("the checkout waits", x.checkoutIs(r.ID, stepLeased, "newer image"))
				for range 3 {
					x.pass()
				}
				if x.accepted() || len(old.took()) != 0 {
					t.Fatal("accepted, or started", old.took())
				}
				if restarts {
					x.process()
					old = x.joins(one)
				}
				x.specs.Fail(false, false)
				x.until("the spec is accepted", x.accepted)
				x.pass()
				if !x.checkoutIs(r.ID, stepLeased, "")() || len(old.took()) != 0 {
					t.Fatalf("it runs in the old container: %v %s", old.took(), x.describe())
				}
				fresh := x.joins(x.mark())
				x.until("the checkout runs", x.stepIs(r.ID, "checkout", stepRunning))
				if len(fresh.took()) != 1 || len(old.took()) != 0 {
					t.Fatal(fresh.took(), old.took())
				}
			})
		}
	}
}

// An image push waits for the exchange as a step does, and is not lost.
func TestAnImagePushWaitsForTheExchange(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	dir := fakeBuilder(t, ownPipeline(t, f), false, 0)
	f.s.Builds = ownBuilds(f)
	var mu sync.Mutex
	held, asked := true, 0
	f.broken.refuses = func(e target.Exec) error {
		mu.Lock()
		defer mu.Unlock()
		if !held || !strings.HasPrefix(e.ID, "imgp-") {
			return nil
		}
		asked++
		return target.ErrReplacing
	}
	publish := func() {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
	}
	f.until("the push is held", func() bool { publish(); mu.Lock(); defer mu.Unlock(); return asked > 3 })
	if n := len(builds(t, dir, "push-started")); n != 0 {
		t.Fatalf("%d pushes started", n)
	}
	image := func() string {
		b, err := f.q.GetImageBuild(f.ctx, checkout.ImageBuildOwnerRef(checkout.ImageBuild{RequestID: r.ID, Version: rel.Version, Generation: 1, Name: "qits/x"}))
		if err != nil {
			t.Fatal(err)
		}
		return b.State
	}
	if st := image(); st != checkout.ImageBuilding {
		t.Fatal(st)
	}
	mu.Lock()
	held = false
	mu.Unlock()
	f.until("the image is pushed", func() bool { publish(); return image() == checkout.ImageBuilt })
}

// onSpec is a target whose preparers' specs a test says.
type onSpec struct {
	target.Target
	put   string
	at    time.Time
	on    []target.PreparerOnSpec
	err   error
	reads int
}

func (o *onSpec) PreparerSpecPut(context.Context) (string, time.Time, error) { return o.put, o.at, nil }
func (o *onSpec) PreparersOnSpec(context.Context) ([]target.PreparerOnSpec, error) {
	o.reads++
	return o.on, o.err
}

// A node whose container is not exchanged is logged once, after 5 minutes, also
// while no step waits there, and is asked for once a minute until it is.
func TestAnExchangeThatIsStuckIsLoggedOncePerNode(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(1)
	clk := f.clock()
	o := &onSpec{Target: f.broken, put: "a", at: clk.now().Add(-time.Hour), on: []target.PreparerOnSpec{
		{TargetID: "target-1", Running: true}, {TargetID: "target-2", Running: true, On: true}, {TargetID: "target-3"}}}
	f.s.UsePipeline(o, 1)
	out := f.warnings()
	lines := func() (got []string) {
		for _, l := range strings.Split(out.text(), "\n") {
			if strings.Contains(l, "is not replaced with the newer image yet") {
				got = append(got, l)
			}
		}
		return got
	}
	minutes := func(n int) {
		for range n {
			f.pass()
			f.pass()
			clk.add(time.Minute)
		}
	}
	// The put is an hour old, and this process only just started.
	started := clk.now()
	minutes(5)
	if got := lines(); len(got) != 0 || o.reads != 5 {
		t.Fatalf("%v, %d reads", got, o.reads)
	}
	o.on[1].On = false // seen on it before: its daemon is only away
	minutes(4)
	got := lines()
	if len(got) != 1 || !strings.Contains(got[0], "node=target-1") || !strings.Contains(got[0], "since="+started.Format("2006-01-02T15:04:05")) {
		t.Fatalf("%v", got)
	}
	// Every node was seen on it: nothing is asked any more.
	o.on[0].On, o.on[2].On = true, true
	minutes(1)
	reads := o.reads
	minutes(3)
	if o.reads != reads {
		t.Fatal("still asked")
	}
	// Another put begins anew; a read that fails holds up nothing.
	o.put, o.at, o.on[0].On, o.err = "b", clk.now(), false, errors.New("down")
	minutes(2)
	o.err = nil
	minutes(6)
	if got := lines(); len(got) != 3 {
		t.Fatalf("%v", got)
	}
}
