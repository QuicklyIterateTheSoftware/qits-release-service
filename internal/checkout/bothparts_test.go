package checkout_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/releasefiles"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// Both parts of the second home together (qits-5342), as main.go wires them:
// internal/nodehome with the real internal/releasefiles, over nodes-control's stand-in.
// The scripts of the keeper run for real, on a disk of the test's for each node.

// nodesDaemons are nodes-control and the step daemons of the standing containers, as
// internal/releasefiles calls them.
type nodesDaemons struct {
	*nodehometest.NodesControl
	disk string

	mu    sync.Mutex
	ended map[string]target.ExecState
	// texts are the logs. A forgotten command has none, and never runs again.
	texts map[string]string
}

func (d *nodesDaemons) Mirrors(context.Context) (out []nodescontrol.Mirror, err error) {
	err = json.Unmarshal([]byte("["+mirrorOf("target-1")+","+mirrorOf("target-2")+"]"), &out)
	return out, err
}

func mirrorOf(node string) string {
	return `{"node": {"id": "` + node + `", "target": "` + node + `"}, "serves": true, "reported": {"manager": "agent", "statusVolume": "status", "directory": "/srv/qits/mirror/githost",
		"addresses": {"git": "http://mirror/git/", "packages": "http://mirror/artifacts/registry/", "images": "http://mirror:81"}}}`
}

func (d *nodesDaemons) Start(ctx context.Context, id string) (nodescontrol.Container, error) {
	c, _, err := d.Container(ctx, id)
	return c, err
}

func (d *nodesDaemons) BuilderEnv(context.Context, string) (env, secrets map[string]string, _ error) {
	return map[string]string{daemonproto.EnvURL: "wss://door"}, map[string]string{daemonproto.EnvToken: "tok"}, nil
}

func (d *nodesDaemons) DaemonSpec(id string) (string, bool) {
	if !slices.Contains(d.Live(), id) {
		return "", false
	}
	return d.Request(id).Environment[daemonproto.EnvPreparerSpec], true
}

func (d *nodesDaemons) root(node string) string { return filepath.Join(d.disk, node, "releases") }

func (d *nodesDaemons) Run(_ context.Context, id string, e target.Exec) (target.ExecState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.ended[e.ID]; ok {
		return st, nil
	}
	node := d.Request(id).Node
	cmd := exec.Command("bash", "-c", e.Script)
	cmd.Dir, cmd.Env = "/", os.Environ()
	for k, v := range e.Env {
		switch k {
		case "QITS_FILES_ROOT":
			v = d.root(node)
		case "QITS_FILES_GO":
			v = filepath.Join(d.disk, node, "go")
		case "QITS_FILES_USER":
			v = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
		}
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	st := target.ExecState{ID: e.ID, State: target.ExecExited, ExitCode: new(0)}
	if err != nil {
		st.ExitCode = new(1)
	}
	d.ended[e.ID], d.texts[e.ID] = st, string(out)
	return st, nil
}

func (d *nodesDaemons) State(_ context.Context, _, key string) (target.ExecState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ended[key], nil
}

func (d *nodesDaemons) Log(_ context.Context, _, key, _ string) (target.LogPage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	text, ok := d.texts[key]
	if !ok {
		return target.LogPage{}, fmt.Errorf("%w: the step daemon holds no log of %s", target.ErrNotFound, key)
	}
	return target.LogPage{Text: text}, nil
}

func (d *nodesDaemons) Cancel(context.Context, string, string) error { return nil }

func (d *nodesDaemons) ForgetCommand(_ context.Context, _, key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.texts, key)
}

func (d *nodesDaemons) ForgetBuilder(context.Context, string) error { return nil }

// bothParts is useNodes with the real files, and an empty list.
func (f *fixture) bothParts() (*atNodesControl, *nodesDaemons) {
	f.t.Helper()
	n := f.useNodes(20000)
	n.own = &targettest.Fake{Volume: n.boxes.Volume, Env: n.boxes.Env, Tmp: f.t.TempDir()}
	f.t.Cleanup(n.own.Stop)
	n.list()
	for _, id := range []string{"target-1", "target-2"} {
		if _, err := n.api.GiveUp(f.ctx, "preparer-"+id); err != nil {
			f.t.Fatal(err)
		}
	}
	n.api.Sweep()
	d := &nodesDaemons{NodesControl: n.api, disk: f.t.TempDir(), ended: map[string]target.ExecState{}, texts: map[string]string{}}
	for _, id := range []string{"target-1", "target-2"} {
		for _, dir := range []string{d.root(id), filepath.Join(d.disk, id, "go")} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	n.wire(d)
	return n, d
}

func (n *atNodesControl) wire(d *nodesDaemons) {
	n.real = &releasefiles.Service{DB: n.f.s.DB, Containers: d, Daemon: d, Nodes: n.home, Registry: "registry.example.test",
		Image:  func(context.Context) (string, error) { return "registry.example.test/tools@sha256:1", nil },
		Logger: n.f.s.Log, Now: n.clock.now}
	n.home.Files = n.real
}

// lookAtFiles is a look of internal/releasefiles (Run): each node with a keeper is cleaned.
func (n *atNodesControl) lookAtFiles() {
	n.f.t.Helper()
	if err := n.real.Converge(n.f.ctx, nil); err != nil {
		n.f.t.Fatal(err)
	}
	rows, err := n.f.q.ListNodeStandings(n.f.ctx)
	if err != nil {
		n.f.t.Fatal(err)
	}
	for _, r := range rows {
		if _, connected := n.real.Daemon.DaemonSpec(r.ContainerID); r.Kind != releasefiles.Keeper || !connected {
			continue
		}
		if err := n.real.Clean(n.f.ctx, r.NodeID); err != nil {
			n.f.t.Fatal(err)
		}
	}
}

// use lists a node, and waits until it takes requests; until then they go to leases.
func (n *atNodesControl) use(node string) {
	n.f.t.Helper()
	n.list(node)
	for range 5 {
		n.look()
	}
	if err := n.real.Ready(n.f.ctx, node); err != nil {
		n.f.t.Fatal(err)
	}
}

// crash puts a new process in the place of this one: it knows what is in the database.
func (n *atNodesControl) crash(d *nodesDaemons) {
	releases, old := n.f.s.Releases, n.home
	n.f.restart()
	n.home = &nodehome.Service{DB: old.DB, QitsSystem: old.QitsSystem, Leases: old.Leases, API: old.API, Logger: old.Logger, Now: old.Now,
		Subject: old.Subject, TypicalMB: old.TypicalMB}
	n.wire(d)
	n.mu.Lock()
	n.Containers = n.home.Containers()
	n.mu.Unlock()
	n.f.s.Releases, n.f.s.System = releases, n.home.System()
	n.f.s.UsePipeline(n, 2)
}

// here is what a node has below its root, but for what is empty.
func (d *nodesDaemons) here(t *testing.T, node string) (out []string) {
	t.Helper()
	entries, err := os.ReadDir(d.root(node))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

// publishing has the store take what is published: the file says how often, and the publish
// goes on once gate is there.
func (f *fixture) publishing() (begun, gate string) {
	f.t.Helper()
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = f.t.TempDir()
	begun, gate = filepath.Join(f.sys.shim, "begun"), filepath.Join(f.sys.shim, "go")
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n  echo published >> " + begun + "; while [ ! -f " + gate + " ]; do sleep 0.05; done\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(f.t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return begun, gate
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

const buildAndTest = `build:
  - name: fetch
    memory: 1
    timeout: 60
    script: |
      echo fetch >> "%[1]s"
      while [ ! -f "%[1]s.go" ]; do sleep 0.05; done
  - name: build
    memory: 100
    script: echo build >> "%[1]s"
  - name: test
    memory: 100
    script: echo test >> "%[1]s"
`

// A release goes from its checkout over build and test to what it publishes, all of it at
// nodes-control. The process ends while a step runs and once more while it publishes: the
// next one goes on, and nothing runs or is published twice.
func TestAReleaseThroughBothParts(t *testing.T) { releaseThroughBothParts(t, false) }

// The same while qits-system answers nothing, from before the request to after its end
// (qits-5960).
func TestAReleaseWithoutQitsSystem(t *testing.T) { releaseThroughBothParts(t, true) }

func releaseThroughBothParts(t *testing.T, silent bool) {
	f := newFixture(t)
	begun, gate := f.publishing()
	n, d := f.bothParts()
	n.silent.Store(silent)
	n.use("target-1")
	ran := filepath.Join(t.TempDir(), "ran")
	f.repo.Commit("main", ".config/qits/release-steps.yml", fmt.Sprintf(buildAndTest, ran))
	f.repo.Commit("main", ".config/qits/release.yml", goRelease)
	f.repo.Commit("main", "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	r, sha := f.folded()
	key := "rel-" + strings.ToLower(r.QualifiedID)
	n.until("fetch runs", func() bool { _, err := os.Stat(ran); return err == nil })
	if got := d.here(t, "target-1"); !slices.Equal(got, []string{key}) {
		t.Errorf("the node has %q", got)
	}
	n.crash(d)
	touch(t, ran+".go")
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
	if b, _ := os.ReadFile(ran); string(b) != "fetch\nbuild\ntest\n" {
		t.Errorf("ran %q", b)
	}

	f.setState(r.ID, requests.Released, nil)
	r = f.request(r.ID)
	rel := f.released(r, sha, true)
	publish := func() requests.PublishOutcome {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	n.until("the publish runs", func() bool { publish(); _, err := os.Stat(begun); return err == nil })
	n.crash(d)
	touch(t, gate)
	var out requests.PublishOutcome
	n.until("the publish phase ends", func() bool { out = publish(); return out.State != requests.PhasePending })
	if out.State != requests.PhasePassed || len(out.Published) != 1 || n.nodeOf(r.ID) != "target-1" {
		t.Fatalf("on %s: %+v\n%s", n.nodeOf(r.ID), out, f.describe())
	}
	if b, _ := os.ReadFile(begun); string(b) != "published\n" {
		t.Errorf("the store heard %q", b)
	}
	if len(f.sys.holds) != 0 {
		t.Errorf("qits-system held %q", f.sys.holds)
	}
	noExecTwice(t, n.own)
	if ran := n.boxes.Ran(); len(ran) != 0 {
		t.Errorf("%d commands ran in leases", len(ran))
	}

	// Its end leaves the standing containers of the node, and off the list not even them.
	f.setState(r.ID, requests.Withdrawn, nil)
	n.until("its end", func() bool {
		n.clock.add(time.Minute)
		return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateReleased.String() && len(n.api.Live()) == 2 && len(d.here(t, "target-1")) == 0
	})
	n.list()
	n.until("the node is left alone", func() bool { n.clock.add(time.Minute); n.api.Sweep(); return len(n.api.Live()) == 0 })
}

// With an empty list a release runs in its lease as before: nodes-control is not asked
// once, and nothing is written for it.
func TestAnEmptyListAsksNodesControlNothing(t *testing.T) {
	f := newFixture(t)
	n, d := f.bothParts()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	before := len(n.api.Calls())
	r, _ := f.folded()
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
	if calls := n.api.Calls()[before:]; len(calls) != 0 {
		t.Errorf("nodes-control was asked %q", calls)
	}
	if len(f.sys.holds) != 1 {
		t.Errorf("qits-system held %q", f.sys.holds)
	}
	for _, table := range []string{"release_node", "release_node_volume", "release_node_container", "release_node_memory", "release_node_directory", "release_node_standing"} {
		var rows int
		if err := f.s.DB.QueryRow(f.ctx, "select count(*) from "+table).Scan(&rows); err != nil || rows != 0 {
			t.Errorf("%s has %d rows, %v", table, rows, err)
		}
	}
	if got := append(d.here(t, "target-1"), d.here(t, "target-2")...); len(got) != 0 {
		t.Errorf("the nodes have %q", got)
	}
}

// `placement-nodes clear` while a release runs: that one ends where it is, a new one goes to
// a lease, and then the node has nothing of this service any more.
func TestAClearedListThroughBothParts(t *testing.T) {
	f := newFixture(t)
	n, d := f.bothParts()
	n.use("target-1")
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"))
	first, _ := f.folded()
	n.until("fetch runs", f.stepIs(first.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	n.list()
	second, _ := f.folded()
	n.until("the second one runs", f.stepIs(second.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	touch(t, gate)
	n.until("both are ready", func() bool { return f.all(first.ID, checkout.Ready)() && f.all(second.ID, checkout.Ready)() })
	if len(f.sys.holds) != 1 || f.sys.holds[0] != f.view(second.ID).Volume.WorkKey {
		t.Errorf("qits-system held %q", f.sys.holds)
	}
	for _, r := range []store.ReleaseRequest{first, second} {
		f.setState(r.ID, requests.Withdrawn, nil)
	}
	n.until("the node is left alone", func() bool {
		n.clock.add(time.Minute)
		n.api.Sweep()
		return len(n.api.Live()) == 0 && len(d.here(t, "target-1")) == 0
	})
}

// prepared are the commands of a home's preparer, and how many of them name the work key.
func prepared(home *targettest.Fake, key string) (all, of int) {
	for _, r := range home.Ran() {
		if r.Preparer {
			all++
			if strings.Contains(fmt.Sprint(r.Script, r.Workdir, r.Env), key) {
				of++
			}
		}
	}
	return all, of
}

// A node has two preparers while its requests move over: one of the leases, one at
// nodes-control. Each request keeps to that of its home, also for what comes after the list
// was cleared, and also in a new process.
func TestTwoPreparersOnANode(t *testing.T) {
	f := newFixture(t)
	_, gate := f.publishing()
	touch(t, gate)
	n, d := f.bothParts()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.repo.Commit("main", ".config/qits/release.yml", goRelease)
	f.repo.Commit("main", "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	inLease, leaseSha := f.folded()
	n.until("the one in a lease is ready", f.all(inLease.ID, checkout.Ready))
	n.use("target-1")
	f.repo.Commit("main", "golib/y.go", "package x\n")
	atNodes, nodeSha := f.folded()
	n.until("the one at nodes-control is ready", f.all(atNodes.ID, checkout.Ready))
	if a, b := n.nodeOf(inLease.ID), n.nodeOf(atNodes.ID); a != "target-1" || b != "target-1" {
		t.Fatalf("they are on %q and %q", a, b)
	}
	lease, node := "rel-"+strings.ToLower(inLease.QualifiedID), "rel-"+strings.ToLower(atNodes.QualifiedID)
	check := func(when string) (inLeases, atNodesControl int) {
		t.Helper()
		all, of := prepared(n.boxes, lease)
		if all == 0 || of != all {
			t.Errorf("%s: the leases' preparer ran %d commands, %d of its request", when, all, of)
		}
		own, ownOf := prepared(n.own, node)
		if own == 0 || ownOf != own {
			t.Errorf("%s: nodes-control's preparer ran %d commands, %d of its request", when, own, ownOf)
		}
		return all, own
	}
	leases, nodes := check("both on the node")

	publish := func(r store.ReleaseRequest, sha string) {
		f.setState(r.ID, requests.Released, nil)
		r = f.request(r.ID)
		gitserver.Git(t, f.repo.Bare(), "tag", "-f", relVersion, sha) // both have the version of the test
		rel := f.released(r, sha, false)
		var out requests.PublishOutcome
		n.until(r.QualifiedID+" is published", func() bool {
			var err error
			if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
				t.Fatal(err)
			}
			return out.State != requests.PhasePending
		})
		if out.State != requests.PhasePassed {
			t.Errorf("%s: %+v", r.QualifiedID, out)
		}
	}
	n.list()
	n.crash(d)
	publish(atNodes, nodeSha)
	if l, m := check("after the list was cleared"); l != leases || m == nodes {
		t.Errorf("the publish of the one at nodes-control: %d more commands in the leases' preparer, %d in its own", l-leases, m-nodes)
	}
	// The other way round: the node is on the list, and the request in a lease goes on there.
	n.use("target-1")
	_, nodes = check("before the second publish")
	publish(inLease, leaseSha)
	if l, m := check("after the second publish"); l == leases || m != nodes {
		t.Errorf("the publish of the one in a lease: %d more commands in its preparer, %d in that of nodes-control", l-leases, m-nodes)
	}
}
