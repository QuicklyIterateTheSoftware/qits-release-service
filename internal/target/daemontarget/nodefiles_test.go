package daemontarget_test

import (
	"errors"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

const nodeBox = "00000000-0000-4000-8000-0000000000c3"

func (e *env) nodeContainer(kind, hash string) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.t.Context(), `insert into release_node_standing (node_id, kind, node_name, container_id, request_hash) values ('n', $1, 'n', $2, $3)`, kind, nodeBox, hash); err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := e.dt.BuilderEnv(e.t.Context(), nodeBox); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) nodeDaemon(mark string) *daemon {
	e.t.Helper()
	d, _, err := e.dial(e.token("image-builder/"+nodeBox).Token, daemonproto.Hello{LeaseID: nodeBox, Spec: mark})
	if err != nil {
		e.t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		e.t.Fatalf("no hello ack: %+v", a)
	}
	e.registered(d, nodeBox)
	return d
}

func (e *env) set(what string) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.t.Context(), "update release_node_standing set "+what); err != nil {
		e.t.Fatal(err)
	}
}

// A command starts in a node's preparer only when no exchange waits, and only in the
// container of the last request (qits-5451).
func TestCommandOfANodesPreparer(t *testing.T) {
	e := setup(t)
	e.nodeContainer("PREPARER", "mark-1")
	d := e.nodeDaemon("mark-1")
	if err := e.dt.Sweep(t.Context()); err != nil || e.token("image-builder/"+nodeBox).LeaseID == nil {
		t.Fatalf("the sweep took its token (%v)", err)
	}
	if mark, connected := e.dt.DaemonSpec(nodeBox); mark != "mark-1" || !connected {
		t.Errorf("its daemon names %q, connected %v", mark, connected)
	}
	x := target.Exec{ID: "step-1", Script: "true", WorkKey: "rel-a-rr-1"}
	for _, held := range []string{"exchanging = true", "exchanging = false, request_hash = 'mark-2'"} {
		e.set(held)
		if _, err := e.dt.Run(t.Context(), nodeBox, x); !errors.Is(err, target.ErrReplacing) {
			t.Errorf("with %s the command answers %v", held, err)
		}
		if rows := e.rows(nodeBox); len(rows) != 0 {
			t.Errorf("a command that was not sent holds up the exchange: %+v", rows)
		}
	}
	e.set("request_hash = 'mark-1'")
	done := e.runAsync(nodeBox, x)
	run, ok := d.next().(*daemonproto.Run)
	if !ok || run.Key != "step-1" || run.WorkKey != "rel-a-rr-1" {
		t.Fatalf("the daemon got %+v: without the work key it does not refuse a directory that is not there", run)
	}
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: run.Key, Reason: "no"})
	if r := <-done; !errors.Is(r.err, target.ErrNotReady) {
		t.Errorf("the refusal answers %v", r.err)
	}
}

// The keeper works on during its exchange: it asks nobody.
func TestCommandOfANodesKeeper(t *testing.T) {
	e := setup(t)
	e.nodeContainer("KEEPER", "mark-2")
	e.set("exchanging = true")
	d := e.nodeDaemon("mark-1")
	done := e.runAsync(nodeBox, target.Exec{ID: "make", Script: "true"})
	run, ok := d.next().(*daemonproto.Run)
	if !ok || run.Key != "make" {
		t.Fatalf("the daemon got %+v", run)
	}
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: run.Key, Reason: "no"})
	<-done
}
