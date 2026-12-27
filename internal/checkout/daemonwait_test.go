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
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The limit on the waiting for a step daemon (qits-5338), on the real
// daemontarget, hub and database. The preparers' commands run on the fake, as if
// their daemon were always there.

// eachToken commissions a token of its own for every container.
type eachToken struct {
	preparerTokens
	mu sync.Mutex
	n  int
}

func (e *eachToken) Commission(context.Context, string, string, map[string]string, []string, time.Duration) (idptokens.Issued, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.n++
	sub := fmt.Sprintf("d-%d", e.n)
	return idptokens.Issued{TokenID: "tok-" + sub, Subject: sub, Token: e.idp.MintWith(e.t, map[string]any{"sub": sub})}, nil
}

// nodeStates is the fixture's target with what qits-system says of its nodes.
type nodeStates struct {
	*brokenTarget
	mu     sync.Mutex
	since  time.Time
	off    bool
	down   error
	exec   string
	noExec error
}

func (n *nodeStates) set(f func()) { n.mu.Lock(); defer n.mu.Unlock(); f() }

func (n *nodeStates) Online(ctx context.Context) (map[string]time.Time, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.off || n.down != nil {
		return nil, n.down
	}
	up := map[string]time.Time{}
	for _, id := range []string{"target-1", "target-2"} {
		up[id] = n.since
	}
	return up, nil
}

func (n *nodeStates) RunningExec(context.Context, string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.exec, n.noExec
}

// requestsOnly runs the preparers' commands on the fake.
type requestsOnly struct {
	*daemontarget.Target
	fake target.Target
	// all: the preparers' commands go through their daemon too.
	all func() bool
}

func (r requestsOnly) of(ctx context.Context, id string) target.Target {
	cs, _ := r.fake.Preparers(ctx)
	for _, c := range cs {
		if c.ID == id && !r.all() {
			return r.fake
		}
	}
	return r.Target
}
func (r requestsOnly) Run(ctx context.Context, id string, e target.Exec) (target.ExecState, error) {
	return r.of(ctx, id).Run(ctx, id, e)
}
func (r requestsOnly) State(ctx context.Context, id, exec string) (target.ExecState, error) {
	return r.of(ctx, id).State(ctx, id, exec)
}
func (r requestsOnly) Log(ctx context.Context, id, exec, after string) (target.LogPage, error) {
	return r.of(ctx, id).Log(ctx, id, exec, after)
}
func (r requestsOnly) Cancel(ctx context.Context, id, exec string) error {
	return r.of(ctx, id).Cancel(ctx, id, exec)
}

type waiting struct {
	*fixture
	c       *clock
	idp     *testkit.Idp
	nodes   *nodeStates
	tokens  *eachToken
	hub     *daemonhost.Hub
	url     string
	id      string
	prepOff bool
}

// newWaiting is a request whose fetch waits for the daemon of its container.
func newWaiting(t *testing.T) *waiting {
	t.Helper()
	x := &waiting{fixture: newFixture(t), idp: testkit.NewIdp(t)}
	x.c = x.clock()
	x.usePipeline(4)
	x.nodes = &nodeStates{brokenTarget: x.broken, since: x.c.now().Add(-time.Hour)}
	x.tokens = &eachToken{preparerTokens: preparerTokens{t, x.idp}}
	x.process()
	x.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := x.folded()
	x.id = r.ID
	x.untilWaits()
	return x
}

// process is a new qits-release on the same database.
func (x *waiting) process() {
	x.t.Helper()
	x.restart()
	x.hub = &daemonhost.Hub{DB: x.s.DB, Preparers: x.broken.Preparers, Log: x.s.Log, Lifetime: x.t.Context(), Now: x.c.now}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, x.idp.Validator().Middleware()(x.hub))
	srv := httptest.NewServer(mux)
	x.t.Cleanup(srv.Close)
	x.url = "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path
	x.s.UsePipeline(requestsOnly{&daemontarget.Target{Inner: x.nodes, Hub: x.hub, DB: x.s.DB, Tokens: x.tokens, Logger: x.s.Log,
		ToolsImage: x.s.ToolsImage, URL: "wss://door", Now: x.c.now, OfferWait: 200 * time.Millisecond}, x.broken, func() bool { return x.prepOff }}, 4)
}

func (x *waiting) fetch() checkout.StepView {
	return x.step(x.id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
}

func (x *waiting) untilWaits() {
	x.t.Helper()
	x.until("the step waits for its daemon", func() bool {
		return x.stepIs(x.id, "fetch", stepLeased)() && strings.Contains(detail(x.fetch().Detail), "the step daemon of its container is not connected since")
	})
}

// box is the request's live container.
func (x *waiting) box() store.ReleaseContainer {
	x.t.Helper()
	c, err := x.q.LiveContainer(x.ctx, x.id)
	if err != nil {
		x.t.Fatal(err)
	}
	return c
}

// passes lets d go by, with a pass each minute.
func (x *waiting) passes(d time.Duration) {
	x.t.Helper()
	for ; d > 0; d -= time.Minute {
		x.c.add(time.Minute)
		x.pass()
	}
}

func (x *waiting) kept(c store.ReleaseContainer, why string) {
	x.t.Helper()
	if got, err := x.q.LiveContainer(x.ctx, x.id); err != nil || got.ID != c.ID {
		x.t.Fatalf("the container was ended: %s (%+v %v)", why, got, err)
	}
}

func (x *waiting) dial(c store.ReleaseContainer, lease string) *websocket.Conn {
	x.t.Helper()
	tok, err := x.q.GetDaemonToken(x.ctx, c.OwnerRef)
	if err != nil {
		x.t.Fatal(err)
	}
	ws, _, err := websocket.Dial(x.ctx, x.url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok.Token}}})
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = ws.CloseNow() })
	x.send(ws, daemonproto.Hello{Type: daemonproto.TypeHello, LeaseID: lease, Steps: []daemonproto.Step{}})
	return ws
}

func (x *waiting) send(ws *websocket.Conn, v any) {
	b, _ := daemonproto.Encode(v)
	_ = ws.Write(context.Background(), websocket.MessageText, b)
}

// connects dials as c's daemon, which starts the steps it is offered when
// starts, and never ends one. The answer drops the connection.
func (x *waiting) connects(c store.ReleaseContainer, starts bool) func() {
	x.t.Helper()
	ws := x.dial(c, *c.ContainerID)
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			if f, _ := daemonproto.Decode(b); f != nil {
				if r, ok := f.(*daemonproto.Run); ok && starts {
					x.send(ws, daemonproto.Started{Type: daemonproto.TypeStarted, Key: r.Key, StartedAt: x.c.now()})
				}
			}
		}
	}()
	wait := func(up bool) {
		for deadline := time.Now().Add(5 * time.Second); x.hub.Connected(*c.ContainerID) != up; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				x.t.Fatalf("connected is never %v", up)
			}
		}
	}
	wait(true)
	return func() { _ = ws.CloseNow(); wait(false) }
}

// offered has the step's offer stored as state, and its daemon gone.
func (x *waiting) offered(state string) store.ReleaseContainer {
	x.t.Helper()
	c := x.box()
	gone := x.connects(c, state == daemonhost.Running)
	x.until("the step is "+state, func() bool {
		x.c.add(time.Minute)
		rows, err := x.q.ListDaemonSteps(x.ctx, *c.ContainerID)
		return err == nil && len(rows) == 1 && rows[0].State == state
	})
	if state == daemonhost.Running {
		x.until("the step runs", x.stepIs(x.id, "fetch", stepRunning))
	}
	gone()
	return c
}

// After ten minutes the container is ended and made anew; after two new ones in
// a row the step fails and says why. A restart does not forget the count.
func TestAContainerWhoseDaemonNeverConnectsIsMadeAnewTwice(t *testing.T) {
	x := newWaiting(t)
	seen := map[int64]bool{}
	for n := 0; n <= 2; n++ {
		c := x.box()
		seen[c.ID] = true
		d := detail(x.fetch().Detail)
		if !strings.Contains(d, "After 10 minutes in which its node is online") || !strings.Contains(d, "after 2 new ones in a row without a daemon, the step fails") {
			t.Fatal(d)
		}
		x.passes(9 * time.Minute)
		x.kept(c, "before the limit")
		if n == 2 {
			// The door's reason is in the step's.
			x.dial(c, "another-lease")
			for deadline := time.Now().Add(5 * time.Second); x.hub.Refused(c.OwnerRef) == ""; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no refusal")
				}
			}
			break
		}
		x.passes(2 * time.Minute)
		x.until("a new container", func() bool {
			x.c.add(time.Second)
			got, err := x.q.LiveContainer(x.ctx, x.id)
			return err == nil && got.ContainerID != nil && got.ID != c.ID
		})
		x.process()
		x.untilWaits()
	}
	x.passes(3 * time.Minute)
	s := x.fetch()
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || x.failure(s.ID) != checkout.FailNotStarted {
		t.Fatalf("%s %s", s.State, x.failure(s.ID))
	}
	if d := detail(s.Detail); !strings.Contains(d, "2 new containers in a row had no step daemon") || !strings.Contains(d, "refused the daemon") {
		t.Fatal(d)
	}
	x.passes(15 * time.Minute)
	if n, err := x.q.CountContainers(x.ctx, x.id); err != nil || int(n) != len(seen) || n != 3 {
		t.Fatal(n, seen, err)
	}
}

// Only time counts in which the node is online and this process looks.
func TestOnlyTimeWithTheNodeOnlineCounts(t *testing.T) {
	for name, gap := range map[string]func(x *waiting){
		"the node is off": func(x *waiting) {
			x.nodes.set(func() { x.nodes.off = true })
			x.passes(time.Hour)
			x.nodes.set(func() { x.nodes.off = false })
		},
		"the node was off between two looks": func(x *waiting) {
			x.nodes.set(func() { x.nodes.since = x.c.now() })
		},
		"qits-system does not answer": func(x *waiting) {
			x.nodes.set(func() { x.nodes.down = errors.New("down") })
			x.passes(time.Hour)
			x.nodes.set(func() { x.nodes.down = nil })
		},
		"the service is started again": func(x *waiting) { x.process() },
		"no pass ran for a while":      func(x *waiting) { x.c.add(8 * time.Hour) },
		"its daemon was there":         func(x *waiting) { x.connects(x.box(), false)() },
	} {
		t.Run(name, func(t *testing.T) {
			x := newWaiting(t)
			c := x.box()
			x.passes(8 * time.Minute)
			gap(x)
			x.passes(8 * time.Minute)
			x.kept(c, "the ten minutes were interrupted")
			x.passes(4 * time.Minute)
			if got, err := x.q.LiveContainer(x.ctx, x.id); err == nil && got.ID == c.ID {
				t.Fatalf("still there: %s", x.describe())
			}
		})
	}
}

// A container in which a step may still run is left. One warning names the step
// and the way out, and the step says it too; both ways out work while the
// daemon is away, and a publish step takes no cancel.
func TestAContainerInWhichAStepMayRunIsLeft(t *testing.T) {
	for _, state := range []string{daemonhost.Running, daemonhost.Offered} {
		for _, publish := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s publish %v", state, publish), func(t *testing.T) {
				x := newWaiting(t)
				c := x.offered(state)
				s := x.fetch()
				if publish {
					if _, err := x.s.DB.Exec(x.ctx, "update release_step_run set phase = 'publish', timeout_seconds = 7200 where id = $1", s.ID); err != nil {
						t.Fatal(err)
					}
				} else if _, err := x.s.DB.Exec(x.ctx, "update release_step_run set timeout_seconds = 7200 where id = $1", s.ID); err != nil {
					t.Fatal(err)
				}
				w := x.warnings()
				x.passes(40 * time.Minute)
				x.kept(c, state)
				if n := w.count("the container is not ended, as a step may still run in it"); n != 1 {
					t.Fatalf("%d warnings", n)
				}
				kind, out := "the step ", fmt.Sprintf("qits release-request cancel-step --project=qits --repository=%s %d", x.name, s.ID)
				if publish {
					kind, out = "the publish step ", "qits release-request withdraw --project=qits --repository="+x.name+" --request=qx-rr-1"
				}
				for _, want := range []string{kind, "request=qx-rr-1", fmt.Sprintf("/fetch (%d)", s.ID), out, "since="} {
					if w.count(want) == 0 {
						t.Errorf("the warning does not say %q", want)
					}
				}
				run := x.run(s)
				if d := detail(run.Detail); !strings.Contains(d, out) || !strings.Contains(d, "is not ended") {
					t.Errorf("the step says %q", d)
				}
				limit := w.count("its time limit of 7200 s ends the step") != 0
				if limit != (state == daemonhost.Running) {
					t.Errorf("the warning names the time limit: %v", limit)
				}
				_, err := x.s.Cancel(x.ctx, x.id, s.ID, "ann", "")
				if publish {
					if !errors.Is(err, checkout.ErrNotCancellable) {
						t.Fatal(err)
					}
					if state == daemonhost.Offered {
						// What the warning's withdraw does.
						x.setState(x.id, requests.Withdrawn, nil)
						x.passes(5 * time.Minute)
						if got, err := x.q.LiveContainer(x.ctx, x.id); err == nil {
							t.Fatalf("the container of a withdrawn request stays: %+v\n%s", got, x.describe())
						}
						if run := x.run(s); run.State != apigen.ReleaseStepStateSuperseded.String() {
							t.Fatal(x.describe())
						}
					} else {
						x.passes(90 * time.Minute)
						if got := x.failure(s.ID); got != checkout.FailTimeout {
							t.Fatalf("failed for %q: %s", got, x.describe())
						}
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := x.failure(s.ID); got != checkout.FailCancelled {
					t.Fatal(got)
				}
				if open, err := x.q.ListOpenDaemonSteps(x.ctx, *c.ContainerID); err != nil || len(open) != 1 || open[0].CancelRequestedAt == nil {
					t.Fatalf("the end was not asked for: %+v %v", open, err)
				}
			})
		}
	}
}

// A publish step stopped by its time limit while its daemon was away has failed,
// and does not run again when its container is ended for what waits: only a
// person's rerun of the phase runs it.
func TestAStoppedPublishStepDoesNotRunAgainWithItsContainerEnded(t *testing.T) {
	x := newWaiting(t)
	c := x.offered(daemonhost.Running)
	s := x.fetch()
	if _, err := x.s.DB.Exec(x.ctx, "update release_step_run set phase = 'publish', timeout_seconds = 60 where id = $1", s.ID); err != nil {
		t.Fatal(err)
	}
	sb, r := ownBuilds(x.fixture), x.request(x.id)
	for range 20 {
		// An image that waits for the daemon too.
		if st, err := sb.Build(x.ctx, ownImage(x.fixture, r)); err != nil || st.State != checkout.ImageBuilding {
			t.Fatal(st, err)
		}
		x.passes(time.Minute)
	}
	if got := x.failure(s.ID); got != checkout.FailTimeout {
		t.Fatalf("failed for %q: %s", got, x.describe())
	}
	rows, err := x.q.ListContainersOfRequest(x.ctx, x.id)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(rows, func(r store.ReleaseContainer) bool { return r.ID == c.ID }); i < 0 || rows[i].DaemonGivenUpAt == nil {
		t.Fatalf("the container was not given up: %+v", rows)
	}
	x.passes(5 * time.Minute)
	if run := x.run(s); run.State != apigen.ReleaseStepStateFailed.String() || run.Attempt != 1 {
		t.Fatalf("%+v", run)
	}
}

// A command of the version before that still runs keeps the container, and so
// does a question that is not answered.
func TestAContainerWithARunningExecIsLeft(t *testing.T) {
	x := newWaiting(t)
	c := x.box()
	w := x.warnings()
	x.nodes.set(func() { x.nodes.noExec = errors.New("503") })
	x.passes(20 * time.Minute)
	x.kept(c, "qits-system does not answer")
	if w.count("the container is not ended") != 1 {
		t.Fatal("no warning")
	}
	x.nodes.set(func() { x.nodes.noExec, x.nodes.exec = nil, "step-999-1" })
	x.passes(5 * time.Minute)
	x.kept(c, "an exec runs")
	x.nodes.set(func() { x.nodes.exec = "" })
	x.passes(2 * time.Minute)
	if got, err := x.q.LiveContainer(x.ctx, x.id); err == nil && got.ID == c.ID {
		t.Fatal("still there")
	}
}

// A container given up by a process that ended before it ended it, is ended.
func TestADecisionOutlivesItsProcess(t *testing.T) {
	x := newWaiting(t)
	c := x.box()
	if given, err := daemonhost.GiveUp(x.ctx, x.s.DB, *c.ContainerID, x.c.now()); err != nil || !given {
		t.Fatal(given, err)
	}
	x.process()
	x.pass()
	if got, err := x.q.LiveContainer(x.ctx, x.id); err == nil && got.ID == c.ID {
		t.Fatal("still there")
	}
}

// A daemon that connected once starts the count of new containers anew.
func TestADaemonThatConnectedEndsTheRow(t *testing.T) {
	x := newWaiting(t)
	for range 4 {
		c := x.box()
		// Its daemon comes and goes before a step is offered to it.
		if err := x.q.SetContainerDaemonConnected(x.ctx, store.SetContainerDaemonConnectedParams{ID: c.ID, ConnectedAt: x.c.now()}); err != nil {
			t.Fatal(err)
		}
		x.passes(12 * time.Minute)
		x.untilWaits()
		if x.box().ID == c.ID {
			t.Fatal("not made anew")
		}
	}
}

// A preparer whose daemon is away is left, and fails nothing: its steps wait
// and say so, and one warning says what a person can do.
func TestAPreparerWithoutItsDaemonIsLeft(t *testing.T) {
	x := &waiting{fixture: newFixture(t), idp: testkit.NewIdp(t), prepOff: true}
	x.c = x.clock()
	x.usePipeline(4)
	x.nodes = &nodeStates{brokenTarget: x.broken, since: x.c.now().Add(-time.Hour)}
	x.tokens = &eachToken{preparerTokens: preparerTokens{t, x.idp}}
	x.process()
	w := x.warnings()
	r, _ := x.folded()
	checks := func() string {
		return detail(x.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout").Detail)
	}
	x.until("the checkout waits", func() bool {
		return x.stepIs(r.ID, "checkout", stepLeased)() && strings.Contains(checks(), "the step daemon of the preparer of its node is not connected since")
	})
	before, _ := x.broken.Preparers(x.ctx)
	x.passes(2 * time.Hour)
	if !x.stepIs(r.ID, "checkout", stepLeased)() || !strings.Contains(checks(), "qits targets leases end") {
		t.Fatal(x.describe())
	}
	after, _ := x.broken.Preparers(x.ctx)
	if len(before) == 0 || len(after) != len(before) || after[0].ID != before[0].ID || after[0].State != target.Running {
		t.Fatalf("%+v %+v", before, after)
	}
	if n := w.count("the step daemon of a node's preparer is not connected"); n != 1 || w.count("qits targets leases end "+after[0].ID) != 1 {
		t.Fatalf("%d warnings", n)
	}
}

// A release image's own build waits for the daemon as a step does, and fails
// with the same words.
func TestAnImageThatWaitsForNoDaemonFails(t *testing.T) {
	x := newWaiting(t)
	r := x.request(x.id)
	sb := ownBuilds(x.fixture)
	var st checkout.ImageState
	for range 60 {
		var err error
		if st, err = sb.Build(x.ctx, ownImage(x.fixture, r)); err != nil {
			t.Fatal(err)
		}
		if st.State != checkout.ImageBuilding {
			break
		}
		x.passes(time.Minute)
	}
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "new containers in a row had no step daemon") {
		t.Fatalf("%+v", st)
	}
}

// Only containers made for one given up count: the first after one that ended for
// another reason is no new one in a row.
func TestOnlyContainersMadeForOneGivenUpCount(t *testing.T) {
	x := newWaiting(t)
	first, why := x.box(), "ended for another reason"
	x.tgt.Lose(*first.ContainerID)
	if err := x.q.EndContainer(x.ctx, store.EndContainerParams{ID: first.ID, Detail: &why, UpdatedAt: x.c.now()}); err != nil {
		t.Fatal(err)
	}
	x.untilNew(first)
	for n := range 3 {
		c := x.box()
		x.passes(12 * time.Minute)
		failed := x.fetch().State.String() == apigen.ReleaseStepStateFailed.String()
		if failed != (n == 2) {
			t.Fatalf("container %d after the first: failed %v: %s", n+1, failed, x.describe())
		}
		if n < 2 {
			x.untilNew(c)
		}
	}
}

// untilNew passes until a step waits for another container than old.
func (x *waiting) untilNew(old store.ReleaseContainer) {
	x.t.Helper()
	x.until("a new container", func() bool {
		x.c.add(time.Second)
		got, err := x.q.LiveContainer(x.ctx, x.id)
		return err == nil && got.ContainerID != nil && got.ID != old.ID
	})
	x.untilWaits()
}
