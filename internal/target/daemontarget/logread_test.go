package daemontarget_test

import (
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The reads of a log whose connection dies or says nothing (qits-5578).

type logRead struct {
	page target.LogPage
	err  error
}

func (e *env) logAsync(c target.Container, key string) chan logRead {
	ch := make(chan logRead, 1)
	go func() {
		p, err := e.dt.Log(e.t.Context(), c.ID, key, "")
		ch <- logRead{p, err}
	}()
	return ch
}

func (e *env) read(ch chan logRead) logRead {
	e.t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(patience):
		e.t.Fatal("the read never ends")
	}
	return logRead{}
}

// ended is a step that a daemon holds and that ended.
func ended(key string) daemonproto.Step {
	return daemonproto.Step{Key: key, State: daemonproto.StateExited, ExitCode: new(int)}
}

// holding is a container whose daemon on the wire holds the ended step key.
func (e *env) holding(key string) (target.Container, *daemon) {
	c := e.start("a")
	e.offered(c, target.Exec{ID: key})
	return c, e.connect(c, "a", ended(key))
}

func (d *daemon) asksForLog(key string) *daemonproto.ReadLog {
	d.t.Helper()
	f := d.next()
	r, ok := f.(*daemonproto.ReadLog)
	if !ok || r.Key != key {
		d.t.Fatalf("no log read of %s: %#v", key, f)
	}
	return r
}

func (d *daemon) answers(r *daemonproto.ReadLog, text string) {
	d.t.Helper()
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: r.RequestID, Key: r.Key, Text: text, Next: int64(len(text)), Size: int64(len(text))})
}

// finished runs x to its end on a real daemon.
func (e *env) finished(c target.Container, x target.Exec) {
	e.t.Helper()
	if _, err := e.dt.Run(e.t.Context(), c.ID, x); err != nil {
		e.t.Fatal(err)
	}
	eventually(e.t, "the step ends", func() bool {
		s, err := e.dt.State(e.t.Context(), c.ID, x.ID)
		return err == nil && s.State == target.ExecExited
	})
}

// The connection dies, without being closed, after the step ended and before
// its log is read: the same read is answered once the daemon is back.
func TestALogReadOutlivesItsConnection(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	p := newProxy(t, address(e.url))
	e.serveDaemon(c, p)
	x := target.Exec{ID: "step-1-1", Script: "echo out", Workdir: "/tmp"}
	e.finished(c, x)
	p.die()
	ch := e.logAsync(c, x.ID)
	p.heal(address(e.url))
	if r := e.read(ch); r.err != nil || r.page.Text != "out\n" {
		t.Fatalf("%+v", r)
	}
}

// A connection that is replaced while a read is on its way.
func TestALogReadFollowsToTheNewerConnection(t *testing.T) {
	e := setup(t)
	c, old := e.holding("step-1-1")
	ch := e.logAsync(c, "step-1-1")
	old.asksForLog("step-1-1")
	d, _, err := e.dial(e.token("a").Token, daemonproto.Hello{LeaseID: c.ID, Steps: []daemonproto.Step{ended("step-1-1")}})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	d.answers(d.asksForLog("step-1-1"), "out\n")
	if r := e.read(ch); r.err != nil || r.page.Text != "out\n" {
		t.Fatalf("%+v", r)
	}
}

// A connection that ends with no newer one ends the read, as not connected and
// not as unanswered.
func TestALogReadEndsWithItsConnection(t *testing.T) {
	for name, end := range map[string]func(*env, target.Container, *daemon){
		"the daemon went":     func(_ *env, _ target.Container, d *daemon) { _ = d.c.CloseNow() },
		"the container ended": func(e *env, c target.Container, _ *daemon) { e.hub.Drop(c.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			c, d := e.holding("step-1-1")
			ch := e.logAsync(c, "step-1-1")
			d.asksForLog("step-1-1")
			end(e, c, d)
			if r := e.read(ch); !errors.Is(r.err, daemonhost.ErrNotConnected) {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// A connection that brings nothing after the question is dropped, so the next
// read answers at once; the log is read once the daemon is back.
func TestASilentConnectionIsDroppedAfterALogRead(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	p := newProxy(t, address(e.url))
	e.serveDaemon(c, p, func(d *stepdaemon.Daemon) { d.Heartbeat, d.Silence, d.Meter = time.Hour, time.Hour, nil })
	x := target.Exec{ID: "step-1-1", Script: "echo out", Workdir: "/tmp"}
	e.finished(c, x)
	p.deafen()
	r := e.read(e.logAsync(c, x.ID))
	if r.err == nil || errors.Is(r.err, daemonhost.ErrNotConnected) {
		t.Fatalf("the first read: %+v", r)
	}
	if s := e.dt.Daemon(c.ID, "a"); s.Connected || s.Seen.IsZero() {
		t.Fatalf("the silent connection is kept: %+v", s)
	}
	if r := e.read(e.logAsync(c, x.ID)); !errors.Is(r.err, daemonhost.ErrNotConnected) {
		t.Fatalf("the second read: %+v", r)
	}
	p.heal(address(e.url))
	eventually(t, "the log is read", func() bool {
		p, err := e.dt.Log(t.Context(), c.ID, x.ID, "")
		return err == nil && p.Text == "out\n"
	})
}

// A daemon that sends frames, but not the page, keeps its connection.
func TestATalkingDaemonKeepsItsConnectionAfterALogRead(t *testing.T) {
	e := setup(t)
	c, d := e.holding("step-1-1")
	held := e.hub.Conn(c.ID)
	ch := e.logAsync(c, "step-1-1")
	d.asksForLog("step-1-1")
	d.send(daemonproto.Heartbeat{Type: daemonproto.TypeHeartbeat})
	if r := e.read(ch); r.err == nil || errors.Is(r.err, daemonhost.ErrNotConnected) {
		t.Fatalf("%+v", r)
	}
	if e.hub.Conn(c.ID) != held {
		t.Fatal("the connection was dropped")
	}
	ch = e.logAsync(c, "step-1-1")
	d.answers(d.asksForLog("step-1-1"), "out\n")
	if r := e.read(ch); r.err != nil || r.page.Text != "out\n" {
		t.Fatalf("%+v", r)
	}
}
