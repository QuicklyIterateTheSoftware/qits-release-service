package releasefiles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const (
	nodeID = "0a1b2c3d-0000-4000-8000-000000000001"
	image1 = "registry.example.test/qits/release-tools@sha256:1"
	image2 = "registry.example.test/qits/release-tools@sha256:2"
	secret = "tok-of-the-daemon"
)

// world is a node, nodes-control as its contract has it, and the step daemons in the
// standing containers, which run the scripts for real on a disk of the test's.
type world struct {
	t    *testing.T
	s    *Service
	disk *disk
	logs *bytes.Buffer

	wg   sync.WaitGroup
	done chan struct{}

	mu         sync.Mutex
	at         time.Time
	listed     []Node
	kept       []Node
	calls      []string
	containers map[string]*nodescontrol.Container
	requests   map[string]nodescontrol.Request
	// marks are the marks of the daemons that are connected.
	marks   map[string]string
	refuse  map[string]error
	lose    bool // the answer of the next Put
	mirrors []nodescontrol.Mirror
	silent  bool // nodes-control does not answer for the mirrors
	image   string
	bad     map[string]bool // images that cannot be pulled
	states  map[string]target.ExecState
	texts   map[string]string
	// forgot are the commands that a daemon was told to forget: as the real one, it keeps
	// how they ended, and never runs their keys again.
	forgot  map[string]target.ExecState
	ran     []string
	slow    chan struct{} // commands of the keeper wait for it
	noLog   error         // instead of any log
	onCount func()
	builder bool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, disk: newDisk(t), logs: &bytes.Buffer{}, done: make(chan struct{}), at: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), listed: []Node{{ID: nodeID, Name: "laptop"}},
		containers: map[string]*nodescontrol.Container{}, requests: map[string]nodescontrol.Request{}, marks: map[string]string{}, refuse: map[string]error{},
		image: image1, bad: map[string]bool{}, states: map[string]target.ExecState{}, texts: map[string]string{}, forgot: map[string]target.ExecState{}}
	w.mirrors = []nodescontrol.Mirror{mirror()}
	w.s = &Service{DB: testkit.Database(t), Containers: w, Daemon: w, Nodes: w, Builder: w,
		Image:       func(context.Context) (string, error) { return w.image, w.call("image") },
		Environment: registries(), Registry: "registry.example.test", Logger: slog.New(slog.NewTextHandler(w.logs, nil)),
		Now: func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.at }}
	t.Cleanup(func() {
		close(w.done)
		w.wg.Wait()
	})
	return w
}

func mirror() nodescontrol.Mirror {
	var m nodescontrol.Mirror
	if err := json.Unmarshal([]byte(`{"node":{"id":"`+nodeID+`","target":"laptop"},"serves":true,"reported":{"manager":"agent","addresses":{
"packages":"http://172.20.0.1:47380/artifacts/registry/","images":"http://172.21.0.1:47381"},"statusVolume":"qits-system-runner-node-git-0a1b2c3d","directory":"/srv/qits/mirror/githost"}}`), &m); err != nil {
		panic(err)
	}
	return m
}

func registries() map[string]string {
	r := "https://registry.example.test/artifacts"
	return map[string]string{"QITS_MAVEN_REPOSITORY_URL": r + "/maven/maven", "QITS_MAVEN_GOOGLE_URL": r + "/maven/google", "QITS_MAVEN_CENTRAL_URL": r + "/maven/central",
		"QITS_NPM_REGISTRY_URL": r + "/npm/npm/", "QITS_NPM_PROXY_URL": r + "/npm/npmjs/", "GOPROXY": r + "/go/go," + r + "/go/golang,off", "GONOSUMDB": "example.test/*"}
}

func (w *world) pass(d time.Duration) { w.mu.Lock(); w.at = w.at.Add(d); w.mu.Unlock() }

func (w *world) Listed(context.Context) ([]Node, error) { return w.listed, w.refuse["listed"] }
func (w *world) Kept(context.Context) ([]Node, error)   { return w.kept, nil }
func (w *world) HasSocket(context.Context, string) bool { return w.builder }
func (w *world) DaemonSpec(id string) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m, ok := w.marks[id]
	return m, ok
}
func (w *world) Cancel(context.Context, string, string) error     { return nil }
func (w *world) ForgetBuilder(_ context.Context, id string) error { w.call("forget " + id); return nil }

func (w *world) call(name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, name)
	return w.refuse[strings.Fields(name)[0]]
}

func (w *world) count(name string) (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.calls {
		if strings.Fields(c)[0] == name {
			n++
		}
	}
	return n
}

func (w *world) Mirrors(ctx context.Context) ([]nodescontrol.Mirror, error) {
	if w.silent {
		w.call("mirrors")
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return w.mirrors, w.call("mirrors")
}

func (w *world) Put(_ context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, error) {
	if err := w.call("put " + id); err != nil {
		return nodescontrol.Container{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.containers[id]
	if c == nil {
		c = &nodescontrol.Container{ID: id, Wanted: "running"}
		w.containers[id] = c
	}
	old, _ := json.Marshal(w.requests[id])
	now, _ := json.Marshal(r)
	if !bytes.Equal(old, now) {
		c.Generation++
		c.State = nodescontrol.StatePulling
		w.requests[id] = r
	}
	c.MemoryMB = r.MemoryMB
	if w.lose {
		w.lose = false
		return nodescontrol.Container{}, errors.New("the answer was lost")
	}
	return *c, nil
}

func (w *world) SetMemory(_ context.Context, id string, mb int) (nodescontrol.Container, error) {
	if err := w.call("memory " + id); err != nil {
		return nodescontrol.Container{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.containers[id]
	if c == nil {
		return nodescontrol.Container{}, &nodescontrol.Problem{Status: 404, Code: nodescontrol.CodeUnknownContainer, Message: "there is none"}
	}
	c.MemoryMB = mb
	return *c, nil
}

func (w *world) Container(_ context.Context, id string) (nodescontrol.Container, bool, error) {
	if err := w.call("get " + id); err != nil {
		return nodescontrol.Container{}, false, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.containers[id]; c != nil {
		return *c, true, nil
	}
	return nodescontrol.Container{}, false, nil
}

func (w *world) Start(_ context.Context, id string) (nodescontrol.Container, error) {
	return *w.containers[id], w.call("start " + id)
}

func (w *world) GiveUp(_ context.Context, id string) (bool, error) {
	err := w.call("giveup " + id)
	if err != nil || w.containers[id] == nil {
		return false, err
	}
	w.containers[id].State = nodescontrol.StateEnding
	delete(w.marks, id)
	return true, nil
}

// agents has the node do what is wanted: it pulls and starts, and the daemons connect.
func (w *world) agents() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, c := range w.containers {
		if c.State != nodescontrol.StatePulling {
			continue
		}
		if r := w.requests[id]; w.bad[r.Image] {
			// The one from before is stopped and does not come back (contract, 14).
			c.State, c.Problem = nodescontrol.StateFailed, new("the image cannot be pulled")
			delete(w.marks, id)
		} else {
			c.State, c.Problem = nodescontrol.StateRunning, nil
			w.marks[id] = r.Environment[daemonproto.EnvPreparerSpec]
		}
	}
}

func (w *world) BuilderEnv(_ context.Context, id string) (map[string]string, map[string]string, error) {
	return map[string]string{daemonproto.EnvURL: "wss://door"}, map[string]string{daemonproto.EnvToken: secret + id}, nil
}

func (w *world) Run(_ context.Context, id string, e target.Exec) (target.ExecState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.marks[id]; !ok {
		return target.ExecState{}, &target.DaemonAwayError{ContainerID: id, Key: e.ID}
	}
	if st, ok := w.states[e.ID]; ok {
		return st, nil
	}
	if st, ok := w.forgot[e.ID]; ok {
		w.states[e.ID] = st
		return st, nil
	}
	w.ran = append(w.ran, e.ID)
	env := w.disk.places(e.Env)
	run := func() target.ExecState {
		out, err := w.disk.try(e.Script, env)
		code := 0
		if err != nil {
			code = 1
		}
		w.texts[e.ID] = out
		return target.ExecState{ID: e.ID, State: target.ExecExited, ExitCode: &code}
	}
	if slow := w.slow; slow != nil && strings.HasPrefix(e.ID, "files-") && !strings.HasPrefix(e.ID, "files-objects") {
		w.states[e.ID] = target.ExecState{ID: e.ID, State: target.ExecRunning}
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			select {
			case <-slow:
			case <-w.done:
				return
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			select {
			case <-w.done:
				return
			default:
			}
			w.states[e.ID] = run()
		}()
		return w.states[e.ID], nil
	}
	w.states[e.ID] = run()
	return w.states[e.ID], nil
}

// places is the environment of a command, with the places of the disk.
func (d *disk) places(of map[string]string) map[string]string {
	env := maps.Clone(of)
	for k, v := range map[string]string{
		"QITS_FILES_ROOT":   d.root,
		"QITS_FILL_ROOT":    d.fill,
		"QITS_FILES_GO":     d.go_,
		"QITS_FILES_LEGACY": d.legacy,
		"QITS_FILES_USER":   fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
	} {
		if _, has := env[k]; has {
			env[k] = v
		}
	}
	return env
}

func (w *world) State(_ context.Context, _, key string) (target.ExecState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.states[key]; ok {
		return st, nil
	}
	return target.ExecState{}, target.ErrNotFound
}

func (w *world) Log(_ context.Context, _, key, _ string) (target.LogPage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.noLog != nil {
		return target.LogPage{}, w.noLog
	}
	text, ok := w.texts[key]
	if !ok {
		return target.LogPage{}, fmt.Errorf("%w: the step daemon holds no log of %s", target.ErrNotFound, key)
	}
	return target.LogPage{Text: text}, nil
}

func (w *world) ForgetCommand(_ context.Context, _, key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.states[key]; ok && st.State != target.ExecRunning {
		w.forgot[key] = st
		delete(w.states, key)
		delete(w.texts, key)
	}
}

func (w *world) converge() {
	w.t.Helper()
	if err := w.s.Converge(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	w.agents()
}

// up brings the node to where it takes requests.
func (w *world) up() {
	w.t.Helper()
	for range 3 {
		w.converge()
	}
	if err := w.s.Ready(w.t.Context(), nodeID); err != nil {
		w.t.Fatalf("the node is not ready: %v", err)
	}
}

func (w *world) row(kind string) store.ReleaseNodeStanding {
	w.t.Helper()
	r, err := w.s.q().GetNodeStanding(w.t.Context(), store.GetNodeStandingParams{NodeID: nodeID, Kind: kind})
	if err != nil {
		w.t.Fatalf("the %s: %v", kind, err)
	}
	return r
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.s.DB.Exec(w.t.Context(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func ask() Ask {
	env := registries()
	env["QITS_RELEASE_STEP"], env[daemonproto.EnvURL], env[daemonproto.EnvToken] = "exec daemon", "wss://door", secret
	env["QITS_RELEASE_IMAGE_BUILDER"] = "rootless-buildkit"
	return Ask{NodeID: nodeID, NodeName: "laptop", ContainerID: "c-1", WorkKey: "rel-a-rr-1", OwnerRef: "rel-a-rr-1-c1",
		Spec: target.Spec{Image: image1, User: User, Env: env, ProjectID: "project", Repository: "repo", GitReadOnly: true}}
}

func waits(t *testing.T, err error, why string) {
	t.Helper()
	n, ok := errors.AsType[*NotReady](err)
	if !ok || !strings.Contains(n.Why, why) {
		t.Errorf("answered %v, want NotReady with %q", err, why)
	}
}

// Without a node on the list nobody is asked anything.
func TestNoNode(t *testing.T) {
	w := newWorld(t)
	w.listed = nil
	w.converge()
	if err := w.s.startCleaning(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(w.calls) != 0 || len(w.ran) != 0 {
		t.Errorf("asked %v, ran %v", w.calls, w.ran)
	}
}

func TestStandingContainersComeUp(t *testing.T) {
	w := newWorld(t)
	waits(t, w.s.Ready(t.Context(), nodeID), "no preparer yet")
	w.converge()
	if n := w.count("put"); n != 1 {
		t.Fatalf("%d containers were requested before the keeper ran", n)
	}
	w.converge()
	w.converge()
	if err := w.s.Ready(t.Context(), nodeID); err != nil {
		t.Fatal(err)
	}
	keeper, preparer := w.row(Keeper), w.row(PreparerKind)
	k, p := w.requests[keeper.ContainerID], w.requests[preparer.ContainerID]
	wantKeeperDirs := []nodescontrol.Directory{
		{Source: workspacefill.Root, Path: workspacefill.Root},
		{Name: "go-cache", Path: "/caches/go", Cache: true},
		{Name: "releases", Path: "/legacy-releases", Cache: true},
		{Source: "/srv/qits/qits-mirror/node-git", Path: "/run/qits-node-mirror", ReadOnly: true, Create: true, Cache: true},
	}
	if k.User != "0" || k.MemoryMB != 512 || k.SwapMB != 512 || k.DropCapabilities || k.Job || !slices.Equal(k.Directories, wantKeeperDirs) {
		t.Errorf("the keeper is %s (dirs=%v)", k, k.Directories)
	}
	if len(k.Command) != 2 ||
		!strings.Contains(k.Command[1], "mkdir -p "+workspacefill.Releases) ||
		!strings.Contains(k.Command[1], "chown 0:0 "+workspacefill.Releases) ||
		!strings.Contains(k.Command[1], "chmod 0755 "+workspacefill.Releases) ||
		!strings.Contains(k.Command[1], "CACHEDIR.TAG") ||
		!strings.Contains(k.Command[1], "chown 1001:1001 /caches/go ") ||
		!strings.Contains(k.Command[1], "cd "+workspacefill.Releases) {
		t.Errorf("the keeper command does not prepare %s and /caches/go: %v", workspacefill.Releases, k.Command)
	}
	if !p.Job || p.User != "1001" || p.MemoryMB != 512 || p.SwapMB == 0 || !p.Init || !p.DropCapabilities || !p.NoNewPrivileges || p.ImageBuilds || p.Restart.Policy != "unless-stopped" ||
		len(p.Tmpfs) != 0 || p.SharedMemoryMB != 0 {
		t.Errorf("the preparer is %s", p)
	}
	wantPreparerDirs := []nodescontrol.Directory{
		{Source: Root, Path: "/work"},
		{Source: "/srv/qits/mirror/githost", Path: "/qits-node-git", ReadOnly: true},
		{Name: "go-cache", Path: "/caches/go", Cache: true},
		{Source: "/srv/qits/qits-mirror/node-git", Path: "/run/qits-node-mirror", ReadOnly: true, Create: true, Cache: true},
	}
	if !slices.Equal(p.Directories, wantPreparerDirs) {
		t.Errorf("the preparer's directories are %v, want %v", p.Directories, wantPreparerDirs)
	}
	want := nodeEnvironment()
	want["QITS_NODE_GIT_MIRROR"] = "/qits-node-git"
	want["QITS_LEASE_ID"], want["QITS_TARGET_ID"] = preparer.ContainerID, nodeID
	want["QITS_RELEASE_STEP"] = "exec /usr/local/bin/qits-release-service step-daemon"
	want[daemonproto.EnvURL], want[daemonproto.EnvPreparerSpec] = "wss://door", preparer.RequestHash
	if !maps.Equal(p.Environment, want) {
		t.Errorf("the preparer's environment is\n%v, want\n%v", p.Environment, want)
	}
	if p.Secrets[daemonproto.EnvToken] != secret+preparer.ContainerID {
		t.Error("the preparer has no token of its own")
	}
	got, err := w.s.Preparers(t.Context())
	if err != nil || !slices.Equal(got, []Preparer{{NodeID: nodeID, ContainerID: preparer.ContainerID}}) {
		t.Errorf("the preparers are %+v, %v", got, err)
	}
	puts := w.count("put")
	w.pass(time.Hour)
	w.converge()
	if w.count("put") != puts {
		t.Error("nothing changed, and a container was requested again")
	}
	if strings.Contains(w.logs.String(), secret) {
		t.Error("the log has a token")
	}
}

// exchange has another image wanted for long enough.
func (w *world) exchange() {
	w.t.Helper()
	w.image = image2
	w.converge() // wanted since now
	w.pass(settleTime)
	w.converge() // the keeper
	w.converge() // proven, and wanted for the preparer
	w.pass(settleTime)
}

func (w *world) command(state string, ago time.Duration) {
	w.t.Helper()
	at := time.Now().Add(-ago)
	w.exec(`insert into release_daemon_step (lease_id, key, state, offered_at, started_at, created_at) values ($1, 'step-1', $2, $3, $3, $3)
		on conflict (lease_id, key) do update set state = excluded.state, offered_at = excluded.offered_at, started_at = excluded.started_at, ended_at = null`,
		w.row(PreparerKind).ContainerID, state, at)
}

// The exchange of a preparer waits for the commands in it, and no command starts
// meanwhile, nor before the new one is connected (qits-5451).
func TestExchangeWaitsForCommands(t *testing.T) {
	w := newWorld(t)
	w.up()
	id := w.row(PreparerKind).ContainerID
	w.command("RUNNING", time.Minute)
	w.exchange()
	w.converge()
	p, err := w.s.Preparer(t.Context(), nodeID)
	if err != nil || !p.Replacing || !w.s.Pending(t.Context(), nodeID) || w.requests[id].Image != image1 {
		t.Fatalf("with a command: %+v, %v, image %s", p, err, w.requests[id].Image)
	}
	waits(t, w.s.Ready(t.Context(), nodeID), target.ReplacingDetail)
	waits(t, w.s.Prepare(t.Context(), ask()), target.ReplacingDetail)

	w.exec(`update release_daemon_step set ended_at = now(), state = 'EXITED'`)
	if err := w.s.Sync(t.Context()); err != nil || w.requests[id].Image != image2 {
		t.Fatalf("after the command: %v, image %s", err, w.requests[id].Image)
	}
	// The old container runs on, with its daemon, until the new one is made.
	if p, _ := w.s.Preparer(t.Context(), nodeID); !p.Replacing || p.ContainerID != id {
		t.Errorf("before the new container: %+v", p)
	}
	w.agents()
	if p, _ := w.s.Preparer(t.Context(), nodeID); p.Replacing || p.Why != "" {
		t.Errorf("with the new container: %+v", p)
	}
}

func TestWhichCommandsHoldUpAnExchange(t *testing.T) {
	for name, c := range map[string]struct {
		state string
		ago   time.Duration
		holds bool
	}{
		"runs":                             {"RUNNING", 2 * time.Hour, true},
		"runs past every limit":            {"RUNNING", 3 * time.Hour, false},
		"was offered now":                  {"OFFERED", 0, true},
		"was offered, and taken by nobody": {"OFFERED", time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.up()
			w.command(c.state, c.ago)
			w.exchange()
			w.converge()
			if held := w.requests[w.row(PreparerKind).ContainerID].Image == image1; held != c.holds {
				t.Errorf("held up is %v, want %v", held, c.holds)
			}
		})
	}
}

// An image that cannot be pulled ends the container that asked for it, so the preparer
// never asks for one that the keeper does not run.
func TestImageThatDoesNotRun(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.bad[image2] = true
	w.image = image2
	w.converge()
	w.pass(settleTime)
	w.converge()
	keeper, preparer := w.row(Keeper).ContainerID, w.row(PreparerKind).ContainerID
	if w.requests[keeper].Image != image2 {
		t.Fatal("the keeper did not try the image")
	}
	for range 4 {
		w.converge()
		w.pass(Interval)
	}
	if w.requests[keeper].Image != image1 || w.requests[preparer].Image != image1 {
		t.Errorf("the keeper has %s, the preparer %s", w.requests[keeper].Image, w.requests[preparer].Image)
	}
	if err := w.s.Ready(t.Context(), nodeID); err != nil {
		t.Errorf("the node does not work on: %v", err)
	}
	delete(w.bad, image2) // it is there now
	w.pass(failedWait)
	for range 4 {
		w.converge()
		w.pass(settleTime)
	}
	if w.requests[keeper].Image != image2 || w.requests[preparer].Image != image2 {
		t.Errorf("later the keeper has %s, the preparer %s", w.requests[keeper].Image, w.requests[preparer].Image)
	}
}

func TestExchangeWhoseAnswerIsLost(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.exchange()
	w.lose = true
	w.converge()
	if p, _ := w.s.Preparer(t.Context(), nodeID); !p.Replacing {
		t.Errorf("a command may start while nobody knows: %+v", p)
	}
	w.converge()
	if p, _ := w.s.Preparer(t.Context(), nodeID); p.Why != "" {
		t.Errorf("after asking again: %+v", p)
	}
	if g := w.containers[w.row(PreparerKind).ContainerID].Generation; g != 2 {
		t.Errorf("asking again made generation %d", g)
	}
}

func TestRefusedExchange(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.exchange()
	w.refuse["put"] = &nodescontrol.Problem{Status: 409, Code: nodescontrol.CodeNoSpace, Message: "no room"}
	w.s.Login = func(context.Context, string) (*nodescontrol.RegistryLogin, error) {
		return &nodescontrol.RegistryLogin{Username: "token", TokenID: "login-1"}, nil
	}
	var dropped []string
	w.s.DropLogin = func(_ context.Context, id string) { dropped = append(dropped, id) }
	w.converge()
	if !slices.Equal(dropped, []string{"login-1"}) {
		t.Errorf("the token of a login that nobody took is not deleted: %v", dropped)
	}
	if p, _ := w.s.Preparer(t.Context(), nodeID); p.Why != "" {
		t.Errorf("the preparer from before does not work on: %+v", p)
	}
	puts := w.count("put")
	w.converge()
	if w.count("put") != puts {
		t.Error("asked again at once")
	}
	if !strings.Contains(w.row(PreparerKind).Problem, "no room") {
		t.Errorf("the problem is %q", w.row(PreparerKind).Problem)
	}
}

func TestContainerThatEndedOrWasGivenUp(t *testing.T) {
	w := newWorld(t)
	w.up()
	id := w.row(PreparerKind).ContainerID
	w.containers[id].State = nodescontrol.StateExited
	w.converge()
	if w.count("start") != 1 {
		t.Error("a preparer that ended is not started")
	}
	w.containers[id].State = nodescontrol.StateRunning
	w.pass(refusedWait)
	w.containers[id].State = nodescontrol.StateEnding
	w.converge()
	w.converge()
	if now := w.row(PreparerKind).ContainerID; now == id || w.requests[now].Image != image1 {
		t.Errorf("after it was given up the node has %s", now)
	}
	w.containers[w.row(Keeper).ContainerID].State = nodescontrol.StateNodeAway
	puts := w.count("put")
	w.image = image2
	w.converge()
	w.pass(settleTime)
	w.converge()
	if w.count("put") != puts {
		t.Error("something was requested on a node that is away")
	}
}

func TestPrepareAndRequest(t *testing.T) {
	w := newWorld(t)
	w.up()
	if _, err := w.s.Request(t.Context(), ask()); err == nil {
		t.Error("a request without a directory")
	}
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1/git")
	r, err := w.s.Request(t.Context(), ask())
	if err != nil || r.Environment["QITS_NODE_GIT_OBJECTS"] != "" || slices.ContainsFunc(r.Directories, func(d nodescontrol.Directory) bool { return strings.Contains(d.Source, "objects") }) {
		t.Errorf("a repository that the mirror has not: %v, %v", r.Directories, err)
	}
	// The mirror has the repo now, and the builder a socket: an existing directory keeps its
	// files and the next container gets the socket, never QITS_NODE_GIT_OBJECTS.
	w.disk.seedMirror("project", "repo")
	w.builder = true
	w.disk.write(w.disk.root+"/rel-a-rr-1/fold/x", "")
	w.disk.write(w.disk.root+"/.pnpm/a/v11/files/00/x", "") // too late for this one: it works already
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1/fold/x")
	w.disk.wants(false, w.disk.root+"/rel-a-rr-1/cache")
	if r, err = w.s.Request(t.Context(), ask()); err != nil || r.Environment["QITS_NODE_GIT_OBJECTS"] != "" || slices.ContainsFunc(r.Directories, func(d nodescontrol.Directory) bool { return strings.Contains(d.Source, "objects") }) {
		t.Errorf("request container must not mount QITS_NODE_GIT_OBJECTS: %v, %v", r.Directories, err)
	}
	if !slices.Contains(r.Directories, nodescontrol.Directory{Name: "image-builder-socket", Path: "/builder", ReadOnly: true, Cache: true}) {
		t.Errorf("no socket: %v", r.Directories)
	}
	// A new release links its bare git store from the mirror at Prepare time.
	a2 := ask()
	a2.WorkKey = "rel-a-rr-2"
	if err := w.s.Prepare(t.Context(), a2); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-2/git/HEAD")
	w.disk.wants(false, w.disk.root+"/rel-a-rr-2/git/objects/info/alternates")
	w.mirrors[0].Serves = false
	w.pass(time.Minute)
	_, err = w.s.Request(t.Context(), ask())
	waits(t, err, "mirror")
	waits(t, w.s.Ready(t.Context(), nodeID), "mirror")
}

// Making takes longer than a call may: the call answers, and a later one finds it done.
func TestPrepareDoesNotBlock(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.slow = make(chan struct{})
	ended := make(chan struct{}, 10)
	w.s.Changed = func() { ended <- struct{}{} }
	begun := time.Now()
	waits(t, w.s.Prepare(t.Context(), ask()), "being made")
	if took := time.Since(begun); took > 3*time.Second {
		t.Errorf("it took %v", took)
	}
	close(w.slow)
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("nobody hears that it was made")
	}
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	if n := len(ended); n != 0 {
		t.Errorf("it is said %d times more", n)
	}
	if n := len(slices.DeleteFunc(slices.Clone(w.ran), func(k string) bool { return !strings.HasPrefix(k, "files-make") })); n != 1 {
		t.Errorf("it was made %d times", n)
	}
}

// A request ends while its node is away: its directory goes when the node is back, and
// the preparer of a node that nothing uses only after that.
func TestDirectoryOfANodeThatWasAway(t *testing.T) {
	w := newWorld(t)
	w.up()
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	marks := w.marks
	w.marks = map[string]string{}
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatalf("while the node is away: %v", err)
	}
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatalf("once more: %v", err)
	}
	waits(t, w.s.Clean(t.Context(), nodeID), "not connected")
	w.listed = nil
	w.converge()
	w.converge()
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1")
	if w.count("giveup") != 1 { // the preparer
		t.Errorf("given up: %d", w.count("giveup"))
	}
	w.marks = marks
	if err := w.s.Clean(t.Context(), nodeID); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(false, w.disk.root+"/rel-a-rr-1", w.disk.root+"/.purged/rel-a-rr-1")
	if left, _ := os.ReadDir(w.disk.root + "/.purged"); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	w.converge()
	if rows, _ := w.s.q().ListNodeStandings(t.Context()); len(rows) != 0 || w.count("giveup") != 2 {
		t.Errorf("left on the node: %v", rows)
	}
}

// A request that comes back to a node finds none of its old files, though they are not
// deleted yet, and what is deleted then is only the old directory.
func TestDirectoryOfARequestThatComesBack(t *testing.T) {
	w := newWorld(t)
	w.up()
	for i, name := range []string{"old", "new"} {
		if err := w.s.Prepare(t.Context(), ask()); err != nil {
			t.Fatal(err)
		}
		w.disk.wants(false, w.disk.root+"/rel-a-rr-1/old")
		w.disk.write(w.disk.root+"/rel-a-rr-1/"+name, "")
		if i == 0 {
			if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.s.Clean(t.Context(), nodeID); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1/new")
	if left, _ := os.ReadDir(w.disk.root + "/.purged"); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestCachesAreSweptOnceAnHour(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.disk.write(w.disk.go_+"/20261228/build/x", "")
	w.disk.write(w.disk.go_+"/20261229/build/x", "")
	sweeps := func() int {
		if err := w.s.Clean(t.Context(), nodeID); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, k := range w.ran {
			if strings.HasPrefix(k, "files-sweep") {
				n++
			}
		}
		return n
	}
	if sweeps() != 1 || sweeps() != 1 {
		t.Errorf("swept %d times at once", sweeps())
	}
	w.disk.wants(false, w.disk.go_+"/20261228")
	w.disk.wants(true, w.disk.go_+"/20261229/build/x")
	w.pass(13 * time.Hour) // 01:00 of the next day: a step from before midnight may still run
	if sweeps() != 2 {
		t.Error("not swept an hour later")
	}
	w.disk.wants(true, w.disk.go_+"/20261229")
	w.pass(2 * time.Hour)
	sweeps()
	w.disk.wants(false, w.disk.go_+"/20261229")
}

// The image builder asks this for each build: a container has the socket or not, also
// while its last build is ended.
func TestSocketOfAContainer(t *testing.T) {
	w := newWorld(t)
	w.up()
	if !w.s.Used(t.Context(), nodeID) || w.s.Used(t.Context(), "another") {
		t.Error("the node that releases use is not known")
	}
	w.exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		values ('r1', 'repo', 'project', 'r', 1, 'a-rr-1', 'fold', 'main', 'PENDING', '2026.1229.1', now(), now())`)
	w.exec(`insert into release_volume (request_id, work_key, state, target_id, due_at, created_at, updated_at) values ('r1', 'rel-a-rr-1', 'HELD', $1, now(), now(), now())`, nodeID)
	w.exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
		values ('r1', 'rel-a-rr-1-c1', 'c-1', 'i', 1, 'LIVE', now(), now())`)
	is := func(when string, socket bool) {
		t.Helper()
		if s, err := w.s.Socket(t.Context(), "c-1"); err != nil || s != socket {
			t.Errorf("%s: socket %v, %v; want %v", when, s, err, socket)
		}
	}
	is("one that has no directory here", false)
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	is("without a builder", false)
	w.builder = true
	if err := w.s.Prepare(t.Context(), ask()); err != nil {
		t.Fatal(err)
	}
	is("with a builder", true)
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	is("after its end", true)
}

func (w *world) clean() {
	w.t.Helper()
	if err := w.s.Clean(w.t.Context(), nodeID); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) prepare() {
	w.t.Helper()
	if err := w.s.Prepare(w.t.Context(), ask()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) times(key string) (n int) {
	for _, k := range w.ran {
		if strings.HasPrefix(k, key) {
			n++
		}
	}
	return n
}

// The runner of qits-system replaces its mirror under the steps of containers it does not
// know: a node takes releases only with a mirror that its agent runs.
func TestMirrorThatTheAgentDoesNotRun(t *testing.T) {
	for by, says := range map[string]string{"runner": "the runner of qits-system", "foreign": "foreign", "none": "nobody", "": "nobody"} {
		w := newWorld(t)
		w.up()
		w.mirrors[0].Reported.Manager = by
		w.pass(mirrorsFresh)
		waits(t, w.s.Ready(t.Context(), nodeID), "is run by "+says+",")
		waits(t, w.s.Prepare(t.Context(), ask()), "hand it to the node's agent first")
	}
}

// A nodes-control that takes the call and does not answer costs one short wait, not one
// for each node and look.
func TestSilentNodesControl(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.silent = true
	w.pass(mirrorsFresh)
	asked, at := w.count("mirrors"), time.Now()
	for range 5 {
		if err := w.s.Ready(t.Context(), nodeID); err != nil {
			t.Fatalf("with an answer of %s ago: %v", mirrorsFresh, err)
		}
	}
	if took, n := time.Since(at), w.count("mirrors")-asked; took > 3*time.Second || n != 1 {
		t.Errorf("five looks took %s and asked %d times", took, n)
	}
	w.pass(mirrorsOld)
	waits(t, w.s.Ready(t.Context(), nodeID), "it has not answered yet")
}

func TestAQuestionThatFailedIsNotAskedAgainAtOnce(t *testing.T) {
	w := newWorld(t)
	w.refuse["mirrors"] = errors.New("no way there")
	for range 5 {
		waits(t, w.s.Ready(t.Context(), nodeID), "no way there")
	}
	if n := w.count("mirrors"); n != 1 {
		t.Errorf("asked %d times", n)
	}
	delete(w.refuse, "mirrors")
	w.pass(mirrorsFresh)
	if _, err := w.s.mirrorOf(t.Context(), nodeID); err != nil {
		t.Errorf("later: %v", err)
	}
}

// A Prepare that began before its request left the node, and ends after Delete.
func TestALatePrepareLeavesNothing(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	w.prepare()
	w.clean()
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1") // it may still get its container
	w.listed = nil
	w.pass(forgottenAfter + time.Second)
	w.converge()
	w.clean()
	w.disk.wants(false, w.disk.root+"/rel-a-rr-1")
	w.converge()
	if rows, _ := w.s.q().ListNodeStandings(t.Context()); len(rows) != 0 {
		t.Errorf("a node that nobody uses keeps %v", rows)
	}
}

func TestADirectoryInUseIsNotForgotten(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	w.exec(`insert into release_node_volume (work_key, node_id, node_name, requires, held_at) values ('rel-a-rr-1', $1, 'laptop', '{}', now())`, nodeID)
	w.pass(30 * 24 * time.Hour)
	w.clean()
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1")
	// After its end the row stays until the request's containers are gone.
	w.exec(`update release_node_volume set left_at = now()`)
	w.clean()
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1")
}

// Its command reaches the node after everything was deleted.
func TestADirectoryMadeAfterItWasDeleted(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	late, err := w.s.q().GetNodeDirectory(t.Context(), store.GetNodeDirectoryParams{NodeID: nodeID, WorkKey: "rel-a-rr-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	w.clean()
	if err := w.s.make(t.Context(), w.row(Keeper).ContainerID, late, "project", "repo"); err == nil {
		t.Error("the directory of a request that left counts as made")
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1")
	w.pass(forgottenAfter + time.Second)
	w.clean()
	w.disk.wants(false, w.disk.root+"/rel-a-rr-1")
}

// A clean-up that looked before another one ended, and before the request came back.
func TestAnOldLookDeletesNoLiveDirectory(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	old, err := w.s.q().ListEndedNodeDirectories(t.Context(), store.ListEndedNodeDirectoriesParams{NodeID: nodeID})
	if err != nil || len(old) != 1 {
		t.Fatal(old, err)
	}
	w.clean()
	w.prepare()
	w.disk.write(w.disk.root+"/rel-a-rr-1/work", "")
	if err := w.s.delete(t.Context(), w.row(Keeper).ContainerID, old[0]); err != nil {
		t.Fatal(err)
	}
	w.disk.wants(true, w.disk.root+"/rel-a-rr-1/work")
}

// What fails is tried again after a minute, then two, four and so on, up to an hour.
func TestAFailedCleanUpWaitsLongerEachTime(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	if err := w.s.Delete(t.Context(), nodeID, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.RemoveAll(w.disk.go_), os.RemoveAll(w.disk.root+"/.purged")); err != nil {
		t.Fatal(err)
	}
	w.disk.write(w.disk.root+"/.purged", "no directory") // each move fails
	run := func(d time.Duration) {
		for range int(d / Interval) {
			w.pass(Interval)
			_ = w.s.Clean(t.Context(), nodeID)
		}
	}
	run(10 * time.Minute)
	if s, m := w.times("files-sweep"), w.times("files-move"); s != 4 || m != 4 { // at 0, 1, 3 and 7 minutes
		t.Errorf("in 10 minutes the caches were tried %d times, the directory %d times", s, m)
	}
	if err := errors.Join(os.Remove(w.disk.root+"/.purged"), os.MkdirAll(w.disk.go_, 0o755)); err != nil {
		t.Fatal(err)
	}
	run(8 * time.Minute)
	w.disk.wants(false, w.disk.root+"/rel-a-rr-1")
	if w.row(Keeper).SweptAt == nil {
		t.Error("the caches are not cleaned later")
	}
	// A keeper that is away has failed nothing.
	w.s.tried("x", &NotReady{Why: "away"})
	if w.s.pauses("x") {
		t.Error("a node that was away waits longer")
	}
}

// A lease has as much swap as memory.
func TestSwapOfARequest(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.prepare()
	w.exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		select 'r' || n, case n when 3 then 'other' else 'repo' end, 'project', 'r' || n, n, 'a-rr-' || n, 'fold', 'main', 'PENDING', '2026.1229.' || n, now(), now() from generate_series(1, 3) n`)
	w.exec(`insert into release_volume (request_id, work_key, state, target_id, due_at, created_at, updated_at) values ('r1', 'rel-a-rr-1', 'HELD', $1, now(), now(), now())`, nodeID)
	swap := func() int {
		r, err := w.s.Request(t.Context(), ask())
		if err != nil {
			t.Fatal(err)
		}
		return r.SwapMB
	}
	if got := swap(); got != 4096 {
		t.Errorf("without a step: %d", got)
	}
	w.exec(`insert into release_worktree (request_id, kind, name, path, branch, state, updated_at) values ('r2', 'FOLD', 'n', 'p', 'b', 'READY', now()), ('r3', 'FOLD', 'n', 'p', 'b', 'READY', now())`)
	w.exec(`insert into release_step_run (request_id, worktree_id, memory_mb, generation, position, phase, step, owner, sha, digest, state, created_at, updated_at)
		select request_id, id, case request_id when 'r2' then 9000 else 20000 end, 1, 1, 'BUILD', 's', 'REPO', 'x', 'x', 'SUCCEEDED', now(), now() from release_worktree`)
	if got := swap(); got != 9000 {
		t.Errorf("with a step of 9000 MB in another request of the repository: %d", got)
	}
}

func directoryOfAsk() store.GetNodeDirectoryParams {
	return store.GetNodeDirectoryParams{NodeID: nodeID, WorkKey: ask().WorkKey}
}

// Nobody hears of the end of a run: it is given up, and the next one begins (a step
// daemon that does not come to it, a disk that hangs).
func TestACommandThatDoesNotStop(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.slow = make(chan struct{})
	waits(t, w.s.Prepare(t.Context(), ask()), "it still runs")
	w.pass(commandLongest)
	waits(t, w.s.Prepare(t.Context(), ask()), "was told to stop")
	w.pass(stopWithin)
	waits(t, w.s.Prepare(t.Context(), ask()), "does not stop")
	close(w.slow)
	w.slow = nil
	w.prepare()
	if n := w.times("files-make-"); n != 2 {
		t.Errorf("it was begun %d times", n)
	}
}

// A log that a connected daemon cannot give is not asked for again and again.
func TestALogThatCannotBeRead(t *testing.T) {
	w := newWorld(t)
	w.up()
	for _, why := range []error{target.ErrLogWithheld, errors.New("the log cannot be read")} {
		w.noLog = why
		waits(t, w.s.Prepare(t.Context(), ask()), "it is run again")
		w.noLog = nil
		w.prepare()
	}
}

// A directory that cannot be made fails its step after a few minutes, with the reason, and a
// step that is run again begins to count anew (qits-5342). What is no failure does not count.
func TestADirectoryThatCannotBeMadeFailsItsStep(t *testing.T) {
	w := newWorld(t)
	w.up()
	if err := os.WriteFile(w.disk.root+"/rel-a-rr-1", []byte("no directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		var err error
		tries := 0
		for ; tries < 100; tries++ {
			if err = w.s.Prepare(t.Context(), ask()); err == nil {
				t.Fatal("it was made")
			}
			if _, waits := errors.AsType[*NotReady](err); !waits {
				break
			}
			w.pass(30 * time.Second)
		}
		failed, _ := errors.AsType[*Failed](err)
		if failed == nil || tries != 10 || !strings.Contains(failed.Why, "could not be made, 11 times since") || !strings.Contains(failed.Why, "exit code") {
			t.Errorf("round %d, after %d tries: %v", round, tries, err)
		}
	}
	// One failure long ago, and a node that was away since.
	waits(t, w.s.Prepare(t.Context(), ask()), "exit code")
	for range 40 {
		w.pass(30 * time.Second)
		mark := w.marks[w.row(Keeper).ContainerID]
		delete(w.marks, w.row(Keeper).ContainerID)
		err := w.s.Prepare(t.Context(), ask())
		w.marks[w.row(Keeper).ContainerID] = mark
		if _, ok := errors.AsType[*NotReady](err); !ok {
			t.Fatalf("while its node is away: %v", err)
		}
	}
	if err := os.Remove(w.disk.root + "/rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	w.prepare()
}

func TestARequestThatWaitsForMinutesIsInTheLog(t *testing.T) {
	w := newWorld(t)
	w.up()
	const says = "a release waits for its directory on a node for minutes"
	w.slow = make(chan struct{})
	said := func(want int, when string) {
		t.Helper()
		if err := w.s.Prepare(t.Context(), ask()); err != nil {
			waits(t, err, "") // what only runs is no failure
		}
		if n := strings.Count(w.logs.String(), says); n != want {
			t.Errorf("%s: said %d times, want %d", when, n, want)
		}
	}
	said(0, "at first")
	w.pass(2 * time.Minute)
	said(0, "after 2 minutes")
	w.pass(time.Minute)
	said(1, "after 3 minutes")
	w.pass(time.Minute)
	said(1, "a minute later")
	for range 3 {
		w.pass(3 * time.Minute)
		waits(t, w.s.Prepare(t.Context(), ask()), "still runs")
	}
	said(2, "10 minutes later")
	if !strings.Contains(w.logs.String(), "work_key=rel-a-rr-1 node=laptop") {
		t.Errorf("not said which: %s", w.logs)
	}
	close(w.slow)
	w.slow = nil
	for range 100 {
		if w.s.Prepare(t.Context(), ask()) == nil {
			break
		}
	}
	w.pass(time.Hour)
	said(2, "once it went on")
}

// A request ends while its command runs: nobody comes back for that.
func TestRunsThatNobodyWaitsForGo(t *testing.T) {
	w := newWorld(t)
	w.up()
	w.slow = make(chan struct{})
	waits(t, w.s.Prepare(t.Context(), ask()), "it still runs")
	close(w.slow)
	w.slow = nil
	left := func() (n int) {
		t.Helper()
		if err := w.s.DB.QueryRow(t.Context(), `select count(*) from release_node_command`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	w.clean()
	if left() != 1 {
		t.Errorf("%d runs", left())
	}
	w.pass(forgottenRun + time.Minute)
	w.clean()
	if left() != 0 {
		t.Errorf("%d runs are kept", left())
	}
	// And with their container.
	w.slow = make(chan struct{})
	waits(t, w.s.Prepare(t.Context(), ask()), "it still runs")
	w.containers[w.row(Keeper).ContainerID].State = nodescontrol.StateEnding
	w.converge()
	if left() != 0 {
		t.Errorf("%d runs of a container that was given up", left())
	}
	close(w.slow)
}

type runNotFoundOnce struct {
	Daemon
	keys []string
}

func (r *runNotFoundOnce) Run(ctx context.Context, containerID string, e target.Exec) (target.ExecState, error) {
	r.keys = append(r.keys, e.ID)
	if len(r.keys) == 1 {
		return target.ExecState{}, fmt.Errorf("%w: the step daemon of %s took %s and its row is gone", target.ErrNotFound, containerID, e.ID)
	}
	return r.Daemon.Run(ctx, containerID, e)
}

// When Daemon.Run reports target.ErrNotFound because another reader already read and forgot
// the run, commandRun ends the node command and command retries with a fresh run (qits-5977).
func TestCommandRetriesWhenRunReportsNotFound(t *testing.T) {
	w := newWorld(t)
	w.up()
	wrap := &runNotFoundOnce{Daemon: w}
	w.s.Daemon = wrap
	keeper := w.row(Keeper).ContainerID
	out, err := w.s.command(t.Context(), keeper, "files-make-x", "echo made", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if out != "made\n" {
		t.Fatalf("command output = %q, want %q", out, "made\n")
	}
	if len(wrap.keys) != 2 {
		t.Fatalf("Run called %d times (%v), want 2", len(wrap.keys), wrap.keys)
	}
	if wrap.keys[0] == wrap.keys[1] {
		t.Fatalf("retry reused key %q; EndNodeCommand did not clear the forgotten run", wrap.keys[0])
	}
	var left int
	if err := w.s.DB.QueryRow(t.Context(), `select count(*) from release_node_command`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d rows left in release_node_command, want 0", left)
	}
}

// Memory drift on an existing keeper is reconciled in place via SetMemory without calling Put
// or needing an image change (qits-6160). Preparers are left alone: nodehome resizes them.
func TestKeeperMemoryIsReconciledWithoutExchange(t *testing.T) {
	w := newWorld(t)
	w.up()
	keeperID, preparerID := w.row(Keeper).ContainerID, w.row(PreparerKind).ContainerID
	puts, gen := w.count("put"), w.containers[keeperID].Generation

	w.containers[keeperID].MemoryMB = 128
	w.containers[preparerID].MemoryMB = 2048
	w.converge()

	if w.containers[keeperID].MemoryMB != 512 {
		t.Errorf("keeper memory = %d, want 512", w.containers[keeperID].MemoryMB)
	}
	if w.count("memory") != 1 {
		t.Errorf("SetMemory called %d times, want 1", w.count("memory"))
	}
	if w.count("put") != puts || w.containers[keeperID].Generation != gen {
		t.Errorf("Put called during memory-only reconciliation: puts=%d (was %d), gen=%d (was %d)", w.count("put"), puts, w.containers[keeperID].Generation, gen)
	}
	if w.containers[preparerID].MemoryMB != 2048 {
		t.Errorf("preparer memory was overwritten to %d, want 2048", w.containers[preparerID].MemoryMB)
	}

	// Refusal records the problem, backs off for refusedWait, and leaves the connected keeper usable.
	w.containers[keeperID].MemoryMB = 128
	w.refuse["memory"] = &nodescontrol.Problem{Status: 409, Code: nodescontrol.CodeNoSpace, Message: "no room"}
	w.converge()
	if w.containers[keeperID].MemoryMB != 128 || !strings.Contains(w.row(Keeper).Problem, "no room") {
		t.Fatalf("after refusal: mem=%d, problem=%q", w.containers[keeperID].MemoryMB, w.row(Keeper).Problem)
	}
	if err := w.s.Ready(t.Context(), nodeID); err != nil {
		t.Errorf("connected keeper stopped serving on SetMemory refusal: %v", err)
	}
	calls := w.count("memory")
	w.converge()
	if w.count("memory") != calls {
		t.Errorf("retried SetMemory before refusedWait")
	}
	delete(w.refuse, "memory")
	w.pass(refusedWait)
	w.converge()
	if w.containers[keeperID].MemoryMB != 512 || w.row(Keeper).Problem != "" {
		t.Errorf("after recovery: mem=%d, problem=%q", w.containers[keeperID].MemoryMB, w.row(Keeper).Problem)
	}
}

// SwapMB is part of hash(req), so raising an existing keeper from 128/0 to 512/512 raises
// memory immediately via SetMemory while waiting settleTime, then exchanges via Put for SwapMB.
func TestKeeperSwapChangeTriggersExchange(t *testing.T) {
	req := KeeperOf(nodeID, image1, "status")
	withOldMem := req
	withOldMem.MemoryMB = 128
	if hash(req) != hash(withOldMem) {
		t.Fatal("MemoryMB changed hash(req)")
	}
	withOldSwap := req
	withOldSwap.SwapMB = 0
	if hash(req) == hash(withOldSwap) {
		t.Fatal("SwapMB did not change hash(req)")
	}

	w := newWorld(t)
	w.up()
	keeperID := w.row(Keeper).ContainerID
	puts, gen := w.count("put"), w.containers[keeperID].Generation

	// Simulate an existing keeper created with old 128 MiB memory and 0 MiB swap.
	oldReq := w.requests[keeperID]
	oldReq.MemoryMB, oldReq.SwapMB = 128, 0
	oldHash := hash(oldReq)
	w.requests[keeperID] = oldReq
	w.containers[keeperID].MemoryMB = 128
	w.exec(`update release_node_standing set request_hash = $1, wanted_hash = $1, wanted_since = null where container_id = $2`, oldHash, keeperID)

	// First pass: SetMemory raises memory immediately; Put waits settleTime.
	w.converge()
	if w.containers[keeperID].MemoryMB != 512 || w.count("memory") != 1 {
		t.Fatalf("during settleTime: mem=%d, memory calls=%d", w.containers[keeperID].MemoryMB, w.count("memory"))
	}
	if w.count("put") != puts || w.containers[keeperID].Generation != gen {
		t.Fatalf("exchanged before settleTime: puts=%d (was %d), gen=%d (was %d)", w.count("put"), puts, w.containers[keeperID].Generation, gen)
	}

	// After settleTime: Put exchanges the keeper with SwapMB=512 and MemoryMB=512; no extra SetMemory.
	w.pass(settleTime)
	w.converge()
	if w.count("put") != puts+1 || w.containers[keeperID].Generation != gen+1 {
		t.Fatalf("did not exchange after settleTime: puts=%d (was %d), gen=%d (was %d)", w.count("put"), puts, w.containers[keeperID].Generation, gen)
	}
	if w.count("memory") != 1 {
		t.Errorf("SetMemory called %d times, want 1", w.count("memory"))
	}
	if got := w.requests[keeperID]; got.MemoryMB != 512 || got.SwapMB != 512 {
		t.Errorf("exchanged keeper has MemoryMB=%d SwapMB=%d, want 512/512", got.MemoryMB, got.SwapMB)
	}
}
