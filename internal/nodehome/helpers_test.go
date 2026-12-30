package nodehome_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	n1 = "0a1b2c3d-0000-4000-8000-000000000001"
	n2 = "0a1b2c3d-0000-4000-8000-000000000002"
	n3 = "0a1b2c3d-0000-4000-8000-000000000003"
)

// first is the first home, qits-system: it takes everything and writes down what it was asked.
type first struct {
	system.System
	mu      sync.Mutex
	calls   []string
	targets []system.ReleaseTarget
	rooms   []system.Room
	refuse  map[string]error
	// down is why qits-system answers nothing.
	down   error
	online map[string]time.Time
}

func (f *first) said(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *first) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *first) HoldVolumeOn(_ context.Context, key, node string, force bool, requires []string) (system.Volume, error) {
	f.said("hold %s on %q %v %v", key, node, force, requires)
	return system.Volume{WorkKey: key, TargetID: node, VolumeName: "qits_release_" + key}, f.refuse[node]
}

func (f *first) Room(_ context.Context, image bool) ([]system.Room, error) {
	f.said("room %v", image)
	return slices.Clone(f.rooms), f.down
}

func (f *first) ReleaseVolume(_ context.Context, key string) error {
	f.said("release %s", key)
	return f.down
}

func (f *first) ReleaseTargets(context.Context) ([]system.ReleaseTarget, error) {
	f.said("targets")
	return slices.Clone(f.targets), f.down
}

func (f *first) Uses(context.Context) ([]system.Use, error) {
	f.said("uses")
	return []system.Use{{ID: "lease"}}, f.down
}

func (f *first) Preparers(context.Context) ([]system.Preparer, error) {
	f.said("preparer leases")
	return []system.Preparer{{LeaseID: "lease-preparer"}}, f.down
}

func (f *first) TargetNames(context.Context) (map[string]string, error) {
	f.said("names")
	return map[string]string{n1: "ws-proof", n3: "laptop"}, f.down
}

// leases is the container part of the first home.
type leases struct{ f *first }

func (l leases) Preparer(_ context.Context, node string) (target.Container, error) {
	l.f.said("preparer %s", node)
	return target.Container{ID: "lease-preparer", TargetID: node, State: target.Running}, nil
}

func (l leases) Preparers(context.Context) ([]target.Container, error) {
	l.f.said("preparers")
	return []target.Container{{ID: "lease-preparer", TargetID: n1, State: target.Running}}, l.f.down
}

func (l leases) Start(_ context.Context, s target.Spec) (target.Container, error) {
	l.f.said("start %+v", s)
	return target.Container{ID: "lease"}, nil
}

func (l leases) Get(_ context.Context, id string) (target.Container, error) {
	l.f.said("get %s", id)
	return target.Container{ID: id}, nil
}

func (l leases) Resize(_ context.Context, id string, mb int) (target.Container, error) {
	l.f.said("resize %s %d", id, mb)
	return target.Container{ID: id, RequestedMB: mb}, nil
}

func (l leases) End(_ context.Context, id, why string) error {
	l.f.said("end %s %s", id, why)
	return nil
}

func (l leases) Rerank(_ context.Context, id string, p int) (bool, error) {
	l.f.said("rerank %s %d", id, p)
	return true, nil
}

func (l leases) SyncPreparer(_ context.Context, busy bool) error {
	l.f.said("sync %v", busy)
	return nil
}
func (l leases) PreparerPendingUpdate() bool          { l.f.said("pending"); return true }
func (l leases) SetPreparerEnv(env map[string]string) { l.f.said("env %v", env) }
func (l leases) RecordPreparer(target.PreparerRecord) { l.f.said("record") }
func (l leases) Online(context.Context) (map[string]time.Time, error) {
	l.f.said("online")
	out := map[string]time.Time{}
	for id, at := range l.f.online {
		out[id] = at
	}
	return out, l.f.down
}

func (l leases) BeginImageBuild(_ context.Context, id, build, image string) (string, string, error) {
	l.f.said("begin %s %s %s", id, build, image)
	return "tcp://shared", "", nil
}

func (l leases) EndImageBuild(_ context.Context, id, build string) error {
	l.f.said("end build %s %s", id, build)
	return nil
}

type env struct {
	t     *testing.T
	pool  *db.Pool
	api   *nodehometest.NodesControl
	files *nodehometest.Files
	first *first
	mu    sync.Mutex
	at    time.Time
	conn  map[string]bool
	// done is how far drive came.
	done int
	*nodehome.Service
}

func (e *env) now() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.at }
func (e *env) pass(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.at = e.at.Add(d)
}

// setup is three nodes of 20000 MB, none listed.
func setup(t *testing.T) *env {
	e := &env{t: t, pool: testkit.Database(t), api: nodehometest.New(), files: &nodehometest.Files{}, first: &first{refuse: map[string]error{}},
		at: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), conn: map[string]bool{}}
	e.api.Now = e.now
	for i, n := range []struct{ id, name string }{{n1, "ws-proof"}, {n2, "workstation"}, {n3, "laptop"}} {
		e.api.Node(n.id, n.name, 20000-i)
		e.first.targets = append(e.first.targets, system.ReleaseTarget{ID: n.id, Name: n.name, Connected: true, AtOnce: 4, Free: 4})
		e.first.rooms = append(e.first.rooms, system.Room{TargetID: n.id, Name: n.name, FreeMB: 10000 - i, RequestsFree: 4, RequestsAtOnce: 4, TotalMB: 12000})
	}
	e.Service = e.process()
	return e
}

// process is another process of the service on the same database.
func (e *env) process() *nodehome.Service {
	return &nodehome.Service{DB: e.pool, QitsSystem: e.first, Leases: leases{e.first}, API: e.api, Files: e.files,
		Subject:   func(context.Context) (string, error) { return nodehometest.Service, nil },
		TypicalMB: func(context.Context) (int, error) { return 4000, nil },
		Connected: func(id string) bool { return e.conn[id] },
		Logger:    slog.New(slog.DiscardHandler), Now: e.now}
}

func (e *env) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(e.t.Context(), sql, args...)
	e.ok(err)
}

// builder switches the image builder of ws-proof on; accepted once nodes-control has it.
func (e *env) builder(mb int, accepted bool) {
	e.t.Helper()
	if accepted {
		_, err := e.api.Put(e.t.Context(), "builder", nodescontrol.Request{Node: n1, MemoryMB: mb})
		e.ok(err)
	}
	e.exec(`insert into release_image_builder (node_id, node_name, enabled, memory_mb, changed_at, changed_by, container_id, request_hash)
		values ($1, 'ws-proof', true, $2, now(), 'somebody', 'builder', case when $3 then 'h' end)`, n1, mb, accepted)
}

func (e *env) list(names ...string) {
	e.t.Helper()
	_, err := e.SetList(e.t.Context(), names, "somebody")
	e.ok(err)
}

func (e *env) hold(key string) system.Volume {
	e.t.Helper()
	v, err := e.System().HoldVolume(e.t.Context(), key, nil)
	e.ok(err)
	return v
}

// busy is a node whose CPUs have that much to do, one request of this service among it.
func (e *env) busy(node string, percent float64) {
	e.t.Helper()
	_, err := e.System().HoldVolumeOn(e.t.Context(), "rel-at-work-"+node, node, true, nil)
	e.ok(err)
	e.api.Busy(node, percent)
}

// force gives a request a place on ws-proof, also when that is full.
func (e *env) force(key string) {
	e.t.Helper()
	_, err := e.System().HoldVolumeOn(e.t.Context(), key, n1, true, nil)
	e.ok(err)
}

func spec(key string, n int) target.Spec {
	return target.Spec{OwnerRef: fmt.Sprintf("%s-c%d", key, n), WorkKey: key, Image: "tools@sha256:1", User: "1001:1001",
		Env: map[string]string{"A": "b", "TOKEN": "s3cret of " + key}}
}

func (e *env) start(key string, n int) target.Container {
	e.t.Helper()
	c, err := e.Containers().Start(e.t.Context(), spec(key, n))
	e.ok(err)
	return c
}

func (e *env) get(id string) target.Container {
	e.t.Helper()
	c, err := e.Containers().Get(e.t.Context(), id)
	e.ok(err)
	return c
}

func (e *env) resize(id string, mb int) target.Container {
	e.t.Helper()
	c, err := e.Containers().Resize(e.t.Context(), id, mb)
	e.ok(err)
	return c
}

func (e *env) look() {
	e.t.Helper()
	e.ok(e.Pass(e.t.Context()))
}

// request is a request with a running container on ws-proof, also when that is full. They begin well
// apart, so that no limit on the beginning ones meets them.
func (e *env) request(key string) string {
	e.t.Helper()
	if _, err := e.System().HoldVolumeOn(e.t.Context(), key, n1, true, nil); err != nil {
		e.t.Fatal(err)
	}
	c := e.start(key, 1)
	if c.State != target.Running {
		e.t.Fatalf("%s: %+v", key, c)
	}
	e.pass(3 * time.Minute)
	return c.ID
}

// nothingLeft says what is left of the second home.
func (e *env) nothingLeft() error {
	var left []string
	for _, table := range []string{"release_node_volume", "release_node_container", "release_node_memory"} {
		var n int
		if err := e.pool.QueryRow(e.t.Context(), "select count(*) from "+table).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			left = append(left, fmt.Sprintf("%d rows in %s", n, table))
		}
	}
	if live := e.api.Live(); len(live) > 0 {
		left = append(left, fmt.Sprintf("the containers %q", live))
	}
	if dirs := e.files.Directories(); len(dirs) > 0 {
		left = append(left, fmt.Sprintf("the directories %q", dirs))
	}
	if len(left) > 0 {
		return fmt.Errorf("left: %v", left)
	}
	return nil
}

func waits(err error) string {
	w, _ := errors.AsType[*target.WaitsError](err)
	if w == nil {
		return ""
	}
	return w.Detail
}

func (f *first) StartStep(_ context.Context, l system.StepLease) (system.Lease, error) {
	f.said("step %s", l.WorkKey)
	return system.Lease{ID: "lease"}, nil
}
