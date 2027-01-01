package checkout_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
	"qits.wohlben.eu/qits-release-service/internal/testkit/memtmp"
	"qits.wohlben.eu/qits-release-service/internal/testkit/steptmp"
)

// TestMain removes the service binary binDir built: it is 37 MB, and
// every run left one in the temp directory. It runs at most
// fixturesAtOnce tests at once, unless -test.parallel says otherwise.
func TestMain(m *testing.M) {
	flag.Parse()
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == "test.parallel" })
	if !given {
		_ = flag.Set("test.parallel", strconv.Itoa(min(fixturesAtOnce, runtime.GOMAXPROCS(0))))
	}
	remove := memtmp.Use()
	buildBin()
	testkit.Main(m, remove, func() {
		if bin != "" {
			_ = os.RemoveAll(bin)
		}
	})
}

// gitGithost answers the checkout's githost reads from a real repository
// of the git server: files at a commit, a branch's head, and the files two
// commits differ in.
type gitGithost struct {
	repo *gitserver.Repo
	// siblings are the project's other repositories, by githost id.
	siblings       map[string]sibling
	archetype      string
	t              testing.TB
	mu             sync.Mutex
	down           bool
	submoduleReads int
	// truncated makes every list of changes cut off.
	truncated bool
	reads     int
	// intros are the introductions answered by "<repoID> <path>"
	// (qits-3721), introReads each read as "<repoID> <rev> <path>".
	intros     map[string]githost.Introductions
	introReads []string
}

// Introductions answers the introductions set for the repository's pact
// file, ErrNotFound for any other.
func (g *gitGithost) Introductions(_ context.Context, repoID, rev, path string) (githost.Introductions, error) {
	if err := g.fail(); err != nil {
		return githost.Introductions{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.introReads = append(g.introReads, repoID+" "+rev+" "+path)
	in, ok := g.intros[repoID+" "+path]
	if !ok {
		return in, githost.ErrNotFound
	}
	return in, nil
}

func (g *gitGithost) fail() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	if g.down {
		return errors.New("githost: connection refused")
	}
	return nil
}

func (g *gitGithost) setDown(on bool) {
	g.mu.Lock()
	g.down = on
	g.mu.Unlock()
}

// sibling is another repository of the project on the git server.
type sibling struct {
	name     string
	repo     *gitserver.Repo
	archived bool
}

func (g *gitGithost) git(args ...string) (string, error) {
	return g.gitIn("", args...)
}

// gitIn runs git in the repository repoID: a sibling's, else the one.
func (g *gitGithost) gitIn(repoID string, args ...string) (string, error) {
	bare := g.repo.Bare()
	g.mu.Lock()
	if sib, ok := g.siblings[repoID]; ok {
		bare = sib.repo.Bare()
	}
	g.mu.Unlock()
	cmd := exec.Command("git", append([]string{"-C", bare}, args...)...)
	cmd.Env = gitserver.Env(g.t)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (g *gitGithost) File(_ context.Context, repoID, rev, path string) (string, error) {
	if err := g.fail(); err != nil {
		return "", err
	}
	out, err := g.gitIn(repoID, "show", rev+":"+path)
	if err != nil {
		return "", githost.ErrNotFound
	}
	return out + "\n", nil
}

func (g *gitGithost) Branch(_ context.Context, repoID, name string) (githost.Branch, error) {
	if err := g.fail(); err != nil {
		return githost.Branch{}, err
	}
	sha, err := g.gitIn(repoID, "rev-parse", "--verify", "--quiet", "refs/heads/"+name)
	if err != nil {
		return githost.Branch{}, githost.ErrNotFound
	}
	return githost.Branch{Ref: "refs/heads/" + name, SHA: sha}, nil
}

func (g *gitGithost) Changes(_ context.Context, _, commit, base string) (githost.Changes, error) {
	if err := g.fail(); err != nil {
		return githost.Changes{}, err
	}
	var c githost.Changes
	if base == githost.EmptyTree {
		out, err := g.git("ls-tree", "-r", commit)
		if err != nil {
			return c, err
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			meta, p, _ := strings.Cut(line, "\t")
			f := strings.Fields(meta)
			c.Files = append(c.Files, githost.FileChange{Path: p, NewMode: &f[0], NewSha: &f[2]})
		}
		c.Total = len(c.Files)
		return c, nil
	}
	out, err := g.git("diff", "--name-only", base, commit)
	if err != nil {
		return githost.Changes{}, err
	}
	for _, p := range strings.Fields(out) {
		c.Files = append(c.Files, githost.FileChange{Path: p})
	}
	c.Total, c.Truncated = len(c.Files), g.truncated
	return c, nil
}

// ChangesFrom is the rest of the one listing Changes answers.
func (g *gitGithost) ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (githost.Changes, error) {
	c, err := g.Changes(ctx, repoID, commit, base)
	c.Files = c.Files[min(offset, len(c.Files)):]
	return c, err
}

// ProjectRepositories answers the one repository, qits-x, as repo-1.
func (g *gitGithost) ProjectRepositories(context.Context, string) ([]githost.Repository, error) {
	if err := g.fail(); err != nil {
		return nil, err
	}
	name := "qits-x"
	g.mu.Lock()
	defer g.mu.Unlock()
	var arch *string
	if g.archetype != "" {
		a := g.archetype
		arch = &a
	}
	out := []githost.Repository{{ID: "repo-old", Name: &name, Archived: true}, {ID: "repo-1", Name: &name, Archetype: arch}}
	for _, id := range slices.Sorted(maps.Keys(g.siblings)) {
		out = append(out, githost.Repository{ID: id, Name: &[]string{g.siblings[id].name}[0], Archived: g.siblings[id].archived})
	}
	return out, nil
}

// Submodule answers the gitlink at path, read against the empty tree as
// the githost does: the pin, or none where path holds no gitlink.
func (g *gitGithost) Submodule(_ context.Context, repoID, commit, base, path string) (githost.Submodule, error) {
	if err := g.fail(); err != nil {
		return githost.Submodule{}, err
	}
	if base != githost.EmptyTree {
		g.t.Errorf("the submodule read is against %s, not the empty tree", base)
	}
	g.mu.Lock()
	g.submoduleReads++
	g.mu.Unlock()
	out, err := g.gitIn(repoID, "ls-tree", commit, "--", path)
	if err != nil {
		return githost.Submodule{}, err
	}
	sm := githost.Submodule{Path: path, Commits: []githost.Commit{}, Files: []githost.FileChange{}}
	if f := strings.Fields(out); len(f) >= 3 && f[0] == "160000" {
		sm.NewSha = &f[2]
	}
	return sm, nil
}

// Tags answers the repository's tags.
func (g *gitGithost) Tags(_ context.Context, repoID string) ([]string, error) {
	if err := g.fail(); err != nil {
		return nil, err
	}
	out, err := g.gitIn(repoID, "tag", "--list")
	return strings.Fields(out), err
}

// fakeSystem is qits-system for the tests. Each refusal can be set; with
// run set, a lease runs its step at once as the runner would: bash with
// the step's environment, /workspace moved to the volume directory.
type fakeSystem struct {
	t           testing.TB
	mu          sync.Mutex
	run         bool
	volume      string
	volumesRoot string
	volumes     map[string]string
	volumesBase string
	volumesGen  int
	tmp         string
	caFile      string
	// noCgroup is an empty directory: no cgroup, no /proc (stepEnv).
	noCgroup string

	holdErr, releaseErr, startErr, stepErr, endErr, findErr, logErr error
	// astray is how many asks after a held one name another target (qits-4940).
	astray int
	// readLog, when set, is what a read of lease id's whole log answers.
	readLog func(id, log string) (string, error)
	// existing makes StartStep answer LEASE_EXISTS once, with the lease
	// made: its answer was lost.
	existing bool
	// answer, when set, is what StartStep answers once it made an image
	// build's lease: an error is an answer that never came (qits-4733).
	answer func() error
	// hide makes FindStep and Step not see a lease.
	hide bool
	// inUse refuses to purge a volume a lease on its key still uses (not
	// ENDING or ENDED), as qits-system does (qits-3998).
	inUse bool
	// ending is how many more purges are refused because the request's
	// container still ends, purging how many more holds of a volume let go
	// are refused because its runner still purges it (qits-4373).
	ending, purging int
	// shim is a directory put first on a step's PATH.
	shim string

	holds, releases []string
	// checks are the holds of a key already held: an owner asking whether
	// qits-system still holds it (qits-3962).
	checks []string
	// held, lost and moved are the keys held, lost with their target, and
	// held anew on target-2 (lose).
	held, lost, moved map[string]bool
	// on is the target each key's volume was last held on by name
	// (qits-3964); rooms answers Room, nil none.
	on    map[string]string
	rooms func() []system.Room
	// named are the targets the holds named, in order ("" for none).
	named []string
	// places is how many requests each node takes (qits-4022), as
	// qits-system's requestsAtOnce bounds it: a hold that names a node at
	// its bound is refused unless forced, one that names none goes to the
	// first node with a free place, and with none answers ErrTargetsBusy.
	// A node missing from it, or a nil map, is not bounded. forced are the
	// keys held by force; mostOn is the most requests each node held at once.
	places map[string]int
	// refusals counts the holds that found no place, and roomReads the
	// reads of Room; refused, when set, runs after each refusal, locked.
	refusals, roomReads int
	refused             func()
	// reports are the capabilities each node reports (qits-4173), nil
	// none; requires are what each hold asked, by key. A hold that requires
	// a capability goes only on a node that reports it: one named that
	// does not is refused, and with none the hold answers a
	// *system.CapabilityError.
	reports  map[string][]string
	requires map[string][]string
	forced   []string
	mostOn   map[string]int
	started  []system.StepLease
	leases   map[string]*system.Lease
	order    []string
	ended    map[string]string
	// ends counts the calls that ended each lease.
	ends          map[string]int
	logs          map[string]string
	pages         map[string][]system.LogPage
	logReads      []string
	running, most int
	// stores and storesMost count the checkout-phase steps that run at
	// once, as the runner would run them.
	stores, storesMost int
	// steps counts the step processes still running; procs are they, by
	// lease; closed refuses new ones once the test ends.
	steps  sync.WaitGroup
	procs  map[string]*exec.Cmd
	closed bool
	n      int
}

var (
	binOnce sync.Once
	bin     string
	binErr  error
)

// buildBin builds this service's binary, once per test run, before any test
// starts: a test's deadline never counts the build, which takes a minute on
// a loaded node with a cold cache (qrels-rr-182).
func buildBin() {
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "qits-release-bin-")
		if err != nil {
			binErr = err
			return
		}
		out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "qits-release-service"), "qits.wohlben.eu/qits-release-service").CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
		bin = dir
	})
}

// binDir is a directory holding this service's binary: the lockfile origin
// check runs it in a step.
func binDir(t testing.TB) string {
	buildBin()
	if binErr != nil {
		t.Fatal(binErr)
	}
	return bin
}

// gates lets every build start, unless hold says why not, and counts the
// evaluations.
type gates struct {
	mu        sync.Mutex
	hold      string
	err       error
	evaluated int
	// approval: every fold passed its build and waits for an approval not
	// given yet (AwaitsApproval).
	approval bool
}

func (g *gates) AwaitsApproval(context.Context, string, string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.approval, nil
}

func (g *gates) MayBuild(context.Context, string, string) (bool, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hold == "", g.hold, g.err
}

func (g *gates) EvaluateAll(context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.evaluated++
	return nil
}

// builtins runs every builtin step and passes it, unless the step's name
// is in fail (it fails), owed (not run here) or broken (cannot run now).
func newSystem(t testing.TB) *fakeSystem {
	return &fakeSystem{t: t, leases: map[string]*system.Lease{}, ended: map[string]string{}, ends: map[string]int{}, logs: map[string]string{}}
}

func (f *fakeSystem) HoldVolume(ctx context.Context, key string, requires []string) (system.Volume, error) {
	return f.HoldVolumeOn(ctx, key, "", false, requires)
}

// reportsAll says whether target reports every capability of requires.
// Locked by the caller.
func (f *fakeSystem) reportsAll(target string, requires []string) bool {
	for _, c := range requires {
		if !slices.Contains(f.reports[target], c) {
			return false
		}
	}
	return true
}

// unbounded is the requests a node not in places takes.
const unbounded = 1000

// placesLeft is how many more requests target takes (places less the keys
// held there). Locked by the caller.
func (f *fakeSystem) placesLeft(target string) int {
	limit, ok := f.places[target]
	if !ok {
		return unbounded
	}
	for key := range f.held {
		if f.heldVolume(key).TargetID == target {
			limit--
		}
	}
	return limit
}

// occupy holds n requests of others on target: they take its places.
func (f *fakeSystem) occupy(target string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held == nil {
		f.held = map[string]bool{}
	}
	if f.on == nil {
		f.on = map[string]string{}
	}
	for i := range n {
		key := fmt.Sprintf("rel-other-%s-%d", target, i)
		f.held[key], f.on[key] = true, target
	}
}

// free lets one request of others on target go.
func (f *fakeSystem) free(target string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.held {
		if strings.HasPrefix(key, "rel-other-"+target+"-") {
			delete(f.held, key)
			return
		}
	}
}

func (f *fakeSystem) HoldVolumeOn(_ context.Context, key, target string, force bool, requires []string) (system.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.purging > 0 && !f.held[key] && slices.Contains(f.releases, key) {
		f.purging--
		return system.Volume{}, system.Refusal("holdWorkVolume", 409, "WORK_VOLUME_IN_USE")
	}
	if f.requires == nil {
		f.requires = map[string][]string{}
	}
	f.requires[key] = requires
	if len(requires) > 0 && !f.held[key] && !f.lost[key] {
		if target != "" && !f.reportsAll(target, requires) {
			f.named = append(f.named, target)
			return system.Volume{}, &system.CapabilityError{Requires: requires, Target: target}
		}
		if target == "" && !slices.ContainsFunc([]string{"target-1", "target-2", "target-3"}, func(n string) bool { return f.reportsAll(n, requires) }) {
			return system.Volume{}, &system.CapabilityError{Requires: requires}
		}
	}
	if target != "" && !f.held[key] && !f.lost[key] {
		f.named = append(f.named, target)
		if target == "gone" {
			return system.Volume{}, system.Refusal("holdWorkVolume", 409, system.CodeTargetUnavailable)
		}
		if f.places != nil && !force && f.placesLeft(target) <= 0 {
			// qits-4022: a named hold is bounded like a new request.
			return system.Volume{}, system.Refusal("holdWorkVolume", 409, system.CodeTargetUnavailable)
		}
		if force {
			f.forced = append(f.forced, key)
		}
		if f.on == nil {
			f.on = map[string]string{}
		}
		f.on[key] = target
	}
	if target == "" && !f.held[key] && !f.lost[key] {
		delete(f.on, key)
		if f.places != nil {
			placed := ""
			for _, n := range []string{"target-1", "target-2", "target-3"} {
				if f.placesLeft(n) > 0 && f.reportsAll(n, requires) {
					placed = n
					break
				}
			}
			if placed == "" {
				f.refusals++
				if f.refused != nil {
					f.refused()
				}
				return system.Volume{}, system.ErrTargetsBusy
			}
			if f.on == nil {
				f.on = map[string]string{}
			}
			f.on[key] = placed
		} else if len(requires) > 0 {
			// The first node that reports what it requires.
			if f.on == nil {
				f.on = map[string]string{}
			}
			for _, n := range []string{"target-3", "target-2", "target-1"} {
				if f.reportsAll(n, requires) {
					f.on[key] = n
				}
			}
		}
	}
	if f.lost[key] {
		return system.Volume{}, system.Refusal("holdWorkVolume", 409, system.CodeVolumeLost)
	}
	if f.held[key] && f.holdErr == nil {
		// Asked again whether it is held (qits-3962): no new hold.
		f.checks = append(f.checks, key)
		if f.astray > 0 {
			f.astray--
			return system.Volume{WorkKey: key, TargetID: "target-3", VolumeName: f.heldVolume(key).VolumeName}, nil
		}
		return f.answered(key)
	}
	f.holds = append(f.holds, key)
	if f.holdErr != nil {
		return system.Volume{}, f.holdErr
	}
	if f.held == nil {
		f.held = map[string]bool{}
	}
	f.held[key] = true
	if f.places != nil {
		if f.mostOn == nil {
			f.mostOn = map[string]int{}
		}
		on := f.heldVolume(key).TargetID
		if held := f.places[on] - f.placesLeft(on); held > f.mostOn[on] {
			f.mostOn[on] = held
		}
	}
	return f.answered(key)
}

// answered is qits-system's answer for a volume it holds, as the client
// reads it. Locked by the caller.
func (f *fakeSystem) answered(key string) (system.Volume, error) {
	return f.heldVolume(key), nil
}

// heldVolume is the volume qits-system holds for key: on target-2 once the
// key's volume was lost with target-1 (lose).
func (f *fakeSystem) heldVolume(key string) system.Volume {
	if t := f.on[key]; t != "" {
		return system.Volume{WorkKey: key, TargetID: t, VolumeName: "qits-work-" + key + "-" + t}
	}
	if f.moved[key] {
		return system.Volume{WorkKey: key, TargetID: "target-2", VolumeName: "qits-work-" + key + "-2"}
	}
	return system.Volume{WorkKey: key, TargetID: "target-1", VolumeName: "qits-work-" + key}
}

// lose loses key's volume with its offline target, as qits-system does
// (qits-3962): every live lease of it ends, a hold is refused
// WORK_VOLUME_LOST until the owner purges it, and the next hold places it
// on target-2.
func (f *fakeSystem) lose(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lost == nil {
		f.lost, f.moved = map[string]bool{}, map[string]bool{}
	}
	f.lost[key] = true
	delete(f.held, key)
	for _, id := range f.order {
		if l := f.leases[id]; l.WorkKey == key && l.State != system.Ended {
			l.State, l.Detail = system.Ended, "lost: the target went offline"
			// What ran there is gone with the node.
			if cmd := f.procs[id]; cmd != nil && cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	}
}

// Room answers rooms, as qits-system's capacity read (qits-3964), with
// the requests each node takes by places (qits-4022). Without rooms every
// node has no MB free.
func (f *fakeSystem) Room(context.Context) ([]system.Room, error) {
	f.mu.Lock()
	f.roomReads++
	rooms := f.rooms
	f.mu.Unlock()
	var out []system.Room
	if rooms == nil {
		for _, n := range []string{"target-1", "target-2", "target-3"} {
			out = append(out, system.Room{TargetID: n, Name: n})
		}
	} else {
		out = rooms()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range out {
		out[i].RequestsFree = max(0, f.placesLeft(out[i].TargetID))
		if limit, ok := f.places[out[i].TargetID]; ok {
			out[i].Provisioned = limit - f.placesLeft(out[i].TargetID)
		}
		if out[i].Away != "" {
			out[i].RequestsFree = 0
		}
	}
	return out, nil
}

func (f *fakeSystem) ReleaseVolume(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, key)
	if f.inUse {
		for _, l := range f.leases {
			if l.WorkKey == key && l.State != system.Ending && l.State != system.Ended {
				return system.Refusal("purgeWorkVolume", 409, "WORK_VOLUME_IN_USE")
			}
		}
	}
	if f.ending > 0 {
		f.ending--
		return system.Refusal("purgeWorkVolume", 409, "WORK_VOLUME_IN_USE")
	}
	if f.releaseErr == nil {
		delete(f.held, key)
		if f.lost[key] {
			delete(f.lost, key)
			f.moved[key] = true
		}
	}
	return f.releaseErr
}

func (f *fakeSystem) StartStep(_ context.Context, l system.StepLease) (system.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return system.Lease{}, f.startErr
	}
	f.n++
	slotType := "RELEASE"
	if l.ImageBuild != nil {
		slotType = "IMAGE_BUILD"
	}
	lease := &system.Lease{ID: fmt.Sprintf("lease-%d", f.n), OwnerRef: l.OwnerRef, State: system.Queued, TargetID: "target-1",
		WorkKey: l.WorkKey, SlotType: slotType}
	f.leases[lease.ID] = lease
	f.order = append(f.order, lease.ID)
	f.started = append(f.started, l)
	if f.run && l.ImageBuild == nil {
		lease.State = system.Running
		f.running++
		f.most = max(f.most, f.running)
		if writesStore(l) {
			f.stores++
			f.storesMost = max(f.storesMost, f.stores)
		}
		f.steps.Add(1)
		go f.exec(lease.ID, l)
	}
	if f.existing {
		f.existing = false
		return system.Lease{}, system.Refusal("createLease", 409, "LEASE_EXISTS")
	}
	if f.answer != nil && l.ImageBuild != nil {
		if err := f.answer(); err != nil {
			return system.Lease{}, err
		}
	}
	return *lease, nil
}

// stop kills every step process still running, with all it started, and
// waits for them: a step the test no longer follows (a newer move's, one
// started by the last pass) must not outlive it.
func (f *fakeSystem) stop() {
	f.mu.Lock()
	f.closed = true
	for _, cmd := range f.procs {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	f.mu.Unlock()
	f.steps.Wait()
}

// writesStore says whether l runs a store-mutating step of the checkout phase
// (excluding the three read-only origin checks), or an automation's publish
// step.
func writesStore(l system.StepLease) bool {
	s := l.Env["QITS_RELEASE_STEP"]
	if strings.Contains(s, "prologue: automation/"+automations.PublishStep("")) {
		return true
	}
	if !strings.Contains(s, "prologue: checkout/") {
		return false
	}
	return !strings.Contains(s, "prologue: checkout/check lockfile origins") &&
		!strings.Contains(s, "prologue: checkout/check migration versions") &&
		!strings.Contains(s, "prologue: checkout/check go module origins")
}

// stepEnv is the environment a step process starts with, as the tools
// image gives it: this service's binary and go on PATH, the test git
// server trusted.
func (f *fakeSystem) stepEnv() []string {
	env := append(gitserver.Env(f.t), "GIT_SSL_CAINFO="+f.caFile)
	path := binDir(f.t) + ":/usr/local/bin:/usr/bin:/bin"
	if goBin, err := exec.LookPath("go"); err == nil {
		path += ":" + filepath.Dir(goBin)
	}
	env[0] = "PATH=" + path
	if f.shim != "" {
		env[0] = "PATH=" + f.shim + ":" + path
	}
	// No cgroup and no processes to measure, unless a test gives its own
	// (a later entry wins): a step learns nothing from the machine the
	// tests run on, where a CI container's cgroup gives real peaks and a
	// workstation's none (qits-4007).
	return append(env, "QITS_MEMORY_CGROUP="+f.noCgroup, "QITS_MEMORY_PROC="+f.noCgroup)
}

// volumeOf answers the volume directory for workKey, giving each release
// request its own isolated directory as production does. The first workKey
// seen under the current f.volume reuses f.volume so single-request tests
// inspecting f.sys.volume directly continue to work; swapping f.volume
// (loseNode, away) resets the map under a new generation.
func (f *fakeSystem) volumeOf(workKey string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumesBase != f.volume {
		f.volumes = map[string]string{}
		f.volumesBase = f.volume
		f.volumesGen++
	}
	if workKey == "" {
		return f.volume
	}
	if dir, ok := f.volumes[workKey]; ok {
		return dir
	}
	if len(f.volumes) == 0 {
		f.volumes[workKey] = f.volume
		return f.volume
	}
	if f.volumesRoot == "" {
		f.volumesRoot = f.t.TempDir()
	}
	dir := filepath.Join(f.volumesRoot, fmt.Sprintf("%d-%s", f.volumesGen, workKey))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(fmt.Errorf("volumeOf %q: %w", workKey, err))
	}
	f.volumes[workKey] = dir
	return dir
}

// usePipeline runs the steps through the pipeline runner on a fake
// target: commands in its preparer and in one container per request, on
// the request's volume directory, at most execs at once in the preparer.
func (f *fixture) usePipeline(execs int) *targettest.Fake {
	f.tgt = &targettest.Fake{Volume: f.sys.volumeOf, Env: f.sys.stepEnv(), Tmp: f.t.TempDir()}
	f.execs = execs
	f.broken = &brokenTarget{Target: f.tgt, fail: map[string]int{}}
	f.t.Cleanup(f.tgt.Stop)
	f.s.UsePipeline(f.sys, f.broken, execs)
	return f.tgt
}

// exec runs a step as the runner does.
func (f *fakeSystem) exec(id string, l system.StepLease) {
	vol := f.volumeOf(l.WorkKey)
	text := strings.ReplaceAll(l.Env["QITS_RELEASE_STEP"], "/workspace", vol)
	text = steptmp.Replace(text, "/tmp/qits-", filepath.Join(f.tmp, id)+"-")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = f.stepEnv()
	for k, v := range l.Env {
		if k != "QITS_RELEASE_STEP" {
			cmd.Env = append(cmd.Env, k+"="+strings.ReplaceAll(v, "/workspace", vol))
		}
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// A group of its own, so the end of the test kills the step and every
	// process it started (git, go), as a runner removes the container.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	defer f.steps.Done()
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	err := cmd.Start()
	if err == nil {
		if f.procs == nil {
			f.procs = map[string]*exec.Cmd{}
		}
		f.procs[id] = cmd
	}
	f.mu.Unlock()
	if err == nil {
		err = cmd.Wait()
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		code = 127
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.procs, id)
	f.running--
	if writesStore(l) {
		f.stores--
	}
	f.logs[id] = out.String()
	if lease := f.leases[id]; lease.State == system.Running {
		lease.State, lease.ExitCode = system.Exited, &code
	} else if lease.State == system.Ending {
		// Ended while it ran: gone once its process is, as a runner
		// removes the container.
		lease.State = system.Ended
	}
}

func (f *fakeSystem) FindStep(_ context.Context, ownerRef string) (system.Lease, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.findErr != nil {
		return system.Lease{}, false, f.findErr
	}
	for _, id := range f.order {
		if l := f.leases[id]; l.OwnerRef == ownerRef && !f.hide && l.State != system.Ended {
			return *l, true, nil
		}
	}
	return system.Lease{}, false, nil
}

func (f *fakeSystem) Step(_ context.Context, id string) (system.Lease, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stepErr != nil {
		return system.Lease{}, false, f.stepErr
	}
	l, ok := f.leases[id]
	if !ok || f.hide {
		return system.Lease{}, false, nil
	}
	return *l, true, nil
}

func (f *fakeSystem) EndStep(_ context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.endErr != nil {
		return f.endErr
	}
	f.ended[id] = reason
	f.ends[id]++
	if l, ok := f.leases[id]; ok && l.State == system.Ended {
		// Ended already (lost with its target): it stays so.
	} else if ok && l.State != system.Exited {
		l.State = system.Ending
	} else if ok {
		l.State = system.Ended
	}
	return nil
}

// add puts a lease qits-system lists, as another call or service made it.
func (f *fakeSystem) add(l system.Lease) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases[l.ID] = &l
	f.order = append(f.order, l.ID)
	f.started = append(f.started, system.StepLease{OwnerRef: l.OwnerRef, WorkKey: l.WorkKey})
}

// endCount is how often lease id was ended.
func (f *fakeSystem) endCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ends[id]
}

func (f *fakeSystem) LogPage(_ context.Context, id, after string) (system.LogPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logReads = append(f.logReads, id+"@"+after)
	if f.logErr != nil {
		return system.LogPage{}, f.logErr
	}
	// pages: the page whose after is the Next of the one before.
	for i, p := range f.pages[id] {
		if i == 0 && after == "" || i > 0 && f.pages[id][i-1].Next == after {
			return p, nil
		}
	}
	log := f.logs[id]
	if f.readLog != nil {
		var err error
		if log, err = f.readLog(id, log); err != nil {
			return system.LogPage{}, err
		}
	}
	return system.LogPage{Text: stamped(log)}, nil
}

// stamped is log as qits-system's log page has it: each line led by
// docker's RFC 3339 time.
func stamped(log string) string {
	if log == "" {
		return ""
	}
	lines := strings.SplitAfter(log, "\n")
	var b strings.Builder
	for _, l := range lines {
		if l != "" {
			b.WriteString("2026-12-09T01:50:18.552706123Z " + l)
		}
	}
	return b.String()
}

// set changes a lease as the runner would.
func (f *fakeSystem) set(id, state string, exit *int, oom bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.leases[id]
	l.State, l.ExitCode, l.OOMKilled = state, exit, oom
	if state == system.Exited && exit != nil && *exit == 0 && l.Digest == "" &&
		slices.ContainsFunc(f.started, func(s system.StepLease) bool { return s.OwnerRef == l.OwnerRef && s.ImageBuild != nil }) {
		l.Digest = fakeDigest // the runner answers what an image build pushed
	}
}

func (f *fakeSystem) get(id string) system.Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.leases[id]
}

func (f *fakeSystem) leaseList() []system.StepLease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]system.StepLease(nil), f.started...)
}

// registryHoldings is a registry that holds every artifact but those a
// test names.
type registryHoldings struct {
	mu sync.Mutex
	// missing are the items not held, by their String.
	missing map[string]bool
	// err, when set, is every answer.
	err error
	// digest is every image's; "" is fakeDigest.
	digest string
	asked  []string
}

func (h *registryHoldings) Holds(_ context.Context, it holdings.Item) (bool, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, it.String())
	if h.err != nil || h.missing[it.String()] {
		return false, "", h.err
	}
	if it.Type != holdings.TypeImage || it.Sbom {
		return true, "", nil
	}
	if h.digest != "" {
		return true, h.digest, nil
	}
	return true, fakeDigest, nil
}

// lacks says the registry does not hold items, and answers with err.
func (h *registryHoldings) lacks(err error, items ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err, h.missing = err, map[string]bool{}
	for _, it := range items {
		h.missing[it] = true
	}
}

// bus keeps the events published.
type bus struct {
	mu     sync.Mutex
	events []eventstream.Event
}

func (b *bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
	return "", nil
}

func (b *bus) names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var n []string
	for _, e := range b.events {
		n = append(n, e.Name)
	}
	return n
}

// creds is qits-idp's tokens API for the tests: every token's value is the
// git server's token.
type creds struct {
	mu        sync.Mutex
	err       error
	deleteBad bool
	n         int
	asked     []map[string]any
	live      map[string]idptokens.Live
	deleted   []string
	listOK    bool
	// bound are the tokens of the repositories that have one of their
	// own, by githost id; any other claim gets gitserver.Token.
	bound map[string]string
	// oldIdp refuses the repository claim, as an idp older than it does.
	oldIdp bool
	// refused counts the bound asks an old idp refused.
	refused int
	// mortal, when set, gives every token a value of its own, which the git
	// server admits only until the token is deleted (qits-4732): values,
	// by token id.
	mortal *gitserver.Server
	values map[string]string
	// issued, when set, is called after each token is issued.
	issued func()
}

func newCreds() *creds {
	return &creds{live: map[string]idptokens.Live{}, listOK: true, bound: map[string]string{}}
}

// sibling makes another repository of the project, qits/<name> with the
// githost id id, whose step tokens reach it alone.
func (f *fixture) sibling(id, name string) *gitserver.Repo {
	f.t.Helper()
	repo := f.srv.Repo(f.t, "qits", name)
	token := gitserver.Token + "-" + name
	f.srv.Bind(token, "qits", name)
	f.gh.mu.Lock()
	if f.gh.siblings == nil {
		f.gh.siblings = map[string]sibling{}
	}
	f.gh.siblings[id] = sibling{name: name, repo: repo}
	f.gh.mu.Unlock()
	f.creds.mu.Lock()
	f.creds.bound[id] = token
	f.creds.mu.Unlock()
	return repo
}

// CommissionBound is Commission with no fallback: an old idp refuses the
// repository claim and issues nothing (idptokens.Client.CommissionBound).
func (c *creds) CommissionBound(_ context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return idptokens.Issued{}, c.err
	}
	if c.oldIdp && claims["repository"] != "" {
		c.refused++
		return idptokens.Issued{}, fmt.Errorf("%w: idptokens: qits-idp answered 400", idptokens.ErrRepositoryRefused)
	}
	return c.issue(kind, contextID, claims, gitRefs, expiresIn, true), nil
}

func (c *creds) Commission(_ context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return idptokens.Issued{}, c.err
	}
	if c.oldIdp && claims["repository"] != "" {
		// An old idp refuses the repository claim; the client asks again
		// without it (idptokens.Client.Commission).
		without := map[string]string{}
		for k, v := range claims {
			if k != "repository" {
				without[k] = v
			}
		}
		claims = without
	}
	return c.issue(kind, contextID, claims, gitRefs, expiresIn, false), nil
}

// issue records an ask and issues its token; bound says it was asked for
// with CommissionBound. The caller holds c.mu.
func (c *creds) issue(kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration, bound bool) idptokens.Issued {
	c.n++
	id := fmt.Sprintf("tok-%d", c.n)
	c.asked = append(c.asked, map[string]any{"kind": kind, "contextId": contextID, "claims": claims, "gitRefs": gitRefs, "expiresIn": expiresIn, "bound": bound})
	c.live[id] = idptokens.Live{TokenID: id, ContextKind: kind, ContextID: contextID, CreatedAt: time.Now().UTC()}
	token := gitserver.Token
	if b, ok := c.bound[claims["repository"]]; ok {
		token = b
	}
	if c.mortal != nil {
		token = fmt.Sprintf("%s-%d", gitserver.Token, c.n)
		c.mortal.Bind(token, "qits", "qits-x")
		c.values[id] = token
	}
	if c.issued != nil {
		c.issued()
	}
	return idptokens.Issued{TokenID: id, Token: token, Subject: "tok-subject"}
}

func (c *creds) Delete(_ context.Context, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deleteBad {
		return false
	}
	c.deleted = append(c.deleted, id)
	delete(c.live, id)
	if c.mortal != nil {
		c.mortal.Unbind(c.values[id])
	}
	return true
}

func (c *creds) List(context.Context) ([]idptokens.Live, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []idptokens.Live
	for _, l := range c.live {
		out = append(out, l)
	}
	return out, c.listOK
}

func (c *creds) liveCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.live)
}

// fixture is a checkout service over a fresh database, a real git server
// and a fake qits-system.
type fixture struct {
	// held is what the registry says it holds.
	held *registryHoldings
	t    *testing.T
	ctx  context.Context
	s    *checkout.Service
	q    *store.Queries
	sys  *fakeSystem
	gh   *gitGithost
	srv  *gitserver.Server
	repo *gitserver.Repo
	bus  *bus
	n    int
	// name is the repository's: qits-x unless newFixtureOf names another.
	name string

	creds *creds
	// tgt and execs: the pipeline runner's target, when it runs the steps.
	tgt   *targettest.Fake
	execs int
	// broken stands between the runner and tgt, and fails the calls it is
	// told to.
	broken *brokenTarget
}

// brokenTarget is a target whose next calls of a method fail.
type brokenTarget struct {
	target.Target
	mu   sync.Mutex
	fail map[string]int
	// unheld, when set, refuses every preparer command of a work key it
	// names, as a runner refuses one whose volume it made plain
	// (qits-3956).
	unheld func(workKey string) bool
	// mirrorWaits, when set and true, refuses every command as a runner
	// does while its node mirror is on but not routed (qits-3986).
	mirrorWaits func() bool
	// starved, when set and true, has every preparer hold none of the
	// release memory it asked for (qits-4724).
	starved func() bool
	// refuses, when set and it answers an error, fails the start of a
	// command with it (qits-4386).
	refuses func(e target.Exec) error
	// lost, when set, answers a command that ended with that exit code as
	// lost, with that detail, its container alive (qits-5518).
	lost map[int]string
	// before and after, when set, are called around the start of a command
	// (qits-4732); an error of after is the answer, the command started.
	before func()
	after  func() error
	// lingers, when set and true, takes every cancel of a command, which goes
	// on, as one in its grace does (qits-5462).
	lingers func() bool
	// resized is every resize sent to the target, in order (qits-4153).
	resized []resizeCall
}

// resizeCall is one resize sent to the target.
type resizeCall struct {
	id string
	mb int
}

// resizes answers the resizes sent to the target so far.
func (b *brokenTarget) resizes() []resizeCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.resized)
}

// breakNext makes the next n calls of method fail.
func (b *brokenTarget) breakNext(method string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail[method] += n
}

func (b *brokenTarget) err(method string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail[method] > 0 {
		b.fail[method]--
		return errors.New("target unreachable: " + method)
	}
	return nil
}

func (b *brokenTarget) Preparer(ctx context.Context, id string) (target.Container, error) {
	if err := b.err("Preparer"); err != nil {
		return target.Container{}, err
	}
	c, err := b.Target.Preparer(ctx, id)
	b.mu.Lock()
	starved := b.starved
	b.mu.Unlock()
	if starved != nil && starved() {
		c.GrantedMB, c.HeldMB = 0, 0
	}
	return c, err
}

func (b *brokenTarget) Start(ctx context.Context, s target.Spec) (target.Container, error) {
	if err := b.err("Start"); err != nil {
		return target.Container{}, err
	}
	return b.Target.Start(ctx, s)
}

func (b *brokenTarget) Get(ctx context.Context, id string) (target.Container, error) {
	if err := b.err("Get"); err != nil {
		return target.Container{}, err
	}
	return b.Target.Get(ctx, id)
}

func (b *brokenTarget) Run(ctx context.Context, id string, e target.Exec) (target.ExecState, error) {
	if err := b.err("Run"); err != nil {
		return target.ExecState{}, err
	}
	if err := b.err("RunBusy"); err != nil {
		return target.ExecState{}, fmt.Errorf("%w: %v", target.ErrBusy, err)
	}
	if err := b.err("RunNotReady"); err != nil {
		return target.ExecState{}, fmt.Errorf("%w: %v", target.ErrNotReady, err)
	}
	b.mu.Lock()
	unheld, mirrorWaits, refuses := b.unheld, b.mirrorWaits, b.refuses
	b.mu.Unlock()
	if refuses != nil {
		if err := refuses(e); err != nil {
			return target.ExecState{}, err
		}
	}
	if mirrorWaits != nil && mirrorWaits() {
		return target.ExecState{}, fmt.Errorf("%w: the node mirror does not serve its artifacts yet; a release command reads through it only, so it waits", target.ErrNotReady)
	}
	if unheld != nil && e.WorkKey != "" && unheld(e.WorkKey) {
		cs, _ := b.Target.Preparers(ctx)
		for _, c := range cs {
			if c.ID == id {
				return target.ExecState{}, volumeRefusedBy(e.WorkKey)
			}
		}
	}
	b.mu.Lock()
	before, after := b.before, b.after
	b.mu.Unlock()
	if before != nil {
		before()
		if err := ctx.Err(); err != nil {
			return target.ExecState{}, err
		}
	}
	st, err := b.Target.Run(ctx, id, e)
	if err == nil && after != nil {
		err = after()
	}
	return st, err
}

func (b *brokenTarget) State(ctx context.Context, id, exec string) (target.ExecState, error) {
	if err := b.err("State"); err != nil {
		return target.ExecState{}, err
	}
	st, err := b.Target.State(ctx, id, exec)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil && st.State == target.ExecExited && st.ExitCode != nil && b.lost[*st.ExitCode] != "" {
		st.State, st.Detail, st.ExitCode = target.ExecLost, b.lost[*st.ExitCode], nil
	}
	return st, err
}

func (b *brokenTarget) Log(ctx context.Context, id, exec, after string) (target.LogPage, error) {
	if err := b.err("Log"); err != nil {
		return target.LogPage{}, err
	}
	return b.Target.Log(ctx, id, exec, after)
}

func (b *brokenTarget) Cancel(ctx context.Context, id, exec string) error {
	if err := b.err("Cancel"); err != nil {
		return err
	}
	if b.lingers != nil && b.lingers() {
		return nil
	}
	return b.Target.Cancel(ctx, id, exec)
}

func (b *brokenTarget) Resize(ctx context.Context, id string, mb int) (target.Container, error) {
	b.mu.Lock()
	b.resized = append(b.resized, resizeCall{id, mb})
	b.mu.Unlock()
	if err := b.err("Resize"); err != nil {
		return target.Container{}, err
	}
	c, err := b.Target.Resize(ctx, id, mb)
	b.mu.Lock()
	starved := b.starved
	b.mu.Unlock()
	if starved != nil && starved() {
		c.GrantedMB, c.HeldMB = 0, 0
	}
	return c, err
}

func (b *brokenTarget) End(ctx context.Context, id, why string) error {
	if err := b.err("End"); err != nil {
		return err
	}
	return b.Target.End(ctx, id, why)
}

// The files a repository releases with in the tests: no archetype, a
// dependency step that "downloads" each line of deps.txt into the shared
// cache unless the cache has it, and a build step this feature never runs.
const (
	releaseYML = "artifacts: []\n"
	stepsYML   = `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      mkdir -p /workspace/cache/deps
      while read -r dep; do
        if [ -f "/workspace/cache/deps/$dep" ]; then echo "cached $dep"; else echo "downloading $dep"; echo "$dep" > "/workspace/cache/deps/$dep"; fi
      done < deps.txt
build:
  - name: build
    memory: 100
    script: 'true'
`
)

// fixturesAtOnce is how many tests of this package run at once (qits-4045).
// One at a time, the package took 6.5 minutes on the workstation and passed
// go test's 10-minute timeout on qits-laptop (qrels-rr-152, qrels-rr-154).
// Six keep concurrent pgtest.Copy databases bounded well inside pgtest's
// 300 MB data limit alongside the other test packages (qits-6141).
const fixturesAtOnce = 6

// parallelTests are the tests parallel ran beside the others already.
var parallelTests sync.Map

// parallel runs t beside the other tests of the package, once: each fixture
// has its own git server, database, clock and directories.
func parallel(t *testing.T) {
	if _, done := parallelTests.LoadOrStore(t, true); !done {
		t.Parallel()
	}
}

// newFixture is a fixture of a repository called qits-x, its test run
// beside the others.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureOf(t, "qits-x")
}

// newFixtureOf is newFixture for a repository called name.
func newFixtureOf(t *testing.T, name string) *fixture {
	t.Helper()
	parallel(t)
	return serialFixtureOf(t, name)
}

// serialFixtureOf is newFixtureOf for a test that must not run beside the
// others, such as one whose subtest must end before t.Run returns.
func serialFixtureOf(t *testing.T, name string) *fixture {
	t.Helper()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", name)
	repo.Commit("main", ".config/qits/release.yml", releaseYML)
	repo.Commit("main", ".config/qits/release-steps.yml", stepsYML)
	repo.Commit("main", "deps.txt", "a\nb\n")
	pool := testkit.Database(t)
	sys := newSystem(t)
	sys.volume, sys.volumesRoot, sys.tmp, sys.caFile, sys.noCgroup = t.TempDir(), t.TempDir(), t.TempDir(), srv.CAFile, t.TempDir()
	// Runs before the temp directories are removed (cleanups run last
	// first): no step process may still write into them.
	t.Cleanup(sys.stop)
	b := &bus{}
	cr := newCreds()
	gh := &gitGithost{repo: repo, t: t}
	platform := checkout.NewPlatform("example.org")
	platform.GithostURL = strings.TrimSuffix(repo.URL, "/git/qits/"+name)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	held := &registryHoldings{}
	s := &checkout.Service{
		Holdings: held,
		DB:       pool, Githost: gh, System: sys, Events: &events.Publisher{Bus: b, Log: log},
		Credentials: cr, Platform: platform, Log: log, Gates: &gates{}, ToolsImage: "qits/build-images/release-tools:test",
		// A node is named as its id is.
		TargetNames: func(context.Context) map[string]string {
			return map[string]string{"target-1": "target-1", "target-2": "target-2", "target-3": "target-3"}
		},
	}
	return &fixture{t: t, ctx: context.Background(), s: s, q: store.New(pool), sys: sys, gh: gh, srv: srv, repo: repo, bus: b, creds: cr, name: name, held: held}
}

// open stores an open request of the repository with its sources, at
// state, and answers its id.
func (f *fixture) open(state string, sources ...string) store.ReleaseRequest {
	f.t.Helper()
	f.n++
	id := fmt.Sprintf("req-%d", f.n)
	at := time.Now().UTC()
	name, slug := f.name, "qits"
	if err := f.q.InsertRequest(f.ctx, store.InsertRequestParams{
		ID: id, RepoID: "repo-1", ProjectID: "project-1", ProjectSlug: &slug, RepoName: &name, ShortSlug: "qx", Number: int64(f.n),
		QualifiedID: fmt.Sprintf("qx-rr-%d", f.n), FoldBranch: fmt.Sprintf("rel/qx-rr-%d/fold", f.n), MainBranch: "main",
		State: state, CreatedAt: at,
	}); err != nil {
		f.t.Fatal(err)
	}
	for _, b := range sources {
		if err := f.q.InsertSource(f.ctx, store.InsertSourceParams{RequestID: id, Branch: b, Priority: "NORMAL", AddedAt: at}); err != nil {
			f.t.Fatal(err)
		}
	}
	return f.request(id)
}

func (f *fixture) request(id string) store.ReleaseRequest {
	f.t.Helper()
	r, err := f.q.GetRequest(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// fold folds r as the githost would: its fold branch is main with each
// source's files, its sources' heads recorded. state is the request's
// state after it.
func (f *fixture) fold(r store.ReleaseRequest, state string, files map[string]string) string {
	f.t.Helper()
	var sha string
	for path, content := range files {
		sha = f.repo.Commit(r.FoldBranch, path, content)
	}
	if sha == "" {
		sha = f.repo.Commit(r.FoldBranch, "fold.txt", time.Now().String())
	}
	sources, err := f.q.ListSources(f.ctx, r.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, src := range sources {
		if !checkout.SafeBranch(src.Branch) {
			continue
		}
		head := f.repo.Head(src.Branch)
		if head == "" {
			continue
		}
		if err := f.q.SetSourceHead(f.ctx, store.SetSourceHeadParams{RequestID: r.ID, Branch: src.Branch, HeadSha: &head}); err != nil {
			f.t.Fatal(err)
		}
	}
	f.setState(r.ID, state, &sha)
	return sha
}

// automate runs the automation kind of r's fold at sha, "" for the fold's
// commit: a worktree beside the fold's that runs the checkout, the
// dependencies and nothing more.
func (f *fixture) automate(id, kind, sha string) {
	f.t.Helper()
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return nil, true }
	if sha == "" {
		sha = f.mergedSha(id)
	}
	if _, err := f.s.RunAutomation(f.ctx, id, kind, sha); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) setState(id, state string, merged *string) {
	f.t.Helper()
	r := f.request(id)
	if merged == nil {
		merged = r.MergedSha
	}
	if err := f.q.UpdateRequest(f.ctx, store.UpdateRequestParams{ID: id, State: state, MergedSha: merged, UpdatedAt: time.Now().UTC()}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) pass() {
	f.t.Helper()
	if err := f.s.Pass(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

// until passes until cond holds, or fails after a while.
func (f *fixture) until(what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("never: %s\nsteps: %s", what, f.describe())
		}
		f.pass()
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) describe() string {
	var b strings.Builder
	for i := 1; i <= f.n; i++ {
		steps, _ := f.s.Steps(f.ctx, fmt.Sprintf("req-%d", i))
		for _, s := range steps {
			d := ""
			if s.Detail != nil {
				d = *s.Detail
			}
			fmt.Fprintf(&b, "\n  %d wt%d g%d %s/%s %s %s", s.ID, s.WorktreeID, s.Generation, s.Phase, s.Step, s.State, d)
		}
	}
	return b.String()
}

// mergedSha is the request's fold.
func (f *fixture) mergedSha(id string) string {
	f.t.Helper()
	r, err := store.New(f.s.DB).GetRequest(f.ctx, id)
	if err != nil || r.MergedSha == nil {
		f.t.Fatalf("no fold: %v", err)
	}
	return *r.MergedSha
}

func (f *fixture) view(id string) checkout.View {
	f.t.Helper()
	v, err := f.s.Read(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *fixture) worktree(id, kind string) checkout.WorktreeView {
	f.t.Helper()
	for _, w := range f.view(id).Worktrees {
		if w.Kind.String() == kind {
			return w
		}
	}
	f.t.Fatalf("no %s worktree", kind)
	return checkout.WorktreeView{}
}

func (f *fixture) steps(id string) []checkout.StepView {
	f.t.Helper()
	s, err := f.s.Steps(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// worktreeState answers a function that says whether every worktree of id
// is in state.
func (f *fixture) all(id, state string) func() bool {
	return func() bool {
		v := f.view(id)
		if len(v.Worktrees) == 0 {
			return false
		}
		for _, w := range v.Worktrees {
			if w.State.String() != state {
				return false
			}
		}
		return true
	}
}

var _ = requests.OpenStates

// bind is log as the platform step of lease id prints it: each summary
// line carries the nonce the step was given. Called with f.mu held.
func (f *fakeSystem) bind(id, log string) string {
	nonce := ""
	for i, lid := range f.order {
		if lid == id {
			nonce = f.started[i].Env["QITS_STEP_NONCE"]
		}
	}
	lines := strings.Split(log, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "qits-release-") {
			lines[i] = nonce + " " + l
		}
	}
	return strings.Join(lines, "\n")
}
