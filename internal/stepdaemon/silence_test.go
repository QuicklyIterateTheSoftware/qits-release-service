package stepdaemon

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// wire is a connection in memory that can die without being closed: from then
// on nothing written to either end arrives. A write into it succeeds, as into
// the kernel's buffer, or blocks, as when that buffer is full.
type wire struct {
	net.Conn
	mu    *sync.Mutex
	dead  *chan struct{} // closed when it died
	full  *bool
	close chan struct{}
	once  sync.Once
}

func newWire() (client, server *wire) {
	a, b := net.Pipe()
	mu, dead, full := &sync.Mutex{}, make(chan struct{}), false
	return &wire{Conn: a, mu: mu, dead: &dead, full: &full, close: make(chan struct{})},
		&wire{Conn: b, mu: mu, dead: &dead, full: &full, close: make(chan struct{})}
}

func (w *wire) die(full bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*w.full = full
	close(*w.dead)
}

func (w *wire) isDead() bool {
	select {
	case <-*w.dead:
		return true
	default:
		return false
	}
}

func (w *wire) Write(b []byte) (int, error) {
	if !w.isDead() {
		return w.Conn.Write(b)
	}
	if *w.full {
		<-w.close
		return 0, net.ErrClosed
	}
	return len(b), nil
}

// Close of a dead wire is not seen at the other end.
func (w *wire) Close() error {
	w.once.Do(func() { close(w.close) })
	if w.isDead() {
		_ = w.SetDeadline(time.Unix(1, 0))
		return nil
	}
	return w.Conn.Close()
}

// memory is a door over wires: peers and wires in the order of the dials.
type memory struct {
	door   *door
	dials  chan net.Conn
	closed chan struct{}
	once   sync.Once
	mu     sync.Mutex
	wires  []*wire
}

func (m *memory) Accept() (net.Conn, error) {
	select {
	case c := <-m.dials:
		return c, nil
	case <-m.closed:
		return nil, net.ErrClosed
	}
}
func (m *memory) Close() error   { m.once.Do(func() { close(m.closed) }); return nil }
func (m *memory) Addr() net.Addr { return &net.TCPAddr{} }

func (m *memory) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, s := newWire()
	select {
	case m.dials <- s:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m.mu.Lock()
	m.wires = append(m.wires, c)
	m.mu.Unlock()
	return c, nil
}

func (m *memory) last() (*wire, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wires[len(m.wires)-1], len(m.wires)
}

// inMemory is a daemon with the limits it has in a container, and its door.
// It runs in a synctest bubble, where the clock moves only while everything
// waits: no real time passes, and a slow machine changes nothing.
func inMemory(t *testing.T) (*Daemon, *memory) {
	t.Helper()
	m := &memory{door: &door{peers: make(chan *peer, 16)}, dials: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		p := &peer{c: c, frames: make(chan any, 64), closed: make(chan struct{})}
		go p.read()
		m.door.peers <- p
		<-p.closed
	})}
	go srv.Serve(m)
	tr := &http.Transport{DialContext: m.dial}
	d := testDaemon(t, "ws://door"+daemonproto.Path)
	def := New("", "")
	def.Meter = nil
	d.Heartbeat, d.Silence, d.WriteTimeout = def.Heartbeat, def.Silence, def.WriteTimeout
	d.BackoffBase, d.BackoffCap = def.BackoffBase, def.BackoffCap
	d.Client = &http.Client{Transport: tr}
	d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = m.Close()
		_ = srv.Close()
		tr.CloseIdleConnections()
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, w := range m.wires {
			_ = w.Conn.Close()
		}
	})
	return d, m
}

// reconnected is the daemon's next connection, and how long it took.
func (m *memory) reconnected(t *testing.T) (*peer, *daemonproto.Hello, time.Duration) {
	t.Helper()
	from := time.Now()
	select {
	case p := <-m.door.peers:
		took := time.Since(from)
		t.Cleanup(p.close)
		h, ok := p.next(t).(*daemonproto.Hello)
		if !ok {
			t.Fatal("no hello")
		}
		return p, h, took
	case <-time.After(time.Hour):
		t.Fatal("the daemon did not connect again within an hour")
		return nil, nil, 0
	}
}

const within = 90 * time.Second

// A connection that is dead and not closed: the daemon connects again within
// 90 seconds, whatever moment it died at, and a step offered to the dead
// connection starts once when it is offered again.
func TestADeadConnectionIsLeft(t *testing.T) {
	for _, idle := range []time.Duration{0, 19 * time.Second, 21 * time.Second, 10 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			_, m := inMemory(t)
			p, _, _ := m.reconnected(t)
			time.Sleep(idle)
			synctest.Wait()
			w, _ := m.last()
			w.die(false)
			ran := filepath.Join(t.TempDir(), "ran")
			r := run("step-1-1", "echo x >> "+ran)
			p.send(t, r)

			p, h, took := m.reconnected(t)
			if took > within {
				t.Errorf("idle %s: connected again after %s", idle, took)
			}
			if len(h.Steps) != 0 {
				t.Fatalf("the lost offer arrived: %+v", h.Steps)
			}
			p.send(t, r)
			p.send(t, r)
			if x := until[daemonproto.Exited](t, p, "step-1-1"); x.ExitCode == nil || *x.ExitCode != 0 {
				t.Fatalf("%+v", x)
			}
			if b, _ := os.ReadFile(ran); string(b) != "x\n" {
				t.Fatalf("the step ran %d times", strings.Count(string(b), "x"))
			}
		})
	}
}

// A step that ends while the connection is dead: its end, its own exit code
// and its output come over the next one.
func TestAStepEndsWhileTheConnectionIsDead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, m := inMemory(t)
		p, _, _ := m.reconnected(t)
		dir := t.TempDir()
		p.send(t, run("step-1-1", "echo x >> "+dir+"/ran; until [ -e "+dir+"/go ]; do sleep 0.01; done; echo out; exit 3"))
		until[daemonproto.Started](t, p, "step-1-1")
		w, _ := m.last()
		w.die(false)
		d.mu.Lock()
		s := d.steps["step-1-1"]
		d.mu.Unlock()
		if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		<-s.done

		p, h, took := m.reconnected(t)
		if took > within {
			t.Errorf("connected again after %s", took)
		}
		if st := stepsByKey(h)["step-1-1"]; st.State != daemonproto.StateExited || st.ExitCode == nil || *st.ExitCode != 3 {
			t.Fatalf("%+v", h.Steps)
		}
		x := until[daemonproto.Exited](t, p, "step-1-1")
		if x.ExitCode == nil || *x.ExitCode != 3 {
			t.Fatalf("%+v", x)
		}
		p.send(t, ack(daemonproto.TypeExited, "step-1-1"))
		p.send(t, readLog("step-1-1", 0))
		if l := nextIs[daemonproto.LogPage](t, p); l.Text != "out\n" {
			t.Fatalf("%+v", l)
		}
		if b, _ := os.ReadFile(dir + "/ran"); string(b) != "x\n" {
			t.Fatalf("ran: %q", b)
		}
	})
}

// A write that blocks holds up no step, and ends the connection at its limit.
func TestABlockedWriteHoldsUpNoStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, m := inMemory(t)
		p, _, _ := m.reconnected(t)
		dir := t.TempDir()
		p.send(t, run("step-1-1", "until [ -e "+dir+"/go ]; do sleep 0.01; done"))
		until[daemonproto.Started](t, p, "step-1-1")
		w, _ := m.last()
		w.die(true)
		blocked := time.Now()
		// Handled as frames that were on their way: their answers block.
		for range 2 * maxPages {
			d.handle(&daemonproto.ReadLog{Type: daemonproto.TypeReadLog, RequestID: "r", Key: "step-1-1"})
		}
		r := run("step-2-1", "exit 0")
		d.handle(&r)
		d.mu.Lock()
		one, two := d.steps["step-1-1"], d.steps["step-2-1"]
		d.mu.Unlock()
		if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		<-one.done
		<-two.done
		if took := time.Since(blocked); took != 0 {
			t.Errorf("the blocked write held the steps up for %s", took)
		}
		_, h, _ := m.reconnected(t)
		if took := time.Since(blocked); took > d.WriteTimeout+d.BackoffBase {
			t.Errorf("connected again after %s", took)
		}
		if got := stepsByKey(h); got["step-1-1"].State != daemonproto.StateExited || got["step-2-1"].State != daemonproto.StateExited {
			t.Fatalf("%+v", h.Steps)
		}
	})
}

// A quiet connection that answers is kept: the door sends no frame for hours
// when there is no step.
func TestAQuietConnectionIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, m := inMemory(t)
		p, _, _ := m.reconnected(t)
		time.Sleep(5 * time.Hour)
		if _, n := m.last(); n != 1 {
			t.Fatalf("%d connections", n)
		}
		p.send(t, run("step-1-1", "exit 0"))
		until[daemonproto.Exited](t, p, "step-1-1")
	})
}
