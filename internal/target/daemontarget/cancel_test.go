package daemontarget_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// running runs key on d until it is stored as started.
func (e *env) running(c target.Container, d *daemon, key string) {
	e.t.Helper()
	ch := e.runAsync(c.ID, target.Exec{ID: key, Script: "sleep 60", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: key, StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, key)
	if r := <-ch; r.err != nil {
		e.t.Fatal(r.err)
	}
}

// cancels counts the Cancels for key that the door sent down d for what it
// handled so far. The door handles a connection's frames one at a time, so a
// Started of another step, acked last, marks the end; nothing waits for time.
func (d *daemon) cancels(key string) (n int) {
	d.t.Helper()
	const mark = "step-99-1"
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: mark, StartedAt: time.Now()})
	for {
		switch f := d.next().(type) {
		case *daemonproto.Cancel:
			if f.Key != key {
				d.t.Fatalf("a cancel for %s", f.Key)
			}
			n++
		case *daemonproto.Ack:
			if f.Of == daemonproto.TypeStarted && len(f.Keys) == 1 && f.Keys[0] == mark {
				return n
			}
		}
	}
}

func (d *daemon) heartbeat() {
	d.t.Helper()
	d.send(daemonproto.Heartbeat{Type: daemonproto.TypeHeartbeat})
}

// startGate holds the next StartDaemonStep of key once it is armed.
type startGate struct {
	store.DBTX
	key        string
	armed      atomic.Bool
	held, open chan struct{}
}

func (g *startGate) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "StartDaemonStep ") && args[1] == g.key && g.armed.Swap(false) {
		close(g.held)
		<-g.open
	}
	return g.DBTX.QueryRow(ctx, sql, args...)
}

// A cancel that is stored while a reconnected daemon's Hello is reconciled, after
// its step was looked at, goes to the connection the daemon left. The new one
// gets it too (qits-5527).
func TestACancelDuringAReconnectReachesTheNewConnection(t *testing.T) {
	e := setup(t)
	g := &startGate{DBTX: e.pool, key: "step-2-1", held: make(chan struct{}), open: make(chan struct{})}
	e.replace(e.fake.Preparers, g)
	c := e.start("a")
	old := e.connect(c, "a")
	e.running(c, old, "step-1-1")
	e.running(c, old, "step-2-1")
	g.armed.Store(true)
	d, _, err := e.dial(e.token("a").Token, daemonproto.Hello{LeaseID: c.ID, Steps: []daemonproto.Step{
		{Key: "step-1-1", State: daemonproto.StateRunning}, {Key: "step-2-1", State: daemonproto.StateRunning}}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-g.held:
	case <-time.After(patience):
		t.Fatal("the Hello is never reconciled")
	}
	err = e.dt.Cancel(t.Context(), c.ID, "step-1-1")
	close(g.open)
	if err != nil {
		t.Fatal(err)
	}
	if n := d.cancels("step-1-1"); n != 1 {
		t.Fatalf("%d cancels reached the new connection", n)
	}
}

// Two processes serve during a rollout: the daemon is connected to one, the
// cancel arrives at the other. The daemon's own process sends it on a heartbeat,
// but not while a step may still clean up after an earlier Cancel (qits-5527).
func TestACancelAtAnotherProcessIsSentOnAHeartbeat(t *testing.T) {
	e := setup(t)
	asked := time.Now().Truncate(time.Second)
	var later atomic.Int64
	c := e.start("a")
	other := e.hub
	e.replace(e.fake.Preparers, e.pool)
	e.hub.Now = func() time.Time { return asked.Add(time.Duration(later.Load())) }
	d := e.connect(c, "a")
	e.running(c, d, "step-1-1")
	e.dt.Hub, e.dt.Now = other, func() time.Time { return asked }
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		age  time.Duration
		want int
	}{{0, 0}, {daemonproto.CancelGrace - time.Millisecond, 0}, {daemonproto.CancelGrace, 1}} {
		later.Store(int64(x.age))
		d.heartbeat()
		if n := d.cancels("step-1-1"); n != x.want {
			t.Fatalf("%d cancels on a heartbeat %s after the cancel, not %d", n, x.age, x.want)
		}
	}
}

// unread is a database that cannot list a lease's open steps while on.
type unread struct {
	store.DBTX
	on atomic.Bool
}

func (u *unread) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if u.on.Load() && strings.Contains(sql, "ListOpenDaemonSteps ") {
		return nil, errors.New("the database is away")
	}
	return u.DBTX.Query(ctx, sql, args...)
}

type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Cancels that cannot be read when the daemon connects are logged, keep the
// connection, and are sent on a later heartbeat.
func TestCancelsThatCannotBeReadAreSentLater(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := e.connect(c, "a")
	e.running(c, d, "step-1-1")
	e.drop(d, c)
	asked := time.Now().Truncate(time.Second)
	e.dt.Now = func() time.Time { return asked }
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	u, log := &unread{DBTX: e.pool}, &lines{}
	u.on.Store(true)
	e.replace(e.fake.Preparers, u)
	e.hub.Log = slog.New(slog.NewTextHandler(log, nil))
	e.hub.Now = func() time.Time { return asked.Add(daemonproto.CancelGrace) }
	d = e.connect(c, "a", daemonproto.Step{Key: "step-1-1", State: daemonproto.StateRunning})
	if n := d.cancels("step-1-1"); n != 0 {
		t.Fatalf("%d cancels, though none could be read", n)
	}
	if !strings.Contains(log.String(), "level=WARN msg=\"the cancels of a lease could not be read\"") {
		t.Fatal(log.String())
	}
	u.on.Store(false)
	d.heartbeat()
	if n := d.cancels("step-1-1"); n != 1 {
		t.Fatalf("%d cancels on the heartbeat after", n)
	}
}
