package daemontarget_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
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

// patience bounds a wait for something that has to happen; nothing is timed.
const patience = 30 * time.Second

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never: " + what)
		}
	}
}

// proxy is a TCP proxy whose connections can die without being closed.
type proxy struct {
	ln   net.Listener
	mu   sync.Mutex
	to   string
	cut  bool
	mute bool // nothing reaches the daemon
	gen  int  // of the connections that still forward
	open []net.Conn
}

func newProxy(t *testing.T, to string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, to: to}
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.open {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			to, cut, gen := p.to, p.cut, p.gen
			p.open = append(p.open, c)
			p.mu.Unlock()
			if cut {
				c.Close()
				continue
			}
			up, err := net.Dial("tcp", to)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.open = append(p.open, up)
			p.mu.Unlock()
			go p.pipe(c, up, gen, true)
			go p.pipe(up, c, gen, false)
		}
	}()
	return p
}

func (p *proxy) pipe(dst, src net.Conn, gen int, down bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		p.mu.Lock()
		if gen != p.gen {
			// Dead: nothing goes on, also no end, and nothing is read any more.
			p.mu.Unlock()
			return
		}
		if n > 0 && !(down && p.mute) {
			_, _ = dst.Write(buf[:n])
		}
		if err != nil {
			dst.Close()
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
}

// die ends every connection without closing it, and lets no new one through
// until heal.
func (p *proxy) die() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	p.cut = true
}

func (p *proxy) heal(to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut, p.mute, p.to = false, false, to
}

// deafen lets nothing more through to the daemon until heal.
func (p *proxy) deafen() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mute = true
}

func address(wsURL string) string {
	return strings.TrimSuffix(strings.TrimPrefix(wsURL, "ws://"), daemonproto.Path)
}

// replace is a new process of qits-release on the same database.
func (e *env) replace(preparers func(context.Context) ([]target.Container, error), db store.DBTX) {
	e.t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.hub = &daemonhost.Hub{DB: db, Preparers: preparers, Log: log, Lifetime: e.t.Context()}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, e.idp.Validator().Middleware()(e.hub))
	srv := httptest.NewServer(mux)
	e.t.Cleanup(srv.Close)
	e.url = "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path
	e.dt.Hub = e.hub
}

// serveDaemon runs the real step daemon of c through p.
func (e *env) serveDaemon(c target.Container, p *proxy, set ...func(*stepdaemon.Daemon)) (state string) {
	t := e.t
	t.Helper()
	d := stepdaemon.New("ws://"+p.ln.Addr().String()+daemonproto.Path, e.token("a").Token)
	d.LeaseID = c.ID
	d.State = filepath.Join(t.TempDir(), "state")
	d.WorkRoot = t.TempDir()
	d.MirrorDir = e.mirror
	d.Environ = stepdaemon.Scrub(os.Environ())
	d.MemoryEvents = filepath.Join(t.TempDir(), "memory.events")
	d.Grace = time.Second
	d.BackoffBase, d.BackoffCap = 10*time.Millisecond, 50*time.Millisecond
	d.Heartbeat, d.Silence = 100*time.Millisecond, 2*time.Second
	d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, f := range set {
		f(d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "the daemon connects", func() bool { return e.hub.Connected(c.ID) })
	return d.State
}

// offered makes x the daemon's step, so that it is never an exec, also when
// the daemon is away at the moment.
func (e *env) offered(c target.Container, x target.Exec) {
	e.t.Helper()
	if _, err := store.Open(e.pool).OfferDaemonStep(e.t.Context(), store.OfferDaemonStepParams{LeaseID: c.ID, Key: x.ID}); err != nil {
		e.t.Fatal(err)
	}
}

// ranOnce runs x as the checkout does, until it ended, and says it ran once
// and ended with 3 and the output "out".
func (e *env) ranOnce(c target.Container, x target.Exec, ran string) {
	t := e.t
	t.Helper()
	var s target.ExecState
	eventually(t, "the step ends", func() bool {
		var err error
		s, err = e.dt.State(t.Context(), c.ID, x.ID)
		if errors.Is(err, target.ErrNotFound) {
			_, err = e.dt.Run(t.Context(), c.ID, x)
			if err != nil && !errors.Is(err, target.ErrNotReady) {
				t.Fatal(err)
			}
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return s.State != target.ExecRunning
	})
	if s.State != target.ExecExited || s.ExitCode == nil || *s.ExitCode != 3 {
		t.Fatalf("%+v", s)
	}
	eventually(t, "the log is read", func() bool {
		p, err := e.dt.Log(t.Context(), c.ID, x.ID, "")
		return err == nil && p.Text == "out\n"
	})
	if b, _ := os.ReadFile(ran); string(b) != "x\n" {
		t.Fatalf("ran: %q", b)
	}
	if n := len(e.fake.Ran()); n != 0 {
		t.Fatalf("%d execs", n)
	}
}

// The connection dies without being closed (qits-5505). The daemon connects
// again, while the door still holds the dead connection, after it gave it up,
// or to a new process of qits-release. A step offered to the dead connection
// starts, and one that ended meanwhile is reported, each exactly once.
func TestTheConnectionDiesWithoutAnEnd(t *testing.T) {
	doors := []struct {
		name  string
		start func(*env)
		away  func(*env, target.Container)
	}{
		{"held by the door", func(*env) {}, func(e *env, c target.Container) {
			if !e.hub.Connected(c.ID) {
				e.t.Log("a pause of seconds made the daemon connect again before: the door holds no connection")
			}
		}},
		{"given up by the door", func(e *env) { e.hub.ReadTimeout = 2 * time.Second }, func(e *env, c target.Container) {
			eventually(e.t, "the door gives the connection up", func() bool { return !e.hub.Connected(c.ID) })
		}},
		{"qits-release replaced", func(*env) {}, func(e *env, _ target.Container) { e.replace(e.fake.Preparers, e.pool) }},
	}
	for _, door := range doors {
		t.Run(door.name+"/offered", func(t *testing.T) {
			e := setup(t)
			e.dt.OfferWait = 100 * time.Millisecond
			door.start(e)
			c := e.start("a")
			p := newProxy(t, address(e.url))
			e.serveDaemon(c, p)
			ran := filepath.Join(t.TempDir(), "ran")
			x := target.Exec{ID: "step-1-1", Script: "echo x >> " + ran + "; echo out; exit 3", Workdir: "/tmp"}
			e.offered(c, x)
			p.die()
			if _, err := e.dt.Run(t.Context(), c.ID, x); !errors.Is(err, target.ErrNotReady) {
				t.Fatal(err)
			}
			door.away(e, c)
			p.heal(address(e.url))
			e.ranOnce(c, x, ran)
		})
		t.Run(door.name+"/ended", func(t *testing.T) {
			e := setup(t)
			door.start(e)
			c := e.start("a")
			p := newProxy(t, address(e.url))
			state := e.serveDaemon(c, p)
			dir := t.TempDir()
			x := target.Exec{ID: "step-1-1", Script: "echo x >> " + dir + "/ran; until [ -e " + dir + "/go ]; do sleep 0.02; done; echo out; exit 3", Workdir: "/tmp"}
			e.offered(c, x)
			eventually(t, "the step starts", func() bool {
				s, err := e.dt.Run(t.Context(), c.ID, x)
				return err == nil && s.State == target.ExecRunning
			})
			p.die()
			if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the step's end is written", func() bool {
				_, err := os.Stat(filepath.Join(state, x.ID, "exit"))
				return err == nil
			})
			door.away(e, c)
			if s, err := e.dt.State(t.Context(), c.ID, x.ID); err != nil || s.State != target.ExecRunning {
				t.Fatal("the end arrived over a dead connection", s, err)
			}
			p.heal(address(e.url))
			e.ranOnce(c, x, dir+"/ran")
		})
	}
}

// A connection whose Hello is handled only after a newer one took over: the
// Hello knows nothing of the step that started since, which is not lost.
func TestALateHelloLosesNoStep(t *testing.T) {
	e := setup(t)
	late, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.replace(func(ctx context.Context) ([]target.Container, error) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(held)
			<-late
		}
		return e.fake.Preparers(ctx)
	}, e.pool)
	if _, err := e.dt.Preparer(t.Context(), "target-1"); err != nil {
		t.Fatal(err)
	}
	list, err := e.fake.Preparers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	lease, bearer := list[0].ID, e.token(daemonhost.PreparerOwnerRef).Token
	old, _, err := e.dial(bearer, daemonproto.Hello{LeaseID: lease})
	if err != nil {
		t.Fatal(err)
	}
	<-held
	d, _, err := e.dial(bearer, daemonproto.Hello{LeaseID: lease})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	e.registered(d, lease)
	ch := e.runAsync(lease, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	<-ch
	close(late)
	select {
	case <-old.closed:
	case <-time.After(patience):
		t.Fatal("the late connection is kept")
	}
	e.waitRow(lease, "step-1-1", daemonhost.Running)
	d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: "step-1-1", State: daemonproto.StateExited, ExitCode: new(int)}})
	d.ack(daemonproto.TypeExited, "step-1-1")
	if s, err := e.dt.State(t.Context(), lease, "step-1-1"); err != nil || s.State != target.ExecExited {
		t.Fatal(s, err)
	}
}

// gate holds the first read of a lease's steps.
type gate struct {
	store.DBTX
	taken      atomic.Bool
	held, open chan struct{}
}

func (g *gate) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "ListDaemonSteps ") && !g.taken.Swap(true) {
		close(g.held)
		<-g.open
	}
	return g.DBTX.Query(ctx, sql, args...)
}

// Two connections of one lease are reconciled one after the other, and the
// newer one stays.
func TestHellosOfOneLeaseTakeTurns(t *testing.T) {
	e := setup(t)
	g := &gate{DBTX: e.pool, held: make(chan struct{}), open: make(chan struct{})}
	e.replace(e.fake.Preparers, g)
	c := e.start("a")
	hello := daemonproto.Hello{LeaseID: c.ID}
	old, _, err := e.dial(e.token("a").Token, hello)
	if err != nil {
		t.Fatal(err)
	}
	<-g.held
	d, _, err := e.dial(e.token("a").Token, hello)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	time.Sleep(200 * time.Millisecond) // the newer one would be registered by now
	if e.hub.Connected(c.ID) {
		t.Fatal("registered while an older Hello is still reconciled")
	}
	close(g.open)
	select {
	case <-old.closed:
	case <-time.After(patience):
		t.Fatal("the older connection is kept")
	}
	ch := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	if got := <-ch; got.err != nil {
		t.Fatal(got.err)
	}
}
