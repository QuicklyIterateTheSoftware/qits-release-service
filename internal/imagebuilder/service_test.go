package imagebuilder_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	node  = "0a1b2c3d-0000-4000-8000-000000000001"
	other = "0a1b2c3d-0000-4000-8000-000000000002"
	disk  = int64(500 << 30)
)

var errLost = errors.New("the answer was lost")

// nodes is nodes-control as its contract has it: the same request again changes
// nothing, another one is a new generation, a given-up id never comes back.
type nodes struct {
	mu         sync.Mutex
	containers map[string]*nodescontrol.Container
	requests   map[string]string
	last       nodescontrol.Request
	givenUp    map[string]bool
	removed    []string // the containers whose store was removed
	calls      []string
	// refuse answers a call, by its name, instead of doing it; lose does it and loses the answer.
	refuse map[string]error
	lose   map[string]bool
	free   int64
	cache  string
	// before runs at the start of a call, by its name, without the lock.
	before map[string]func()
}

// answer is c as every call but Container answers it: without the inspect document
// (nodes-control's docs/openapi.yml: "Only in getContainer").
func answer(c *nodescontrol.Container) nodescontrol.Container {
	out := *c
	out.Inspect = nil
	return out
}

func newNodes() *nodes {
	return &nodes{containers: map[string]*nodescontrol.Container{}, requests: map[string]string{}, givenUp: map[string]bool{},
		before: map[string]func(){}, refuse: map[string]error{}, lose: map[string]bool{}, free: 100 << 30, cache: "http://172.21.0.1:47381"}
}

func (n *nodes) call(name string) (func(), error) {
	if f := n.before[name]; f != nil {
		f()
	}
	n.mu.Lock()
	n.calls = append(n.calls, name)
	if err := n.refuse[name]; err != nil {
		n.mu.Unlock()
		return nil, err
	}
	return n.mu.Unlock, nil
}

func (n *nodes) count(name string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, call := range n.calls {
		if call == name {
			c++
		}
	}
	return c
}

func problem(status int, code string) error {
	return &nodescontrol.Problem{Status: status, Code: code, Message: "as asked for by the test"}
}

func (n *nodes) Put(_ context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, error) {
	done, err := n.call("put")
	if err != nil {
		return nodescontrol.Container{}, err
	}
	defer done()
	if n.givenUp[id] {
		return nodescontrol.Container{}, problem(409, nodescontrol.CodeEnded)
	}
	n.last = r
	same := r
	same.RegistryLogin = nil
	raw, _ := json.Marshal(same)
	c := n.containers[id]
	if c == nil {
		c = &nodescontrol.Container{ID: id, Inspect: json.RawMessage(`{"Name":"/nodes-` + id + `"}`)}
		c.Node.ID = r.Node
		n.containers[id] = c
	}
	if n.requests[id] != string(raw) || c.State != nodescontrol.StateRunning && c.State != "pulling" {
		n.requests[id] = string(raw)
		c.Generation, c.State, c.Wanted, c.MemoryMB = c.Generation+1, "pulling", "running", r.MemoryMB
	}
	if n.lose["put"] {
		return nodescontrol.Container{}, errLost
	}
	return answer(c), nil
}

func (n *nodes) Container(_ context.Context, id string) (nodescontrol.Container, bool, error) {
	done, err := n.call("get")
	if err != nil {
		return nodescontrol.Container{}, false, err
	}
	defer done()
	c := n.containers[id]
	if c == nil {
		return nodescontrol.Container{}, false, nil
	}
	if c.State != nodescontrol.StateRunning {
		return answer(c), true, nil
	}
	return *c, true, nil
}

func (n *nodes) Start(_ context.Context, id string) (nodescontrol.Container, error) {
	done, err := n.call("start")
	if err != nil {
		return nodescontrol.Container{}, err
	}
	defer done()
	return answer(n.containers[id]), nil
}

func (n *nodes) SetMemory(_ context.Context, id string, mb int) (nodescontrol.Container, error) {
	done, err := n.call("memory")
	if err != nil {
		return nodescontrol.Container{}, err
	}
	defer done()
	n.containers[id].MemoryMB = mb
	return answer(n.containers[id]), nil
}

func (n *nodes) Stop(_ context.Context, id string) error {
	done, err := n.call("stop")
	if err != nil {
		return err
	}
	defer done()
	switch c := n.containers[id]; {
	case c == nil:
		return problem(404, nodescontrol.CodeUnknownContainer)
	case n.givenUp[id]:
		return problem(409, nodescontrol.CodeEnded)
	default:
		c.State, c.Wanted = "stopped", "stopped"
	}
	return nil
}

func (n *nodes) RemoveVolume(_ context.Context, id, name string) error {
	done, err := n.call("volume")
	if err != nil {
		return err
	}
	defer done()
	if c := n.containers[id]; c == nil || n.givenUp[id] || c.Wanted == "running" || name != imagebuilder.StoreName {
		return problem(409, "volume-in-use")
	}
	n.removed = append(n.removed, id)
	return nil
}

func (n *nodes) GiveUp(_ context.Context, id string) (bool, error) {
	done, err := n.call("give up")
	if err != nil {
		return false, err
	}
	defer done()
	if n.containers[id] == nil {
		return false, nil
	}
	n.givenUp[id] = true
	n.containers[id].State = nodescontrol.StateEnding
	if n.lose["give up"] {
		return false, errLost
	}
	return true, nil
}

func (n *nodes) ImageCache(context.Context, string) (string, error) {
	done, err := n.call("mirror")
	if err != nil {
		return "", err
	}
	defer done()
	return n.cache, nil
}

func (n *nodes) Resources(context.Context) ([]nodescontrol.Resources, error) {
	done, err := n.call("resources")
	if err != nil {
		return nil, err
	}
	defer done()
	return []nodescontrol.Resources{{NodeID: node, State: nodescontrol.StateCurrent, FileSystems: []nodescontrol.FileSystem{
		{MountPoint: "/boot", SizeBytes: 1 << 30, AvailableBytes: 1 << 20}, {MountPoint: "/", SizeBytes: disk, AvailableBytes: n.free}}}}, nil
}

// set changes the state of the one container that is not given up.
func (n *nodes) set(state string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, c := range n.containers {
		if !n.givenUp[id] {
			c.State = state
		}
	}
}

// live is the containers that were not given up.
func (n *nodes) live() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.DeleteFunc(slices.Collect(maps.Keys(n.containers)), func(id string) bool { return n.givenUp[id] })
}

// daemon is the builder's step daemon, with a store of records behind it.
type daemon struct {
	mu        sync.Mutex
	now       func() time.Time
	ahead     time.Duration // the node's clock before this service's
	records   []imagebuilder.Record
	pruned    []string
	logs      map[string]string
	scripts   []string
	kills     int
	onLook    func()
	onPrune   func()
	away      bool
	fail      bool
	forgotten []string
	// Images that were unpacked ahead of time. With hang one runs until it is cancelled.
	warmed    []string
	hang      bool
	onWarm    func()
	cancelled int
}

func (d *daemon) BuilderEnv(_ context.Context, id string) (map[string]string, map[string]string, error) {
	return map[string]string{"QITS_RELEASE_DAEMON_URL": "wss://door"}, map[string]string{"QITS_RELEASE_DAEMON_TOKEN": "tok-" + id}, nil
}
func (d *daemon) DaemonConnected(string) bool { return !d.away }
func (d *daemon) Run(_ context.Context, _ string, e target.Exec) (target.ExecState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.logs == nil {
		d.logs = map[string]string{}
	}
	code := 0
	d.scripts = append(d.scripts, e.Script)
	if image := e.Env["QITS_BUILDER_IMAGE"]; image != "" {
		d.warmed = append(d.warmed, image)
		if d.onWarm != nil {
			d.onWarm()
		}
		if d.hang {
			return target.ExecState{ID: e.ID, State: target.ExecRunning}, nil
		}
		d.logs[e.ID] = "#5 extracting sha256:aa\n#5 extracting sha256:aa 1.2s done\n#5 extracting sha256:bb 0.1s done\n#5 DONE 1.4s\n"
	} else if ids := strings.Fields(e.Env["QITS_BUILDER_RECORDS"]); len(ids) > 0 {
		if d.onPrune != nil {
			d.onPrune()
		}
		d.pruned = append(d.pruned, ids...)
		d.records = slices.DeleteFunc(d.records, func(r imagebuilder.Record) bool { return slices.Contains(ids, r.ID) && !r.InUse })
	} else {
		at := d.now().Add(d.ahead)
		list := slices.Clone(d.records)
		for i := range list {
			list[i].CreatedAt = list[i].CreatedAt.Add(d.ahead)
			if u := list[i].LastUsedAt; u != nil {
				moved := u.Add(d.ahead)
				list[i].LastUsedAt = &moved
			}
		}
		raw, _ := json.Marshal(list)
		d.logs[e.ID] = fmt.Sprintf("%d.%09d\n %d\n%d\n%s\n", at.Unix(), at.Nanosecond(), disk, d.kills, raw)
		if d.onLook != nil {
			d.onLook()
		}
	}
	if d.fail {
		code, d.logs[e.ID] = 1, "error: failed to dial"
	}
	return target.ExecState{ID: e.ID, State: target.ExecExited, ExitCode: &code}, nil
}
func (d *daemon) State(context.Context, string, string) (target.ExecState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hang {
		return target.ExecState{State: target.ExecRunning}, nil
	}
	return target.ExecState{}, target.ErrNotFound
}

// Log answers in pages.
func (d *daemon) Log(_ context.Context, _, id, after string) (target.LogPage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var from int
	_, _ = fmt.Sscan(after, &from)
	text := d.logs[id][from:]
	if len(text) > 100 {
		return target.LogPage{Text: text[:100], Next: fmt.Sprint(from + 100)}, nil
	}
	return target.LogPage{Text: text}, nil
}
func (d *daemon) Cancel(context.Context, string, string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancelled++
	return nil
}
func (d *daemon) ForgetCommand(context.Context, string, string) {}
func (d *daemon) ForgetBuilder(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgotten = append(d.forgotten, id)
	return nil
}

// runner is qits-system's runner, with a builder of its own.
type runner struct {
	mu           sync.Mutex
	begun, ended []string
	address      string
	why          string
	err          error
}

func (r *runner) BeginImageBuild(_ context.Context, lease, build, _ string) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begun = append(r.begun, lease+" "+build)
	return r.address, r.why, r.err
}
func (r *runner) EndImageBuild(_ context.Context, lease, build string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended = append(r.ended, lease+" "+build)
	return nil
}

type pins struct {
	mu            sync.Mutex
	docker, image []string
	err           error
}

func (p *pins) DockerPins(context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.docker, p.err
}
func (p *pins) PinnedImages(context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.image, p.err
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type env struct {
	t      *testing.T
	s      *imagebuilder.Service
	nodes  *nodes
	daemon *daemon
	runner *runner
	pins   *pins
	clock  *clock
	image  string
	logs   *bytes.Buffer
}

func setup(t *testing.T) *env {
	t.Helper()
	c := &clock{at: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	e := &env{t: t, nodes: newNodes(), daemon: &daemon{now: c.now}, runner: &runner{address: "tcp://runner:1234"},
		pins: &pins{docker: []string{"qits/base:2026.1201.1"}, image: []string{"golang:1.27"}}, clock: c, image: "registry/tools@sha256:1"}
	e.s = e.process(testkit.Database(t))
	return e
}

func (e *env) process(pool *db.Pool) *imagebuilder.Service {
	e.logs = &bytes.Buffer{}
	return &imagebuilder.Service{DB: pool, Nodes: e.nodes, Daemon: e.daemon, Runner: e.runner, Pins: e.pins,
		OnRunner: func(n string) bool { return n == "workstation" },
		Image:    func(context.Context) (string, error) { return e.image, nil },
		Login: func(context.Context, string) (*nodescontrol.RegistryLogin, error) {
			return &nodescontrol.RegistryLogin{Username: "token", Password: "pull"}, nil
		},
		Registry: "registry.qits.example.org", Names: func(context.Context) map[string]string {
			return map[string]string{node: "ws-proof", other: "workstation"}
		},
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Now: e.clock.now, Poll: time.Millisecond}
}

// secondPool is another process's pool on the same database.
func secondPool(t *testing.T, pool *db.Pool) *db.Pool {
	t.Helper()
	second, err := db.Open(t.Context(), pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	return second
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) converge() { e.t.Helper(); e.must(e.s.Converge(e.t.Context())) }
func (e *env) clean()    { e.t.Helper(); e.must(e.s.CleanOwed(e.t.Context())) }
func (e *env) enable()   { e.t.Helper(); e.must(e.s.Enable(e.t.Context(), "ws-proof", nil, "somebody")) }
func (e *env) disable()  { e.t.Helper(); e.must(e.s.Disable(e.t.Context(), "ws-proof", "somebody")) }
func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	_, err := e.s.DB.Exec(e.t.Context(), q, args...)
	e.must(err)
}

func (e *env) row() store.ReleaseImageBuilder {
	e.t.Helper()
	r, err := store.Open(e.s.DB).GetImageBuilder(e.t.Context(), node)
	e.must(err)
	return r
}

// up is a node with a builder that runs.
func (e *env) up() string {
	e.t.Helper()
	e.enable()
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	r := e.row()
	if r.Address != "tcp://nodes-"+r.ContainerID+":1234" || !e.s.Ready(e.t.Context(), node) {
		e.t.Fatalf("the builder is not up: %+v", r)
	}
	return r.Address
}

// request is a release request whose container is lease on node at.
func (e *env) request(id, lease, at string) {
	e.t.Helper()
	e.exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		values ($1, 'repo', 'project', 'r', $2, $3, 'fold', 'main', 'PENDING', '2026.1229.1', now(), now())`, id, len(id)*1000+int(id[len(id)-1]), "r-rr-"+id)
	e.exec(`insert into release_volume (request_id, work_key, state, target_id, due_at, created_at, updated_at) values ($1, $1, 'HELD', $2, now(), now(), now())`, id, at)
	e.exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
		values ($1, $1, $2, 'i', 1, 'LIVE', now(), now())`, id, lease)
}

func (e *env) begin(lease, build, image string) string {
	e.t.Helper()
	address, _, err := e.s.BeginImageBuild(e.t.Context(), lease, build, image)
	e.must(err)
	return address
}
func (e *env) end(lease, build string) {
	e.t.Helper()
	e.must(e.s.EndImageBuild(e.t.Context(), lease, build))
}

func TestANodeThatIsNotSwitchedOnIsLeftAsItIs(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.converge()
	e.clean()
	if got := e.begin("lease-1", "b1", "x"); got != "tcp://runner:1234" {
		t.Errorf("a build gets %q", got)
	}
	// A container of no request, as a preparer, too.
	if got := e.begin("lease-9", "b1", "x"); got != "tcp://runner:1234" {
		t.Errorf("a build of no request gets %q", got)
	}
	e.end("lease-1", "b1")
	if len(e.nodes.calls) != 0 || len(e.daemon.scripts) != 0 || e.s.Ready(t.Context(), node) {
		t.Errorf("something was asked: %q", e.nodes.calls)
	}
	if !slices.Equal(e.runner.ended, []string{"lease-1 b1"}) {
		t.Errorf("the runner was told of the ends %q", e.runner.ended)
	}
}

func TestASwitchedOnNodeHasOneBuilder(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.request("a2", "lease-2", node)
	e.request("a3", "lease-3", other)
	address := e.up()
	r := e.nodes.last
	if r.Consumer != "qits-release" || r.Node != node || r.MemoryMB != 6144 || r.User != "1001" || !r.ImageBuilds || !r.ProcessSandbox ||
		!r.DropCapabilities || r.Network != "qits-system-runner-shared-0a1b2c3d" || r.RegistryLogin == nil || r.Volumes[0].Path != "/workspace" {
		t.Errorf("the request is %+v", r)
	}
	if raw, _ := json.Marshal(r); bytes.Contains(raw, []byte(`"job"`)) || strings.Contains(r.String()+fmt.Sprintf("%#v", r), "tok-") {
		t.Error("the request says job, or prints its secret")
	}
	if strings.Contains(fmt.Sprint(r.Environment, r.Command), "tok-") {
		t.Error("the token is where anybody can read it")
	}
	// Builds of several requests are in it at once, each joined to its network by the runner.
	if a, b := e.begin("lease-1", "b1", "x"), e.begin("lease-2", "b1", "y"); a != address || b != address {
		t.Errorf("the builds get %q and %q", a, b)
	}
	if got := e.begin("lease-3", "b1", "z"); got != "tcp://runner:1234" {
		t.Errorf("a build on another node gets %q", got)
	}
	if len(e.runner.begun) != 3 {
		t.Errorf("the runner was asked %q", e.runner.begun)
	}
	// One that ended gets none again.
	e.end("lease-1", "b1")
	if got, why, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x"); got != "" || why == "" || err != nil {
		t.Errorf("a build that ended gets %q %q %v", got, why, err)
	}
	for range 3 {
		e.converge()
	}
	if n := e.nodes.count("put"); n != 1 || len(e.nodes.live()) != 1 {
		t.Errorf("it was requested %d times", n)
	}
}

func TestTwoProcessesRequestOneBuilder(t *testing.T) {
	e := setup(t)
	second := e.process(secondPool(t, e.s.DB))
	var wg sync.WaitGroup
	for _, s := range []*imagebuilder.Service{e.s, second} {
		for range 4 {
			wg.Go(func() { e.must(s.Enable(t.Context(), "ws-proof", nil, "somebody")) })
			wg.Go(func() { e.must(s.Converge(t.Context())) })
		}
	}
	wg.Wait()
	e.must(second.Converge(t.Context()))
	if live := e.nodes.live(); len(live) != 1 || live[0] != e.row().ContainerID {
		t.Fatalf("there are the builders %q", live)
	}
}

func TestALostAnswerOrACrashIsRepairedWithTheSameId(t *testing.T) {
	for name, broken := range map[string]func(e *env){
		"the answer was lost":         func(e *env) { e.nodes.lose["put"] = true },
		"it ended before it asked":    func(e *env) { e.nodes.refuse["put"] = errLost },
		"nodes-control lost its data": func(e *env) {},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			broken(e)
			e.enable()
			id := e.row().ContainerID
			e.converge()
			e.nodes.lose, e.nodes.refuse = map[string]bool{}, map[string]error{}
			if strings.Contains(name, "data") {
				e.nodes.containers = map[string]*nodescontrol.Container{}
				e.nodes.requests = map[string]string{}
			}
			// Another process goes on.
			e.s = e.process(e.s.DB)
			e.converge()
			e.nodes.set(nodescontrol.StateRunning)
			e.converge()
			if live := e.nodes.live(); !slices.Equal(live, []string{id}) || !e.s.Ready(t.Context(), node) {
				t.Fatalf("there are the builders %q, want %s; %+v", live, id, e.row())
			}
			if g := e.nodes.containers[id].Generation; g != 1 {
				t.Errorf("the builder was made %d times", g)
			}
		})
	}
}

func TestANodeThatIsAwayIsAskedNothing(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.nodes.set(nodescontrol.StateNodeAway)
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	if e.nodes.count("put") != 1 {
		t.Error("something was requested on a node that is away")
	}
	// ws-proof has no builder of the runner's: its builds have their own.
	if _, _, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x"); !errors.Is(err, target.ErrNoSharedBuilder) || len(e.runner.begun) != 0 {
		t.Errorf("a build got %v", err)
	}
	// When only nodes-control does not answer, the builder is as it was.
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	e.nodes.refuse["get"] = errors.New("no route")
	e.converge()
	if !e.s.Ready(t.Context(), node) || !strings.Contains(e.row().Problem, "no route") {
		t.Errorf("without nodes-control the builder is %+v", e.row())
	}
}

func TestWithoutMemoryItIsAskedForAgain(t *testing.T) {
	e := setup(t)
	e.nodes.refuse["put"] = problem(409, nodescontrol.CodeNoSpace)
	e.enable()
	e.converge()
	e.converge()
	if n := e.nodes.count("put"); n != 1 {
		t.Errorf("it was asked for %d times at once", n)
	}
	if r := e.row(); !strings.Contains(r.Problem, "no-space") || e.s.Ready(t.Context(), node) {
		t.Errorf("the builder is %+v", r)
	}
	delete(e.nodes.refuse, "put")
	e.clock.pass(2 * time.Minute)
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if r := e.row(); !e.s.Ready(t.Context(), node) || r.Problem != "" {
		t.Errorf("the builder is %+v", r)
	}
}

func TestTheMemoryChangesWithoutARestart(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "x")
	mb := int32(8192)
	e.must(e.s.Enable(t.Context(), node, &mb, "somebody"))
	e.nodes.refuse["memory"] = problem(409, nodescontrol.CodeNoSpace)
	e.converge()
	if r := e.row(); !e.s.Ready(t.Context(), node) || !strings.Contains(r.Problem, "memory") {
		t.Errorf("after a refusal the builder is %+v", r)
	}
	delete(e.nodes.refuse, "memory")
	e.clock.pass(2 * time.Minute)
	e.converge()
	id := e.row().ContainerID
	if c := e.nodes.containers[id]; c.MemoryMB != 8192 || c.Generation != 1 || e.nodes.count("put") != 1 {
		t.Errorf("the container is %+v", c)
	}
	// Switched on again without a number, it keeps it.
	e.enable()
	if e.row().MemoryMb != 8192 {
		t.Errorf("the memory is %d", e.row().MemoryMb)
	}
}

func TestAnUpdateWaitsForTheBuilds(t *testing.T) {
	e := setup(t)
	for i := range 3 {
		e.request(fmt.Sprint("a", i), fmt.Sprint("lease-", i), node)
	}
	address := e.up()
	e.begin("lease-0", "b1", "x")
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(10 * time.Minute)
	e.exec(`update release_shared_build set started_at = $1`, e.clock.now())
	e.converge()
	if e.nodes.count("put") != 1 {
		t.Fatal("the builder was exchanged under a build")
	}
	// While it waits, new builds still start in it; not for ever.
	if got := e.begin("lease-1", "b1", "x"); got != address {
		t.Errorf("a new build gets %q", got)
	}
	e.clock.pass(2 * time.Hour)
	e.exec(`update release_shared_build set started_at = $1`, e.clock.now())
	e.converge()
	if _, _, err := e.s.BeginImageBuild(t.Context(), "lease-2", "b1", "x"); !errors.Is(err, target.ErrNoSharedBuilder) {
		t.Errorf("a build before the exchange gets %v", err)
	}
	if got := e.begin("lease-1", "b1", "x"); got != address || e.nodes.count("put") != 1 {
		t.Errorf("a build that runs is answered %q", got)
	}
	e.end("lease-0", "b1")
	e.end("lease-1", "b1")
	// The answer is lost: nothing starts in it until it is known what is there.
	e.nodes.lose["put"] = true
	e.converge()
	if !e.row().Exchanging {
		t.Error("the exchange was forgotten with its answer")
	}
	delete(e.nodes.lose, "put")
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	r := e.row()
	if c := e.nodes.containers[r.ContainerID]; c.Generation != 2 || r.Exchanging || r.Address != address || e.nodes.last.Image != e.image {
		t.Errorf("after the update: %+v %+v", c, r)
	}
	if v := e.nodes.last.Volumes; len(v) != 1 || v[0].Name != "store" {
		t.Errorf("the store went with the update: %+v", v)
	}
}

func TestARefusedUpdateLeavesTheBuilderInUse(t *testing.T) {
	e := setup(t)
	e.up()
	e.image = "registry/tools@sha256:2"
	e.nodes.refuse["put"] = problem(409, nodescontrol.CodeNodeUnfit)
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	if r := e.row(); r.Exchanging || !e.s.Ready(t.Context(), node) || !strings.Contains(r.Problem, "node-unfit") {
		t.Errorf("the builder is %+v", r)
	}
}

func TestTheCacheKeepsItsLastAddress(t *testing.T) {
	e := setup(t)
	e.up()
	e.nodes.cache = ""
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	if e.nodes.count("put") != 1 || e.row().ImageCache != "http://172.21.0.1:47381" {
		t.Errorf("a mirror without an address changed the builder: %+v", e.row())
	}
}

func TestABuilderThatEndedIsStartedAgain(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	if n := e.nodes.count("put"); n != 2 {
		t.Errorf("it was asked for %d times at once", n)
	}
	e.clock.pass(2 * time.Minute)
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if !e.s.Ready(t.Context(), node) {
		t.Errorf("the builder is %+v", e.row())
	}
	// One that somebody stopped stays stopped.
	e.nodes.set(nodescontrol.StateStopped)
	e.clock.pass(2 * time.Minute)
	e.converge()
	if n := e.nodes.count("put"); n != 3 {
		t.Errorf("a stopped builder was asked for again (%d)", n)
	}
}

func TestSwitchingOffWaitsForTheBuildsAndFreesTheMemory(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "x")
	id := e.row().ContainerID
	e.disable()
	if e.s.Wanted(t.Context(), node) {
		t.Error("a builder that is switched off comes back")
	}
	if got := e.begin("lease-1", "b2", "x"); got != "tcp://runner:1234" {
		t.Errorf("a new build gets %q", got)
	}
	e.converge()
	if e.nodes.count("give up") != 0 {
		t.Fatal("the builder was given up under a build")
	}
	e.end("lease-1", "b1")
	// The node's answer is lost once.
	e.nodes.refuse["give up"] = errLost
	e.converge()
	delete(e.nodes.refuse, "give up")
	e.converge()
	if rows, err := e.s.List(t.Context()); err != nil || len(rows) != 0 || !e.nodes.givenUp[id] || !slices.Contains(e.daemon.forgotten, id) {
		t.Errorf("after switching off: %+v %v", rows, err)
	}
	// Once for each try to give it up.
	if !slices.Equal(slices.Compact(slices.Clone(e.nodes.removed)), []string{id}) {
		t.Errorf("the stores of %q were removed, want that of %s", e.nodes.removed, id)
	}
	// On again: a new one.
	if e.up(); e.row().ContainerID == id {
		t.Error("the old id came back")
	}
}

// A store that cannot be removed holds up nothing: nodes-control removes it in a week.
func TestABuilderIsGivenUpThoughItsStoreStays(t *testing.T) {
	for _, call := range []string{"stop", "volume"} {
		e := setup(t)
		e.up()
		id := e.row().ContainerID
		e.nodes.refuse[call] = errLost
		e.disable()
		e.converge()
		if rows, err := e.s.List(t.Context()); err != nil || len(rows) != 0 || !e.nodes.givenUp[id] || len(e.nodes.removed) != 0 {
			t.Errorf("without %s: %+v %v", call, rows, err)
		}
	}
}

func TestOffAndOnAgainBeforeTheEnd(t *testing.T) {
	e := setup(t)
	e.up()
	id := e.row().ContainerID
	e.disable()
	e.enable()
	e.converge()
	if e.row().ContainerID != id || !e.s.Ready(t.Context(), node) {
		t.Error("the builder went, though the node was switched on again")
	}
	// It was given up behind the setting's back.
	if _, err := e.nodes.GiveUp(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	e.converge()
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if live := e.nodes.live(); len(live) != 1 || live[0] == id || !e.s.Ready(t.Context(), node) {
		t.Errorf("there are the builders %q", live)
	}
}

func TestABuildWaitsForTheDisk(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.nodes.free = 19 << 30
	// Before the store was looked at, its file system is not known.
	e.begin("lease-1", "b0", "x")
	e.end("lease-1", "b0")
	e.clean()
	e.clock.pass(time.Minute)
	_, _, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x")
	if !errors.Is(err, target.ErrNotReady) || !strings.Contains(err.Error(), "19.0 GiB free") || !strings.Contains(err.Error(), "20 GiB") {
		t.Fatalf("a build on a full disk gets %v", err)
	}
	if e.row().CleanAskedAt == nil || len(e.runner.begun) != 1 {
		t.Error("no clean-up was asked for, or the runner was")
	}
	e.nodes.free = 30 << 30
	e.clock.pass(time.Minute)
	if e.begin("lease-1", "b1", "x") == "" {
		t.Error("with room it does not start")
	}
}

func TestABuildTheRunnerCannotJoinHasItsOwnBuilder(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	address := e.up()
	e.runner.address, e.runner.why = "", "its image is being pulled"
	if got, why, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b1", "x"); got != "" || why != e.runner.why || err != nil {
		t.Errorf("it gets %q %q %v", got, why, err)
	}
	if rows, _ := e.s.List(t.Context()); rows[0].Builds != 0 {
		t.Error("a build that is not in the builder is on record")
	}
	// Without an answer it may have been joined, and stays on record.
	e.runner.err = fmt.Errorf("%w: busy", target.ErrNotReady)
	if _, _, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b2", "x"); !errors.Is(err, target.ErrNotReady) {
		t.Errorf("it gets %v", err)
	}
	if rows, _ := e.s.List(t.Context()); rows[0].Builds != 1 {
		t.Error("a build that may be in the builder is not on record")
	}
	e.runner.err, e.runner.address = nil, "tcp://runner:1234"
	if got := e.begin("lease-1", "b2", "x"); got != address {
		t.Errorf("asked again it gets %q", got)
	}
}

func TestABuildNobodyEndsDoesNotHoldTheBuilder(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "lost", "x")
	e.begin("lease-1", "runs.2", "x")
	// daemontarget has a row for the second one: the second build of the step runs.
	e.exec(`insert into release_daemon_step (lease_id, key, state, build_seq, build_begun_at) values ('lease-1', 'runs', 'RUNNING', 2, now())`)
	e.clock.pass(time.Hour)
	e.converge()
	if rows, _ := e.s.List(t.Context()); rows[0].Builds != 1 || rows[0].CleanAskedAt == nil {
		t.Errorf("the builder is %+v", rows[0])
	}
}

func TestTheSettingKnowsItsNodes(t *testing.T) {
	e := setup(t)
	if err := e.s.Enable(t.Context(), "nowhere", nil, "somebody"); !errors.Is(err, imagebuilder.ErrUnknownNode) {
		t.Errorf("an unknown node: %v", err)
	}
	e.s.Names = func(context.Context) map[string]string { return nil }
	if err := e.s.Enable(t.Context(), "ws-proof", nil, "somebody"); !errors.Is(err, imagebuilder.ErrNoNodes) {
		t.Errorf("without qits-system: %v", err)
	}
	e.disable()
	if rows, _ := e.s.List(t.Context()); len(rows) != 0 {
		t.Errorf("there are rows: %+v", rows)
	}
}

// The start script, with programs that only write down how they were called.
func TestTheScript(t *testing.T) {
	r := imagebuilder.Spec{Registry: "registry.x", Cache: "http://10.0.0.1:47381", Network: "net"}.Request()
	for _, want := range []string{"gc = false", "--net=host", "env -u QITS_RELEASE_DAEMON_TOKEN"} {
		if !strings.Contains(r.Command[0], want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	if strings.Contains(r.Command[0], "no-process-sandbox") {
		t.Error("the steps of a build see those of others")
	}
	tables := r.Environment["QITS_BUILDER_REGISTRIES"]
	want := `[registry."docker.io"]
  mirrors = ["10.0.0.1:47381/r/hub", "registry.x/hub"]
[registry."quay.io"]
  mirrors = ["10.0.0.1:47381/r/quay", "registry.x/quay"]
[registry."registry.access.redhat.com"]
  mirrors = ["10.0.0.1:47381/r/redhat", "registry.x/redhat"]
[registry."registry.x"]
  mirrors = ["10.0.0.1:47381/r"]
[registry."10.0.0.1:47381"]
  http = true
`
	if tables != want {
		t.Errorf("the tables are\n%s", tables)
	}
	if got := imagebuilder.RegistryTables("registry.x", "bad\"host"); strings.Contains(got, "bad") || !regexp.MustCompile(`mirrors = \["registry.x/hub"\]`).MatchString(got) {
		t.Errorf("without a cache the tables are\n%s", got)
	}
}

// A container of nodes-control builds through the socket of its node's builder, which
// the runner has nothing to do with (qits-5342).
func TestABuildThroughTheSocket(t *testing.T) {
	e := setup(t)
	type place struct{ ofNodes, socket bool }
	places := map[string]place{"box-1": {true, true}, "box-2": {true, false}}
	e.s.InRelease = func(_ context.Context, id string) (bool, bool, error) {
		p := places[id]
		return p.ofNodes, p.socket, nil
	}
	for i, id := range []string{"box-1", "box-2", "lease-1"} {
		e.request(fmt.Sprintf("a%d", i+1), id, node)
	}
	none := func(when, id string) {
		t.Helper()
		if at, _, err := e.s.BeginImageBuild(t.Context(), id, "b-"+when, "x"); !errors.Is(err, target.ErrNoSharedBuilder) {
			t.Errorf("%s the build of %s gets %q, %v", when, id, at, err)
		}
	}
	none("without a builder", "box-1")
	e.up()
	none("without a socket", "box-1")
	if e.s.HasSocket(t.Context(), node) || len(e.nodes.last.SharedVolumes) != 0 {
		t.Error("a builder has a socket that nobody asked for")
	}
	e.s.WithSocket = func(_ context.Context, id string) bool { return id == node }
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if !e.s.HasSocket(t.Context(), node) || !slices.Equal(e.nodes.last.SharedVolumes, []nodescontrol.Mount{{Name: "qits-release-builder", Path: "/builder"}}) {
		t.Fatalf("the builder has no socket: %v", e.nodes.last.SharedVolumes)
	}
	if !e.s.Wanted(t.Context(), node) || e.s.Wanted(t.Context(), "elsewhere") {
		t.Error("only the node that is switched on has a builder that comes back")
	}
	none("in a container that does not mount it", "box-2")
	if got := e.begin("box-1", "b1", "x"); got != "unix:///builder/buildkitd.sock" {
		t.Errorf("the build gets %q", got)
	}
	// All steps of all projects see the socket: only the build's certificate lets one in.
	env := e.buildEnv("box-1", "b1")
	if err := e.letsIn(e.nodes.last, e.client(env)); err != nil || env[target.EnvSharedBuildCaches] != "project" {
		t.Errorf("the build is not let in: %v", err)
	}
	e.end("box-1", "b1")
	if len(e.runner.begun) != 0 || len(e.runner.ended) != 0 {
		t.Errorf("the runner was asked: %v %v", e.runner.begun, e.runner.ended)
	}
	if got := e.begin("lease-1", "b1", "x"); !strings.HasPrefix(got, "tcp://nodes-") {
		t.Errorf("a lease gets %q", got)
	}
}
