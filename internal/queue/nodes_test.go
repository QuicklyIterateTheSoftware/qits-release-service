package queue_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

type fakeNodes struct {
	got []system.Node
	err error
}

func (f *fakeNodes) Nodes(context.Context) ([]system.Node, error) { return f.got, f.err }

// volume stores the work volume of a request: on target, or on none yet.
func (f *fixture) volume(request, state string, target *string) {
	f.exec(`insert into release_volume (request_id, work_key, state, target_id, attempts, due_at, created_at, updated_at)
		values ($1::text, 'rel-' || $1::text, $2, $3, 0, $4, $4, $4)`, request, state, target, at(0))
}

func nodesInShort(v apigen.ReleaseNodesDto) string {
	out := []string{fmt.Sprintf("%d/%d/%d", v.Waiting, v.TypicalMb, v.BeginMb)}
	for _, n := range v.Nodes {
		out = append(out, fmt.Sprintf("%s %s %d/%d +%d f%d w%d", n.Node, n.Home, n.Running, n.AtMost, n.Fits, n.FreeMb, n.Waiting))
	}
	return strings.Join(out, "; ")
}

// Every node by name with what waits there: a request whose steps only ask for
// memory waits, one that runs a step or has nothing to do does not, and one that has
// no node yet is counted apart.
func TestReadNodes(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	t1 := ptr("t1")
	for i, r := range []struct {
		id, volume string
		target     *string
		steps      []string
	}{
		{"asks", "HELD", t1, []string{"SUCCEEDED", "LEASED", "QUEUED"}},
		{"runs", "HELD", t1, []string{"RUNNING", "LEASED"}},
		{"gate", "HELD", t1, []string{"SUCCEEDED"}},
		{"new", "COMMISSIONING", nil, nil},
		{"ended", "RELEASED", t1, nil},
	} {
		w := f.request(r.id, "p", "r", "app", i+1, "FOLDED")
		f.volume(r.id, r.volume, r.target)
		for pos, state := range r.steps {
			f.step(stepRow{id: int64(10*i + pos + 1), request: r.id, worktree: w, pos: pos, name: "test", state: state, target: r.target})
		}
	}
	src := &fakeNodes{got: []system.Node{{ID: "t2", Name: "workstation"}, {ID: "t1", Name: "laptop"}}}
	control := &fakeControl{freeMB: map[string]int64{"t1": 4000, "t2": 24000}}
	now := at(0)
	r := &queue.Reader{DB: f.pool, Nodes: src, Now: func() time.Time { return now },
		Containers: &room.Containers{API: control, Service: subject, Placed: func(context.Context) (room.Placed, error) {
			return room.Placed{Listed: map[string]bool{"t1": true, "t2": true}, HeldMB: map[string][]int{"t1": {4000, 4000}}}, nil
		}}}
	read := func(want string) {
		t.Helper()
		v, err := r.ReadNodes(ctx)
		if got := nodesInShort(v); err != nil || got != want {
			t.Errorf("%s, %v; want %s", got, err, want)
		}
	}
	read("1/4000/2048; laptop NODES_CONTROL 2/3 +1 f4000 w1; workstation NODES_CONTROL 0/6 +2 f24000 w0")

	// A burst is one read; a second later the place is gone.
	control.freeMB["t1"] = 0
	now = now.Add(999 * time.Millisecond)
	read("1/4000/2048; laptop NODES_CONTROL 2/3 +1 f4000 w1; workstation NODES_CONTROL 0/6 +2 f24000 w0")
	if control.reads != 1 {
		t.Errorf("%d reads of nodes-control for a burst", control.reads)
	}
	now = now.Add(time.Millisecond)
	read("1/4000/2048; laptop NODES_CONTROL 2/2 +0 f0 w1; workstation NODES_CONTROL 0/6 +2 f24000 w0")

	// The nodes cannot be read: no older answer stands in.
	now, src.err = now.Add(time.Second), errors.New("503")
	if v, err := r.ReadNodes(ctx); !errors.Is(err, queue.ErrNoNodes) || len(v.Nodes) != 0 {
		t.Errorf("without the nodes: %+v, %v", v, err)
	}
	if _, err := (&queue.Reader{DB: f.pool}).ReadNodes(ctx); !errors.Is(err, queue.ErrNoNodes) {
		t.Errorf("nobody to ask: %v", err)
	}
}

// fakeControl is nodes-control with that much memory free on each node.
type fakeControl struct {
	freeMB map[string]int64
	reads  int
}

func (f *fakeControl) Resources(context.Context) (out []nodescontrol.Resources, _ error) {
	f.reads++
	for id, mb := range f.freeMB {
		out = append(out, nodescontrol.Resources{NodeID: id, State: nodescontrol.StateCurrent,
			ContainerMemory: &nodescontrol.ContainerMemory{FreeBytes: mb << 20},
			Load: &nodescontrol.Load{Seconds: ptr(30), Average: &nodescontrol.LoadAverage{OneMinute: 1, CPUs: ptr(8)},
				Busy: &nodescontrol.LoadBusy{Percent: 10}}})
	}
	return out, nil
}

func (f *fakeControl) Nodes(context.Context) ([]nodescontrol.Node, error) { return nil, nil }

func (f *fakeControl) Allotments(context.Context, string) (out []nodescontrol.ServiceMemory, _ error) {
	for id, mb := range f.freeMB {
		m := nodescontrol.ServiceMemory{Service: "dev-qits-release", NewJobMB: &mb}
		m.Node.ID = id
		out = append(out, m)
	}
	return out, nil
}

// A node takes requests by the memory that the newest ended requests asked for in their containers.
func TestReadNodesByTheMemoryOfTheNewest(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	// Of 20 ended requests six asked for 6000 MB at most in their container, one of
	// them for an image alone that is no step; what the preparer took does not count.
	for i := 1; i <= 20; i++ {
		id := fmt.Sprintf("r%02d", i)
		w := f.request(id, "p", "r", "app", i, "FINALIZED")
		f.job(2*i, id, w, "CONTAINER")
		f.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
			values ($1, $2, 2, 'job', 'PREPARER', $3, 1, 'sha', 'FOLD', $4)`, 2*i+1, 2*i, w, at(0))
		mb := 1000
		if i <= 6 {
			mb = 6000
		}
		for k, s := range []struct{ job, mb int }{{2 * i, mb}, {2 * i, 500}, {2*i + 1, 9000}} {
			run := int64(10*i + k)
			f.step(stepRow{id: run, request: id, worktree: w, pos: k, name: "test", state: "SUCCEEDED", memory: s.mb})
			f.exec(`update release_step_run set job_id = $2 where id = $1`, run, s.job)
		}
	}
	// One that still runs says nothing yet.
	w := f.request("open", "p", "r", "app", 99, "FOLDED")
	f.job(99, "open", w, "CONTAINER")
	f.step(stepRow{id: 999, request: "open", worktree: w, name: "test", state: "RUNNING", memory: 60000})
	f.exec(`update release_step_run set job_id = 99 where id = 999`)

	control, now := &fakeControl{freeMB: map[string]int64{"t1": 24000}}, at(0)
	placed := room.Placed{Listed: map[string]bool{"t1": true}, HeldMB: map[string][]int{"t1": {6000, 0}}}
	r := &queue.Reader{DB: f.pool, Now: func() time.Time { return now },
		Nodes: &fakeNodes{got: []system.Node{{ID: "t1", Name: "laptop"}}},
		Containers: &room.Containers{API: control, Service: subject,
			Placed: func(context.Context) (room.Placed, error) { return placed, nil }}}
	// 24000 MB less 6000 for the one that holds nothing yet, by 6000 a request.
	v, err := r.ReadNodes(ctx)
	if got, want := nodesInShort(v), "0/6000/2048; laptop NODES_CONTROL 2/5 +2 f18000 w0"; err != nil || got != want {
		t.Errorf("%s, %v; want %s", got, err, want)
	}

	// An image built in the container counts, though no step names its memory.
	f.exec(`update release_step_run set memory_mb = 1000 where memory_mb = 6000`)
	for i := 1; i <= 6; i++ {
		f.exec(`insert into release_image_build (owner_ref, request_id, version, generation, name, state, created_at, updated_at)
			values ($1::text, $1::text, 'v', 1, 'image', 'BUILT', $2, $2)`, fmt.Sprintf("r%02d", i), at(0))
	}
	now = now.Add(11 * time.Minute)
	v, err = r.ReadNodes(ctx)
	if got, want := nodesInShort(v), "0/4000/2048; laptop NODES_CONTROL 2/7 +2 f20000 w0"; err != nil || got != want {
		t.Errorf("%s, %v; want %s", got, err, want)
	}

	// Off the list: nodes-control is not asked, and its requests still count.
	placed.Listed, now, control.reads = nil, now.Add(time.Minute), 0
	v, err = r.ReadNodes(ctx)
	if got, want := nodesInShort(v), "0/4000/2048; laptop NODES_CONTROL 2/0 +0 f0 w0"; err != nil || got != want || control.reads != 0 {
		t.Errorf("%s, %v, %d reads; want %s", got, err, control.reads, want)
	}
}

func subject(context.Context) (string, error) { return "dev-qits-release", nil }
