package nodehome_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	systemleases "qits.wohlben.eu/qits-system-golib/leases"
)

// The most important rule: with an empty list every call reaches qits-system as it came, its
// answers come back as they are, and nobody else is asked anything.
func TestAnEmptyListChangesNothing(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.first.online = map[string]time.Time{n1: {}}
	sys, cs := e.System(), e.Containers()
	s := spec("rel-a", 1)
	for _, c := range []struct {
		want string
		call func() (any, error)
		got  any
	}{
		{"hold rel-a on \"\" false [kvm]", func() (any, error) { return sys.HoldVolume(ctx, "rel-a", []string{"kvm"}) }, system.Volume{WorkKey: "rel-a", VolumeName: "qits_release_rel-a"}},
		{"hold rel-a on \"" + n2 + "\" true []", func() (any, error) { return sys.HoldVolumeOn(ctx, "rel-a", n2, true, nil) }, system.Volume{WorkKey: "rel-a", TargetID: n2, VolumeName: "qits_release_rel-a"}},
		{"room false", func() (any, error) { return sys.Room(ctx, false) }, e.first.rooms},
		{"room true", func() (any, error) { return sys.Room(ctx, true) }, e.first.rooms},
		{"release rel-a", func() (any, error) { return nil, sys.ReleaseVolume(ctx, "rel-a") }, nil},
		{fmt.Sprintf("start %+v", s), func() (any, error) { return cs.Start(ctx, s) }, target.Container{ID: "lease"}},
		{"get lease", func() (any, error) { return cs.Get(ctx, "lease") }, target.Container{ID: "lease"}},
		{"resize lease 6000", func() (any, error) { return cs.Resize(ctx, "lease", 6000) }, target.Container{ID: "lease", RequestedMB: 6000}},
		{"rerank lease 3", func() (any, error) { return cs.Rerank(ctx, "lease", 3) }, true},
		{"end lease why", func() (any, error) { return nil, cs.End(ctx, "lease", "why") }, nil},
		{"preparer " + n1, func() (any, error) { return cs.Preparer(ctx, n1) }, target.Container{ID: "lease-preparer", TargetID: n1, State: target.Running}},
		{"preparer " + n1, func() (any, error) { return cs.PreparerOf(ctx, n1, "rel-a") }, target.Container{ID: "lease-preparer", TargetID: n1, State: target.Running}},
		{"preparers", func() (any, error) { return cs.Preparers(ctx) }, []target.Container{{ID: "lease-preparer", TargetID: n1, State: target.Running}}},
		{"sync true", func() (any, error) { return nil, cs.SyncPreparer(ctx, true) }, nil},
		{"sync false", func() (any, error) { return nil, cs.SyncPreparer(ctx, false) }, nil},
		{"pending", func() (any, error) { return cs.PreparerPendingUpdate(), nil }, true},
		{"env map[A:b]", func() (any, error) { cs.SetPreparerEnv(map[string]string{"A": "b"}); return nil, nil }, nil},
		{"record", func() (any, error) { cs.RecordPreparer(nil); return nil, nil }, nil},
		{"online", func() (any, error) { return cs.Online(ctx) }, e.first.online},
		{"begin lease b i", func() (any, error) { a, _, err := cs.BeginImageBuild(ctx, "lease", "b", "i"); return a, err }, "tcp://shared"},
		{"end build lease b", func() (any, error) { return nil, cs.EndImageBuild(ctx, "lease", "b") }, nil},
		{"uses", func() (any, error) { return e.Reads().Uses(ctx) }, []system.Use{{ID: "lease"}}},
		{"preparer leases", func() (any, error) { return e.Reads().Preparers(ctx) }, []system.Preparer{{LeaseID: "lease-preparer"}}},
	} {
		got, err := c.call()
		if said := e.first.take(); err != nil || len(said) != 1 || said[0] != c.want || !reflect.DeepEqual(got, c.got) {
			t.Errorf("%s: qits-system heard %q and answered %+v, %v; want %+v", c.want, said, got, err, c.got)
		}
	}
	e.first.refuse[""] = system.ErrTargetsBusy
	if _, err := sys.HoldVolume(ctx, "rel-b", nil); err != system.ErrTargetsBusy {
		t.Errorf("a refusal: %v", err)
	}
	e.look()
	if p, err := e.Placed(ctx); err != nil || len(p.Listed)+len(p.HeldMB) != 0 {
		t.Errorf("placed: %+v, %v", p, err)
	}
	if calls := e.api.Calls(); len(calls) != 0 || e.files.Synced() != 0 {
		t.Errorf("nodes-control was asked %q, the files %d times", calls, e.files.Synced())
	}
	if err := e.nothingLeft(); err != nil {
		t.Error(err)
	}
}

func TestSetList(t *testing.T) {
	e, ctx := setup(t), t.Context()
	bad := func(names ...string) string {
		_, err := e.SetList(ctx, names, "somebody")
		b, _ := errors.AsType[*nodehome.BadListError](err)
		if b == nil {
			t.Fatalf("%q: %v", names, err)
		}
		return b.Why
	}
	if why := bad("ws-proof", "nowhere"); !strings.Contains(why, `"nowhere"`) {
		t.Error(why)
	}
	if why := bad("ws-proof", "ws-proof"); !strings.Contains(why, "twice") {
		t.Error(why)
	}
	e.list("ws-proof", "laptop")
	was, _ := e.List(ctx)
	e.pass(time.Hour)
	e.list("workstation", "ws-proof")
	is, _ := e.List(ctx)
	if len(is) != 2 || is[0].NodeID != n2 || is[1].NodeID != n1 || !is[1].AddedAt.Equal(was[0].AddedAt) || is[1].AddedBy != "somebody" {
		t.Errorf("%+v", is)
	}
	// A version that cannot make a request's container never gets a node; it can empty the list.
	e.Files = nil
	if why := bad("ws-proof"); !strings.Contains(why, "cannot run a request") {
		t.Error(why)
	}
	if rows, err := e.SetList(ctx, nil, "somebody"); err != nil || len(rows) != 0 {
		t.Errorf("emptied: %v, %v", rows, err)
	}
}

// Each request keeps the home that it began with (criterion 9): on a node that comes on
// the list its lease stays, and on one that leaves the list its container does. New ones go
// by the list.
func TestARequestKeepsItsHome(t *testing.T) {
	e, ctx := setup(t), t.Context()
	// One that has its volume at qits-system already.
	tx, err := e.pool.Begin(ctx)
	e.ok(err)
	for _, sql := range []string{"set local session_replication_role = replica",
		`insert into release_volume (request_id, work_key, state, target_id, volume_name, due_at, created_at, updated_at)
		values ('r', 'rel-old', 'HELD', '` + n1 + `', 'qits_release_rel-old', now(), now(), now())`} {
		_, err := tx.Exec(ctx, sql)
		e.ok(err)
	}
	e.ok(tx.Commit(ctx))
	e.list("ws-proof")
	e.first.take()
	if v := e.hold("rel-old"); v.VolumeName != "qits_release_rel-old" {
		t.Errorf("the old request: %+v", v)
	}
	if c := e.start("rel-old", 1); c.ID != "lease" {
		t.Errorf("its container: %+v", c)
	}

	id := e.request("rel-new")
	if v := e.hold("rel-new"); v.TargetID != n1 || v.VolumeName != "/srv/qits/releases/rel-new" {
		t.Errorf("a new one: %+v", v)
	}
	e.list()
	e.first.take()
	if v := e.hold("rel-new"); v.TargetID != n1 || v.VolumeName != "/srv/qits/releases/rel-new" {
		t.Errorf("once its node is off the list: %+v", v)
	}
	if c := e.start("rel-new", 1); c.ID != id || c.State != target.Running {
		t.Errorf("its container: %+v", c)
	}
	if c := e.resize(id, 6000); c.GrantedMB != 6000 {
		t.Errorf("its memory: %+v", c)
	}
	// A second container of the same request, at the next step after a gate, too.
	e.ok(e.Containers().End(ctx, id, "a gate"))
	if c := e.start("rel-new", 2); c.State != target.Running || c.ID == id {
		t.Errorf("its second container: %+v", c)
	}
	if said := e.first.take(); slices.ContainsFunc(said, func(s string) bool { return strings.HasPrefix(s, "start") || strings.HasPrefix(s, "hold") }) {
		t.Errorf("qits-system heard %q", said)
	}
	if v := e.hold("rel-newer"); v.VolumeName != "qits_release_rel-newer" {
		t.Errorf("a new one after that: %+v", v)
	}
	// At its end everything of it goes.
	e.ok(e.System().ReleaseVolume(ctx, "rel-new"))
	e.look()
	e.look()
	if err := e.nothingLeft(); err != nil {
		t.Error(err)
	}
}

// Where a new request goes (criterion 4): by the free memory of both homes, never to a node that
// is overloaded, does not have what it requires, or is closed in either home.
func TestPlacement(t *testing.T) {
	kvm := []string{"kvm"}
	for _, c := range []struct {
		name     string
		change   func(e *env)
		requires []string
		want     string
		err      error
	}{
		{"the most free memory", func(e *env) {}, nil, n1, nil},
		{"a listed one with less than a lease's node", func(e *env) { e.api.Node(n1, "", 9000); e.api.Node(n2, "", 9000) }, nil, n3, nil},
		{"busy CPUs", func(e *env) { e.busy(n1, 90) }, nil, n2, nil},
		{"just not busy", func(e *env) { e.busy(n1, 89) }, nil, n1, nil},
		{"every node busy or full", func(e *env) { e.busy(n1, 95); e.busy(n2, 95); e.first.rooms[2].RequestsFree = 0 }, nil, "", system.ErrTargetsBusy},
		{"it needs kvm", func(e *env) { e.api.KVM(n2) }, kvm, n2, nil},
		{"nobody has kvm", func(e *env) {}, kvm, "", system.ErrCapabilityUnavailable},
		{"the one with kvm is busy", func(e *env) { e.api.KVM(n2); e.busy(n2, 95) }, kvm, "", system.ErrTargetsBusy},
		{"a maintenance at nodes-control", func(e *env) { e.api.Maintain(n1, &nodescontrol.Maintenance{}) }, nil, n2, nil},
		{"a maintenance in qits-system", func(e *env) { e.first.targets[0].Maintenance = &systemleases.TargetMaintenance{Active: true} }, nil, n2, nil},
		{"quarantined", func(e *env) { e.first.targets[0].Quarantined = true }, nil, n2, nil},
		{"its runner is away", func(e *env) { e.first.targets[0].Connected = false }, nil, n1, nil},
		{"the node is away", func(e *env) { e.api.Away(n1, true) }, nil, n2, nil},
		{"the lease's node is taken meanwhile", func(e *env) {
			e.busy(n1, 95)
			e.busy(n2, 95)
			e.first.refuse[n3] = system.Refusal("hold", 409, system.CodeTargetUnavailable)
		}, nil, "", system.ErrTargetsBusy},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			e.list("ws-proof", "workstation")
			c.change(e)
			v, err := e.System().HoldVolume(t.Context(), "rel-a", c.requires)
			if !errors.Is(err, c.err) || err == nil && v.TargetID != c.want {
				t.Errorf("%+v, %v; want %s, %v", v, err, c.want, c.err)
			}
		})
	}
	// A window of either home is said with its end, so a request there may move off (moves.go).
	for _, close := range []func(e *env, until time.Time){
		func(e *env, until time.Time) { e.api.Maintain(n1, &nodescontrol.Maintenance{Until: &until}) },
		func(e *env, until time.Time) {
			e.first.targets[0].Maintenance = &systemleases.TargetMaintenance{Active: true, Until: &until}
		},
	} {
		e := setup(t)
		e.list("ws-proof")
		close(e, e.now().Add(time.Hour))
		rooms, err := e.System().Room(t.Context(), false)
		e.ok(err)
		if r := rooms[0]; r.TargetID != n1 || !r.Held || r.Away == "" || r.MaintenanceUntil == nil || !r.MaintenanceUntil.Equal(e.now().Add(time.Hour)) {
			t.Errorf("%+v", r)
		}
	}
	// By name: a person's move goes to a full node too, and never to one that is closed.
	e := setup(t)
	e.list("ws-proof")
	e.busy(n1, 95)
	hold := func(force bool, requires []string) error {
		_, err := e.System().HoldVolumeOn(t.Context(), "rel-b", n1, force, requires)
		return err
	}
	if err := hold(false, nil); !system.Unavailable(err) {
		t.Errorf("a busy node by name: %v", err)
	}
	if err := hold(true, kvm); !errors.Is(err, system.ErrCapabilityUnavailable) {
		t.Errorf("without kvm: %v", err)
	}
	e.api.Maintain(n1, &nodescontrol.Maintenance{})
	if err := hold(true, nil); !system.Unavailable(err) {
		t.Errorf("a node in maintenance by a person: %v", err)
	}
	e.api.Maintain(n1, nil)
	if err := hold(true, nil); err != nil {
		t.Errorf("a busy node by a person: %v", err)
	}
}

// Only a few begin at once, also when two processes place them together.
func TestFewBeginAtOnce(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	for i := range e.first.rooms {
		e.first.rooms[i].RequestsFree = 0
	}
	other := e.process()
	var wg sync.WaitGroup
	var mu sync.Mutex
	placed := 0
	for i := range 8 {
		s := e.Service
		if i%2 == 1 {
			s = other
		}
		wg.Go(func() {
			_, err := s.System().HoldVolume(t.Context(), fmt.Sprintf("rel-%d", i), nil)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				placed++
			} else if !errors.Is(err, system.ErrTargetsBusy) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if placed == 0 || placed > 2 {
		t.Errorf("%d began at once, want at most 2", placed)
	}
	for i := range 8 {
		_, _ = e.System().HoldVolume(t.Context(), fmt.Sprintf("rel-more-%d", i), nil)
	}
	p, err := e.Placed(t.Context())
	e.ok(err)
	if len(p.HeldMB[n1]) != 2 {
		t.Errorf("%d have a place, want 2", len(p.HeldMB[n1]))
	}
	e.pass(3 * time.Minute)
	if _, err := e.System().HoldVolume(t.Context(), "rel-later", nil); err != nil {
		t.Errorf("later: %v", err)
	}
}

// A wave begins two by two, each pair as soon as the load of the node shows the builds of the one
// before: at most one report of the agent later than that takes. Once it is busy, nobody else begins.
func TestAWaveBeginsAsFastAsTheLoadIsKnown(t *testing.T) {
	e := setup(t)
	e.api.Node(n1, "", 200000)
	e.list("ws-proof")
	for i := range e.first.rooms {
		e.first.rooms[i].RequestsFree = 0
	}
	placed, unseen, began := 0, 0, e.now()
	var at []time.Time
	for e.now().Sub(began) < time.Hour && placed < 36 {
		for {
			if _, err := e.System().HoldVolume(t.Context(), fmt.Sprintf("rel-%d", placed), nil); err != nil {
				break
			}
			placed++
			at = append(at, e.now())
		}
		n := 0
		for _, b := range at {
			if e.now().Sub(b) < 90*time.Second {
				n++
			}
		}
		unseen = max(unseen, n)
		// The pass of the steps.
		e.pass(10 * time.Second)
	}
	took := at[len(at)-1].Sub(began)
	t.Logf("36 requests began within %s", took)
	if placed != 36 || took > 40*time.Minute || unseen > 2 {
		t.Errorf("%d began within %s, up to %d within 90 seconds", placed, took, unseen)
	}
	e.pass(3 * time.Minute)
	e.busy(n1, 90)
	if _, err := e.System().HoldVolume(t.Context(), "rel-more", nil); !errors.Is(err, system.ErrTargetsBusy) {
		t.Errorf("on a busy node: %v", err)
	}
}

// The morning of 2026-12-30: requests that begin within a minute go to all three nodes by their
// size, and those for which none is left wait and say what each node has to do. No request is
// refused for the work of others while none of its own is there.
func TestRequestsThatBeginTogetherAreSpread(t *testing.T) {
	e := setup(t)
	for id, cpus := range map[string]int{n1: 12, n2: 24, n3: 12} {
		e.api.Node(id, map[string]string{n1: "ws-proof", n2: "workstation", n3: "laptop"}[id], 45000)
		e.api.CPUs(id, cpus)
		e.api.Busy(id, 3)
	}
	e.list("ws-proof", "workstation", "laptop")
	on := map[string]int{}
	var refused error
	var containers []string
	for i := range 7 {
		if v, err := e.System().HoldVolume(t.Context(), fmt.Sprintf("rel-%d", i), nil); err != nil {
			refused = err
		} else {
			on[v.TargetID]++
			c := e.start(v.WorkKey, 1)
			e.resize(c.ID, 4000)
			containers = append(containers, c.ID)
		}
		e.pass(8 * time.Second)
	}
	if on[n2] != 2 || on[n1] != 1 || on[n3] != 1 {
		t.Errorf("they went to %v", on)
	}
	busy, _ := errors.AsType[*system.Busy](refused)
	if !errors.Is(refused, system.ErrTargetsBusy) || busy == nil {
		t.Fatalf("the others: %v", refused)
	}
	for _, name := range []string{"ws-proof", "workstation", "laptop"} {
		if !strings.Contains(busy.Nodes, name+": It is busy: ") {
			t.Errorf("nothing of %s in %q", name, busy.Nodes)
		}
	}

	// Their builds show, and work waits everywhere: nobody else begins, and all keep their place.
	e.pass(3 * time.Minute)
	for _, id := range []string{n1, n2, n3} {
		e.api.Waits(id, 43, 33)
	}
	_, err := e.System().HoldVolume(t.Context(), "rel-later", nil)
	if busy, _ := errors.AsType[*system.Busy](err); busy == nil || !strings.Contains(busy.Nodes, "workstation: It is busy: its work waits for a CPU 43 % of the time, its work waits for the disk 33 % of the time.") {
		t.Errorf("a later one: %v", err)
	}
	p, err := e.Placed(t.Context())
	e.ok(err)
	if len(p.HeldMB[n1]) != 1 || len(p.HeldMB[n2]) != 2 || len(p.HeldMB[n3]) != 1 {
		t.Errorf("they lost their place: %v", p.HeldMB)
	}
	// They do nothing any more, and others keep the nodes as busy: the next one begins at once.
	for _, id := range containers {
		e.resize(id, 0)
	}
	e.hold("rel-later")
}

// One placement reads the rooms once.
func TestAPlacementReadsTheRoomsOnce(t *testing.T) {
	e := setup(t)
	e.list("ws-proof", "workstation")
	e.hold("rel-a")
	if r, a, n := e.api.Count("resources"), e.api.Count("allotments"), e.api.Count("nodes"); r != 1 || a != 1 || n != 2 {
		// The list was set with one reading of the nodes.
		t.Errorf("%d resources, %d allotments, %d nodes", r, a, n)
	}
}

// What a container is asked for with: as much memory as its largest
// tmpfs, a job, the login for the pull; and what is secret is not in the database.
func TestTheRequest(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	e.Login = func(_ context.Context, id string) (*nodescontrol.RegistryLogin, error) {
		return &nodescontrol.RegistryLogin{Username: "token", Password: "s3cret login"}, nil
	}
	prepared := 0
	e.files.Before = func(call string) error {
		if call == "prepare" {
			prepared++
		}
		return nil
	}
	id := e.request("rel-a")
	if prepared != 1 {
		t.Errorf("its directory was made %d times", prepared)
	}
	r := e.api.Request(id)
	if r.Node != n1 || r.MemoryMB != 2048 || !r.Job || r.Secrets["TOKEN"] != "s3cret of rel-a" {
		t.Errorf("%+v", r)
	}
	var stored string
	e.ok(e.pool.QueryRow(t.Context(), "select request::text from release_node_container").Scan(&stored))
	if strings.Contains(stored, "s3cret") || !strings.Contains(stored, "tools@sha256:1") {
		t.Errorf("stored: %s", stored)
	}
	// While it is pulled the step says so.
	e.api.Hold = true
	e.hold("rel-b")
	if c := e.start("rel-b", 1); c.State != target.Starting || !strings.HasPrefix(c.Detail, "pulling tools@sha256:1 since 2026-12-29T12:03:00Z") {
		t.Errorf("pulled: %+v", c)
	}
	// What the files are not ready for waits, with the reason.
	e.files.PrepareWaits = "its directory is being made"
	e.hold("rel-c")
	if _, err := e.Containers().Start(t.Context(), spec("rel-c", 1)); waits(err) != "its directory is being made" {
		t.Errorf("no directory: %v", err)
	}
}

// drive takes a request through everything that is asked of nodes-control and of the files,
// asking again until it is done, as internal/checkout does.
func (e *env) drive(ctx context.Context, key string) error {
	step := 0
	until := func(what string, f func() (bool, error)) error {
		if step++; step <= e.done {
			// The process before this one wrote down that it had this.
			return nil
		}
		var last error
		for range 60 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			done, err := f()
			if done && err == nil {
				e.done = step
				return nil
			}
			last = err
			e.pass(5 * time.Second)
			if err := e.Pass(ctx); err != nil {
				last = err
			}
		}
		return fmt.Errorf("%s never came: %v", what, last)
	}
	var c target.Container
	start := func() (err error) {
		c, err = e.Containers().Start(ctx, spec(key, 1))
		return err
	}
	if err := until("its place", func() (bool, error) { _, err := e.System().HoldVolume(ctx, key, nil); return true, err }); err != nil {
		return err
	}
	if err := until("its container", func() (bool, error) { err := start(); return c.State == target.Running, err }); err != nil {
		return err
	}
	for _, mb := range []int{6000, 1024, 8000, 0} {
		if err := until(fmt.Sprint(mb, " MB"), func() (bool, error) {
			if err := start(); err != nil {
				return false, err
			}
			if c.RequestedMB != mb {
				var err error
				if c, err = e.Containers().Resize(ctx, c.ID, mb); err != nil {
					return false, err
				}
			}
			return c.State == target.Running && c.GrantedMB >= mb && e.api.MemoryMB(c.ID) == max(mb, 128), nil
		}); err != nil {
			return err
		}
	}
	if err := until("only one container", func() (bool, error) {
		if err := start(); err != nil {
			return false, err
		}
		if live := e.api.Live(); len(live) != 1 || live[0] != c.ID || e.api.Generation(c.ID) != 1 {
			return false, fmt.Errorf("the containers %q of generation %d, want the first of %s alone", live, e.api.Generation(c.ID), c.ID)
		}
		return true, nil
	}); err != nil {
		return err
	}
	if err := until("its end", func() (bool, error) {
		if c.ID == "" {
			if err := start(); err != nil {
				return false, err
			}
		}
		return true, e.Containers().End(ctx, c.ID, "done")
	}); err != nil {
		return err
	}
	if err := until("the end of its place", func() (bool, error) { return true, e.System().ReleaseVolume(ctx, key) }); err != nil {
		return err
	}
	return until("an empty home", func() (bool, error) { err := e.nothingLeft(); return err == nil, err })
}

// A process may end before and after each call that it makes, and the next one finds what it
// left: one container, of one generation, and nothing at the end. Of a process that ended
// nothing more comes: no call, and no write to the database.
func TestACrashBetweenEveryTwoSteps(t *testing.T) { each(t, true) }

// So is an answer that does not come, and a call that does not arrive.
func TestEveryAnswerLostOnce(t *testing.T) { each(t, false) }

func each(t *testing.T, crash bool) {
	total := 0
	for _, after := range []bool{false, true} {
		for at, hit := 0, "-"; hit != ""; at++ {
			// A run that failed may not say that there is no such call: without a database this never ended.
			if !t.Run(fmt.Sprintf("call %d, after it %v", at, after), func(t *testing.T) { hit = fault(t, at, after, crash) }) {
				return
			}
			total++
		}
	}
	if total < 30 {
		t.Errorf("only %d faults", total)
	}
}

// fault drives a request while call number at is lost, and says which one it was.
func fault(t *testing.T, at int, after, crash bool) (hit string) {
	e := setup(t)
	e.list("ws-proof")
	for i := range e.first.rooms {
		// Else it goes there while nodes-control does not answer.
		e.first.rooms[i].RequestsFree = 0
	}
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	var mu sync.Mutex
	seen := 0
	f := func(call string) error {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seen++
		if seen-1 != at {
			return nil
		}
		hit = call
		if crash {
			kill()
		}
		return nodehometest.ErrLost
	}
	if after {
		e.api.After = func(call, _ string) error { return f(call) }
	} else {
		e.api.Before = func(call, _ string) error { return f(call) }
		e.files.Before = f
	}
	err := e.drive(ctx, "rel-a")
	if crash && errors.Is(err, context.Canceled) {
		e.api.Before, e.api.After, e.files.Before = nil, nil, nil
		e.Service = e.process()
		err = e.drive(t.Context(), "rel-a")
	}
	if err != nil {
		t.Errorf("%s: %v", hit, err)
	}
	return hit
}

// The token of a login that nodes-control did not take is deleted, and never one that it may use.
func TestALoginThatIsNotTakenIsDeleted(t *testing.T) {
	e := small(t, 10000)
	made, dropped := 0, []string{}
	e.Login = func(context.Context, string) (*nodescontrol.RegistryLogin, error) {
		made++
		return &nodescontrol.RegistryLogin{Username: "token", Password: "p", TokenID: fmt.Sprint("t", made)}, nil
	}
	e.DropLogin = func(_ context.Context, id string) { dropped = append(dropped, id) }
	a := e.request("rel-a")
	e.resize(a, 9000)
	e.force("rel-b")
	for range 3 {
		e.start("rel-b", 1)
		e.pass(3 * time.Minute)
	}
	e.resize(a, 0)
	e.pass(time.Minute)
	e.look()
	if c := e.start("rel-b", 1); c.State != target.Running {
		t.Fatalf("%+v", c)
	}
	if made != 5 || !slices.Equal(dropped, []string{"t2", "t3", "t4"}) {
		t.Errorf("of %d were deleted: %q", made, dropped)
	}
}

// A process whose answer comes late, after another one took the container and its step got its
// memory, changes nothing: neither when it was taken, nor when it was refused.
func TestALateSecondProcess(t *testing.T) {
	for _, refused := range []bool{false, true} {
		e := setup(t)
		e.list("ws-proof")
		e.hold("rel-a")
		other, first := e.process(), true
		meanwhile := func(call, _ string) error {
			if call != "put" || !first {
				return nil
			}
			first = false
			c, err := other.Containers().Start(t.Context(), spec("rel-a", 1))
			e.ok(err)
			if c, err = other.Containers().Resize(t.Context(), c.ID, 6000); err != nil || !has(c) {
				t.Errorf("the other process: %+v, %v", c, err)
			}
			if refused {
				return &nodescontrol.Problem{Status: 409, Code: nodescontrol.CodeInvalidRequest, Message: "from before"}
			}
			return nil
		}
		if refused {
			e.api.Before = meanwhile
		} else {
			e.api.After = meanwhile
		}
		c := e.start("rel-a", 1)
		e.look()
		if got := e.get(c.ID); !has(got) || got.GrantedMB != 6000 || e.api.MemoryMB(c.ID) != 6000 || len(e.api.Live()) != 1 {
			t.Errorf("refused %v: %+v with %d MB", refused, got, e.api.MemoryMB(c.ID))
		}
	}
}

// Two processes at once, as during a deploy: one container, one generation, no refusal.
func TestTwoProcessesAtOnce(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	e.hold("rel-a")
	other := e.process()
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		s := e.Service
		if i%2 == 1 {
			s = other
		}
		wg.Go(func() {
			c, err := s.Containers().Start(t.Context(), spec("rel-a", 1))
			if err != nil {
				t.Error(err)
			}
			ids[i] = c.ID
			if _, err := s.Containers().Resize(t.Context(), c.ID, 3000); err != nil {
				t.Error(err)
			}
			if err := s.Pass(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	slices.Sort(ids)
	if len(slices.Compact(ids)) != 1 || len(e.api.Live()) != 1 || e.api.Generation(ids[0]) != 1 {
		t.Fatalf("%q, %q", ids, e.api.Live())
	}
	e.look()
	if c := e.get(ids[0]); c.GrantedMB != 3000 {
		t.Errorf("%+v", c)
	}
}

// The runner's image builder takes the build of a request only on a node of qits-system.
func TestNoRunnerBuildsForARequestAtNodesControl(t *testing.T) {
	e := setup(t)
	if l, err := e.System().StartStep(t.Context(), system.StepLease{WorkKey: "rel-x"}); err != nil || l.ID != "lease" {
		t.Errorf("a request of qits-system: %+v %v", l, err)
	}
	e.list("ws-proof")
	e.hold("rel-a")
	e.first.take()
	_, err := e.System().StartStep(t.Context(), system.StepLease{WorkKey: "rel-a"})
	if said := e.first.take(); !system.Permanent(err) || !strings.Contains(err.Error(), "on ws-proof") || !strings.Contains(err.Error(), "there is no runner's builder there") || len(said) != 0 {
		t.Errorf("%v; qits-system heard %q", err, said)
	}
}
