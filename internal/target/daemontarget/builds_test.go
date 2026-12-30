package daemontarget_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

const sharedAddr = "tcp://shared:1234"

// sharing is a target with the image builders of the nodes. As
// they do, it answers no address for an id that ended.
type sharing struct {
	*targettest.Fake
	mu    sync.Mutex
	asked []string
	open  map[string]bool
	ended map[string]bool
	// begin and end, when set, answer instead; why has no address answered.
	begin func(id string) error
	end   func(id string) error
	why   string
}

func (s *sharing) BeginImageBuild(_ context.Context, lease, id, image string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, "begin "+id+" "+image)
	if s.begin != nil {
		if err := s.begin(id); err != nil {
			return "", "", err
		}
	}
	switch k := lease + "/" + id; {
	case s.why != "":
		return "", s.why, nil
	case s.ended[k]:
		return "", "it ended", nil
	default:
		s.open[k] = true
	}
	return sharedAddr, "", nil
}

func (s *sharing) EndImageBuild(_ context.Context, lease, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, "end "+id)
	if s.end != nil {
		if err := s.end(id); err != nil {
			return err
		}
	}
	delete(s.open, lease+"/"+id)
	s.ended[lease+"/"+id] = true
	return nil
}

// set changes how it answers.
func (s *sharing) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *sharing) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

type sharedEnv struct {
	*env
	s     *sharing
	clock time.Time
	cmu   sync.Mutex
	log   bytes.Buffer
}

func (e *sharedEnv) now() time.Time {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	return e.clock
}

func (e *sharedEnv) later(d time.Duration) {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	e.clock = e.clock.Add(d)
}

func setupShared(t *testing.T) *sharedEnv {
	t.Helper()
	e := &sharedEnv{env: setup(t), clock: time.Now()}
	e.s = &sharing{Fake: e.fake, open: map[string]bool{}, ended: map[string]bool{}}
	e.dt.Inner, e.dt.Builders, e.dt.Now = e.s, e.s, e.now
	e.dt.Logger = slog.New(slog.NewTextHandler(&e.log, nil))
	return e
}

// restarted is a new process on the same database: its hub knows no offer.
func (e *sharedEnv) restarted() {
	e.t.Helper()
	e.hub = &daemonhost.Hub{DB: e.pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Lifetime: e.t.Context()}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, e.idp.Validator().Middleware()(e.hub))
	srv := httptest.NewServer(mux)
	e.t.Cleanup(srv.Close)
	e.url = "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path
	e.dt = &daemontarget.Target{Inner: e.s, Builders: e.s, Hub: e.hub, DB: e.pool, Tokens: e.tokens, Logger: e.dt.Logger,
		ToolsImage: e.dt.ToolsImage, URL: e.url, OfferWait: e.dt.OfferWait, Now: e.now}
}

func (e *sharedEnv) endBuilds() {
	e.t.Helper()
	if err := e.dt.EndBuilds(e.t.Context(), ""); err != nil {
		e.t.Fatal(err)
	}
}

func (e *sharedEnv) want(calls ...string) {
	e.t.Helper()
	if got := e.s.calls(); !slices.Equal(got, calls) {
		e.t.Fatalf("asked %q, want %q", got, calls)
	}
}

func build() target.Exec {
	return target.Exec{ID: "step-1-1", Script: "build", Workdir: "/tmp",
		Env: map[string]string{target.EnvSharedBuild: "img", target.EnvSharedBuildHost: "tcp://caller", "A": "b"}}
}

// started runs the build through d until it runs, with address in its env.
func (e *sharedEnv) started(d *daemon, c target.Container, address string) {
	e.t.Helper()
	x := build()
	ch := e.runAsync(c.ID, x)
	r := d.run()
	if got, set := r.Env[target.EnvSharedBuildHost]; got != address || set != (address != "") || r.Env["A"] != "b" || r.Env[target.EnvSharedBuild] != "img" {
		e.t.Fatalf("%v", r.Env)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: r.Key, StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, r.Key)
	if got := <-ch; got.err != nil || got.s.State != target.ExecRunning || !maps.Equal(x.Env, build().Env) {
		e.t.Fatal(got, x.Env)
	}
}

func (e *sharedEnv) exited(d *daemon, state string) {
	e.t.Helper()
	code := 0
	d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: "step-1-1", State: state, ExitCode: &code}})
	d.ack(daemonproto.TypeExited, "step-1-1")
}

// The build gets the address through the daemon, no exec; it is ended once,
// soon after a read says that the step is over, and never while it runs.
func TestABuildGetsTheSharedBuilderThroughTheDaemon(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	d := e.connect(c, "a")
	e.started(d, c, sharedAddr)
	if len(e.fake.Ran()) != 0 {
		t.Fatal(e.fake.Ran())
	}
	e.later(time.Hour)
	e.endBuilds()
	e.want("begin step-1-1 img")

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.dt.RunBuildEnds(ctx, time.Hour) }()
	defer func() { stop(); <-done }()
	e.exited(d, daemonproto.StateExited)
	if s, err := e.dt.State(t.Context(), c.ID, "step-1-1"); err != nil || s.State != target.ExecExited {
		t.Fatal(s, err)
	}
	for deadline := time.Now().Add(5 * time.Second); e.rows(c.ID)[0].BuildEndedAt == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the build is never ended")
		}
	}
	e.later(time.Hour)
	e.endBuilds()
	if s, err := e.dt.Run(t.Context(), c.ID, build()); err != nil || s.State != target.ExecExited {
		t.Fatal(s, err)
	}
	e.want("begin step-1-1 img", "end step-1-1")
}

// Without an address the build uses its request's own builder; why is logged
// once.
func TestABuildWithoutAnAddressUsesItsOwnBuilder(t *testing.T) {
	e := setupShared(t)
	e.s.why = "it did not start"
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	e.dt.OfferWait = 2 * time.Second
	e.started(d, c, "")
	if n := strings.Count(e.log.String(), "it did not start"); n != 1 {
		t.Fatalf("logged %d times: %s", n, e.log.String())
	}
	if got := e.log.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "an image build gets no shared builder; it uses its request's own") || strings.Contains(got, "level=WARN") {
		t.Fatalf("own builder fallback should log INFO, not WARN: %s", got)
	}
}

// A refusal waits, and a failed ask is the caller's error; the build it may have begun is on record, asked for again under
// its id, and nothing is offered or run meanwhile.
func TestAnAskThatFailsWaits(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	d := e.connect(c, "a")
	lost := errors.New("504")
	for _, want := range []error{fmt.Errorf("%w: short disk", target.ErrNotReady), lost} {
		e.s.set(func() { e.s.begin = func(string) error { return want } })
		if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, want) {
			t.Fatal(err)
		}
		if r := e.rows(c.ID); len(r) != 1 || r[0].State != daemonhost.Offered || r[0].BuildBegunAt == nil {
			t.Fatalf("%+v", r)
		}
		if _, err := e.dt.State(t.Context(), c.ID, "step-1-1"); !errors.Is(err, target.ErrNotFound) {
			t.Fatal(err)
		}
	}
	d.quiet()
	e.s.set(func() { e.s.begin = nil })
	e.started(d, c, sharedAddr)
	e.want("begin step-1-1 img", "begin step-1-1 img", "begin step-1-1 img")
	if len(e.fake.Ran()) != 0 {
		t.Fatal(e.fake.Ran())
	}
}

// An older runner or qits-system: the build goes to the daemon without an
// address, and as none began at the runner, no end is owed. Offered again, it
// asks under a new id, and gets the builder of a runner updated meanwhile.
func TestAnOlderQitsSystemLeavesTheBuildItsOwnBuilder(t *testing.T) {
	e := setupShared(t)
	e.s.begin = func(string) error { return target.ErrNoSharedBuilder }
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	if r := d.run(); r.Env[target.EnvSharedBuildHost] != "" {
		t.Fatal(r.Env)
	}
	e.dt.OfferWait = 2 * time.Second
	e.started(d, c, "")
	e.exited(d, daemonproto.StateExited)
	e.later(time.Hour)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1.2 img")
	if !strings.Contains(e.log.String(), target.ErrNoSharedBuilder.Error()) || len(e.fake.Ran()) != 0 {
		t.Fatal(e.log.String(), e.fake.Ran())
	}

	b := e.start("b")
	d = e.connect(b, "b")
	e.dt.OfferWait = 100 * time.Millisecond
	if _, err := e.dt.Run(t.Context(), b.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	e.dt.OfferWait = 2 * time.Second
	e.s.set(func() { e.s.begin = nil })
	e.started(d, b, sharedAddr)
	e.exited(d, daemonproto.StateExited)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1.2 img", "begin step-1-1 img", "begin step-1-1.2 img", "end step-1-1.2")
}

// A process that ends between the ask and the offer: the next one finds the
// build on record, although the daemon's hello finds no offer to repeat.
func TestARestartBetweenTheAskAndTheOffer(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	d := e.connect(c, "a")
	ctx, die := context.WithCancel(t.Context())
	e.s.begin = func(string) error { die(); return nil }
	if _, err := e.dt.Run(ctx, c.ID, build()); err == nil {
		t.Fatal("it was offered")
	}
	d.quiet()
	e.s.set(func() { e.s.begin = nil })
	e.restarted()
	d = e.connect(c, "a")
	e.started(d, c, sharedAddr)
	e.exited(d, daemonproto.StateExited)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1 img", "end step-1-1")
}

// A refused offer keeps the build for the next one; when none comes for a
// while it is ended, and a later offer asks under a new id.
func TestABuildThatNeverStartsIsEnded(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	d := e.connect(c, "a")
	refuse := func() {
		t.Helper()
		ch := e.runAsync(c.ID, build())
		d.run()
		d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: "step-1-1", Busy: true, Reason: "4 run"})
		d.ack(daemonproto.TypeRefused, "step-1-1")
		if got := <-ch; !errors.Is(got.err, target.ErrBusy) {
			t.Fatal(got)
		}
	}
	refuse()
	e.later(4 * time.Minute)
	e.endBuilds()
	refuse()
	e.later(4 * time.Minute)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1 img")
	e.later(2 * time.Minute)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1 img", "end step-1-1")
	e.started(d, c, sharedAddr)
	e.exited(d, daemonproto.StateLost)
	e.endBuilds()
	e.want("begin step-1-1 img", "begin step-1-1 img", "end step-1-1", "begin step-1-1.2 img", "end step-1-1.2")
}

// An offer whose daemon is away may run: only its answer, or the end of the
// container, ends the build.
func TestAnOfferIsNotGivenUpWhileItsDaemonIsAway(t *testing.T) {
	e := setupShared(t)
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	_ = d.c.Close(websocket.StatusNormalClosure, "")
	for e.hub.Connected(c.ID) {
		time.Sleep(5 * time.Millisecond)
	}
	e.later(time.Hour)
	e.endBuilds()
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	e.want("begin step-1-1 img")
}

// A cancel while the step is only offered ends the build.
func TestACancelWhileOfferedEndsTheBuild(t *testing.T) {
	e := setupShared(t)
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	if _, err := e.dt.Run(t.Context(), c.ID, build()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	e.endBuilds()
	e.later(time.Hour)
	e.endBuilds()
	e.want("begin step-1-1 img", "end step-1-1")
}

// A cancel that comes while the ask is under way: the end that was said before
// the build began is said again.
func TestACancelDuringTheAskEndsTheBuild(t *testing.T) {
	e := setupShared(t)
	e.dt.OfferWait = 100 * time.Millisecond
	c := e.start("a")
	e.connect(c, "a")
	inAsk, goOn := make(chan struct{}), make(chan struct{})
	slow := &slowAsk{sharing: e.s, in: inAsk, out: goOn}
	e.dt.Builders = slow
	ch := e.runAsync(c.ID, build())
	<-inAsk
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	e.endBuilds()
	close(goOn)
	<-ch
	e.endBuilds()
	e.want("end step-1-1", "begin step-1-1 img", "end step-1-1")
}

type slowAsk struct {
	*sharing
	in, out chan struct{}
}

func (s *slowAsk) BeginImageBuild(ctx context.Context, lease, id, image string) (string, string, error) {
	close(s.in)
	<-s.out
	return s.sharing.BeginImageBuild(ctx, lease, id, image)
}

// An end that fails is said again, each time after a longer wait, by any
// process.
func TestAnEndThatFailsIsSaidAgain(t *testing.T) {
	e := setupShared(t)
	c := e.start("a")
	d := e.connect(c, "a")
	e.started(d, c, sharedAddr)
	e.exited(d, daemonproto.StateExited)
	e.s.set(func() { e.s.end = func(string) error { return target.ErrNoSharedBuilder } })
	for range 3 {
		e.endBuilds() // not hot
	}
	e.want("begin step-1-1 img", "end step-1-1")
	e.later(16 * time.Second)
	e.restarted()
	e.endBuilds()
	e.later(16 * time.Second) // the second wait is 30 s
	e.endBuilds()
	e.want("begin step-1-1 img", "end step-1-1", "end step-1-1")
	e.s.set(func() { e.s.end = nil })
	e.later(15 * time.Second)
	e.endBuilds()
	e.later(time.Hour)
	e.endBuilds()
	e.want("begin step-1-1 img", "end step-1-1", "end step-1-1", "end step-1-1")
}

// A lost container: its running build is ended before its row goes. While the
// end fails the row stays, but not for ever; a lease that is gone needs none.
func TestALostContainersBuildIsEnded(t *testing.T) {
	for name, c := range map[string]struct {
		end    error
		sweeps int
	}{"ended": {nil, 1}, "no such lease": {target.ErrNotFound, 1}, "offline": {errors.New("offline"), 5}} {
		t.Run(name, func(t *testing.T) {
			e := setupShared(t)
			ctr := e.start("a")
			d := e.connect(ctr, "a")
			e.started(d, ctr, sharedAddr)
			e.fake.Lose(ctr.ID)
			e.s.set(func() { e.s.end = func(string) error { return c.end } })
			calls := []string{"begin step-1-1 img"}
			for n := 1; n <= c.sweeps; n++ {
				if err := e.dt.Sweep(t.Context()); err != nil {
					t.Fatal(err)
				}
				calls = append(calls, "end step-1-1")
				e.want(calls...)
				if rows := e.rows(ctr.ID); (len(rows) == 0) != (n == c.sweeps) || len(rows) == 1 && rows[0].State != daemonhost.Lost {
					t.Fatalf("after sweep %d: %+v", n, rows)
				}
				e.later(10 * time.Minute)
			}
			if _, err := store.Open(e.pool).GetDaemonToken(t.Context(), "a"); err == nil {
				t.Fatal("the token stays")
			}
		})
	}
}

// builders is a sharing with image builders of this service (qits-5760).
type builders struct {
	*sharing
	env map[string]string
	err error
}

func (b builders) BuildEnv(context.Context, string, string) (map[string]string, error) {
	return maps.Clone(b.env), b.err
}

// What lets a build into a builder of this service reaches its step with the address, and
// nobody else can set it.
func TestABuildGetsItsCertificateWithTheAddress(t *testing.T) {
	theirs := map[string]string{target.EnvSharedBuildCA: "ca", target.EnvSharedBuildCert: "cert", target.EnvSharedBuildKey: "key",
		target.EnvSharedBuildCaches: "project-1"}
	for name, want := range map[string]map[string]string{"a builder of this service": theirs, "one without a certificate": nil} {
		t.Run(name, func(t *testing.T) {
			e := setupShared(t)
			e.dt.Builders = builders{sharing: e.s, env: want}
			c := e.start("a")
			d := e.connect(c, "a")
			x := build()
			x.Env[target.EnvSharedBuildKey], x.Env[target.EnvSharedBuildCaches] = "caller's", "project-2"
			ch := e.runAsync(c.ID, x)
			r := d.run()
			if r.Env[target.EnvSharedBuildHost] != sharedAddr {
				t.Errorf("the address is %q", r.Env[target.EnvSharedBuildHost])
			}
			for k := range theirs {
				if r.Env[k] != want[k] {
					t.Errorf("%s is %q, want %q", k, r.Env[k], want[k])
				}
			}
			if !stepdaemon.IsSecret(target.EnvSharedBuildKey) {
				t.Error("the step daemon writes the key down")
			}
			d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: r.Key, StartedAt: time.Now()})
			d.ack(daemonproto.TypeStarted, r.Key)
			<-ch
		})
	}
	t.Run("it cannot be had", func(t *testing.T) {
		e := setupShared(t)
		e.dt.Builders = builders{sharing: e.s, err: errors.New("no database")}
		c := e.start("a")
		e.connect(c, "a")
		if _, err := e.dt.Run(t.Context(), c.ID, build()); err == nil {
			t.Error("the build is offered without its certificate")
		}
	})
}

// BuildEnv is no certificate.
func (*sharing) BuildEnv(context.Context, string, string) (map[string]string, error) {
	return nil, nil
}
