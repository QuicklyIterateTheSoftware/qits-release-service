package systemtarget

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// fake is qits-system's leases API, as far as the target calls it.
type fake struct {
	asked    []string // the shared builder's calls
	buildErr error
	mu       sync.Mutex
	n        int
	leases   map[string]*leases.Lease
	preparer *leases.ReleasePreparer
	targets  []leases.Target
	puts     int
	err      map[string]error
	ended    []string
	created  []leases.CreateLease
}

func newFake() *fake {
	return &fake{leases: map[string]*leases.Lease{}, err: map[string]error{}}
}

func (f *fake) fail(op string) error {
	err := f.err[op]
	delete(f.err, op)
	return err
}

func (f *fake) CreateLease(_ context.Context, req leases.CreateLease) (leases.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("CreateLease"); err != nil {
		return leases.Lease{}, err
	}
	for _, l := range f.leases {
		if l.OwnerRef == req.OwnerRef && l.State.Live() {
			return leases.Lease{}, &leases.Refused{Op: "create", Status: 409, Code: leases.CodeLeaseExists}
		}
	}
	f.created = append(f.created, req)
	f.n++
	mb := 0
	if req.ReleaseMemory != nil {
		mb = *req.ReleaseMemory
	}
	l := &leases.Lease{ID: fmt.Sprintf("lease-%d", f.n), OwnerRef: req.OwnerRef, WorkKey: req.WorkKey, State: leases.StateQueued,
		TargetID: "t-1", ReleaseMemory: &mb, Spec: &req.Spec}
	f.leases[l.ID] = l
	return *l, nil
}

func (f *fake) ListLeases(context.Context, leases.ListFilter) ([]leases.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ListLeases"); err != nil {
		return nil, err
	}
	var out []leases.Lease
	for _, l := range f.leases {
		out = append(out, *l)
	}
	return out, nil
}

func (f *fake) GetLease(_ context.Context, id string) (leases.Lease, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("GetLease"); err != nil {
		return leases.Lease{}, false, err
	}
	l, ok := f.leases[id]
	if !ok {
		return leases.Lease{}, false, nil
	}
	return *l, true, nil
}

func (f *fake) EndLease(_ context.Context, id, reason string) (leases.Lease, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, id+": "+reason)
	l, ok := f.leases[id]
	if !ok {
		return leases.Lease{}, false, nil
	}
	l.State = leases.StateEnded
	return *l, true, nil
}

func (f *fake) ResizeLeaseMemory(_ context.Context, id string, mb int) (leases.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ResizeLeaseMemory"); err != nil {
		return leases.Lease{}, err
	}
	l, ok := f.leases[id]
	if !ok {
		return leases.Lease{}, &leases.Refused{Op: "resize", Status: 404}
	}
	l.ReleaseMemoryRequested = &mb
	return *l, nil
}

func (f *fake) GetReleasePreparer(context.Context) (leases.ReleasePreparer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("GetReleasePreparer"); err != nil {
		return leases.ReleasePreparer{}, err
	}
	if f.preparer == nil {
		return leases.ReleasePreparer{}, nil
	}
	return *f.preparer, nil
}

func (f *fake) PutReleasePreparer(_ context.Context, spec leases.LeaseSpec) (leases.ReleasePreparer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	f.preparer = &leases.ReleasePreparer{OwnerApp: "qits-release", Spec: &spec, Leases: []leases.Lease{
		{ID: "prep-1", TargetID: "t-1", State: leases.StateRunning}}}
	return *f.preparer, nil
}

func (f *fake) ListTargets(context.Context) ([]leases.Target, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ListTargets"); err != nil {
		return nil, err
	}
	return f.targets, nil
}

// A preparer that waits is on the target it is pinned to by name, also after
// a rename. One whose target qits-system does not name is never read as no
// preparer: the ask fails and is made again (qits-4940).
func TestAPreparerThatWaitsIsFoundByItsTargetsName(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	f.targets = []leases.Target{{ID: "t-1", Name: "lab"}, {ID: "t-2", Name: "den"}, {ID: "t-3", Name: "attic"}}
	runs := leases.Lease{ID: "p1", TargetID: "t-1", State: leases.StateRunning}
	// The id is not read: it would name another target here.
	waits := leases.Lease{ID: "p2", PinTargetID: "t-3", PinTargetName: "den", State: leases.StateQueued}
	tg := New(f, leases.LeaseSpec{})
	if _, err := tg.Preparer(ctx, "t-1"); err != nil {
		t.Fatal(err)
	}
	f.preparer = &leases.ReleasePreparer{OwnerApp: "qits-release", Leases: []leases.Lease{runs, waits}}
	on := func(targetID, want string) {
		t.Helper()
		if c, err := tg.Preparer(ctx, targetID); err != nil || c.ID != want {
			t.Fatalf("%s: %+v %v", targetID, c, err)
		}
	}
	on("t-1", "p1")
	on("t-2", "p2")
	on("t-3", "")
	f.targets[1].Name, waits.PinTargetName = "cellar", "cellar"
	f.preparer.Leases = []leases.Lease{runs, waits}
	on("t-2", "p2")

	waits.PinTargetName = ""
	f.preparer.Leases = []leases.Lease{waits, runs}
	on("t-1", "p1")
	if c, err := tg.Preparer(ctx, "t-2"); !errors.Is(err, system.ErrUnnamed) {
		t.Fatalf("%+v %v", c, err)
	}
	waits.PinTargetName = "cellar"
	f.preparer.Leases = []leases.Lease{waits}
	f.err["ListTargets"] = errors.New("down")
	if c, err := tg.Preparer(ctx, "t-2"); err == nil {
		t.Fatalf("%+v", c)
	}
	if f.puts != 1 {
		t.Fatalf("%d puts", f.puts)
	}
}

// The preparer is put once, then read; a target with none is queued.
func TestThePreparer(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{Image: "img"})
	c, err := tg.Preparer(ctx, "t-1")
	if err != nil || c.ID != "prep-1" || c.State != target.Running || c.Root != PreparerRoot || f.puts != 1 {
		t.Fatalf("%+v %v %d", c, err, f.puts)
	}
	if c, err = tg.Preparer(ctx, "t-2"); err != nil || c.State != target.Queued || f.puts != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	// qits-system lost the spec: it is put again.
	f.preparer = nil
	if _, err := tg.Preparer(ctx, "t-1"); err != nil || f.puts != 2 {
		t.Fatal(err, f.puts)
	}
	f.err["GetReleasePreparer"] = errors.New("down")
	if _, err := tg.Preparer(ctx, "t-1"); err == nil {
		t.Fatal("no error")
	}
}

// A request's lease: made at 0 MB, found by its owner ref when it exists,
// resized in place, ended.
func TestARequestLease(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	c, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a", Image: "img", User: "1000",
		Env: map[string]string{"GOPROXY": "https://registry.test/go"}})
	if err != nil || c.State != target.Queued || c.Root != RequestRoot || f.leases[c.ID].Spec.User != "1000" {
		t.Fatalf("%+v %v", c, err)
	}
	// The spec carries the container's own environment: the runner puts
	// its node's registries in place of a spec's (qits-3601).
	if got := f.leases[c.ID].Spec.Env["GOPROXY"]; got != "https://registry.test/go" {
		t.Fatalf("the lease's spec env: %q", got)
	}
	if again, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a", Image: "img"}); err != nil || again.ID != c.ID {
		t.Fatal(again, err)
	}
	// The lease names the request's repository, so the runner mounts the
	// node git mirror's objects of it (qits-3545); without one, none.
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-b-c1", WorkKey: "rel-b", Image: "img", ProjectID: "p-1", Repository: "qits-x"}); err != nil {
		t.Fatal(err)
	}
	if got := f.created[len(f.created)-1]; got.ProjectID != "p-1" || got.Repository == nil ||
		*got.Repository != (leases.LeaseRepository{ProjectID: "p-1", Name: "qits-x"}) {
		t.Fatalf("created %+v", got)
	}
	if f.created[0].Repository != nil || f.created[0].ProjectID != "" {
		t.Fatalf("a lease without a repository names one: %+v", f.created[0])
	}
	f.leases[c.ID].State = leases.StateGranted
	if got, err := tg.Get(ctx, c.ID); err != nil || got.State != target.Starting {
		t.Fatal(got, err)
	}
	f.leases[c.ID].State = leases.StateRunning
	if got, err := tg.Resize(ctx, c.ID, 300); err != nil || got.RequestedMB != 300 || got.GrantedMB != 0 {
		t.Fatal(got, err)
	}
	if err := tg.End(ctx, c.ID, " done "); err != nil || f.ended[0] != c.ID+": done" {
		t.Fatal(err, f.ended)
	}
	if got, err := tg.Get(ctx, c.ID); err != nil || got.State != target.Ended {
		t.Fatal(got, err)
	}
}

// What qits-system does not know, or refuses, maps onto the target's
// errors.
func TestRefusals(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	if _, err := tg.Get(ctx, "none"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := tg.Resize(ctx, "none", 1); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	c, _ := tg.Start(ctx, target.Spec{OwnerRef: "o", WorkKey: "rel-a"})
	f.err["GetLease"] = errors.New("down")
	if _, err := tg.Get(ctx, c.ID); err == nil {
		t.Fatal("get")
	}
	f.err["CreateLease"] = errors.New("down")
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "p"}); err == nil {
		t.Fatal("create")
	}
	// A live lease of the owner ref the list does not show, or a list that fails.
	f.leases["lease-x"] = &leases.Lease{ID: "lease-x", OwnerRef: "q", State: leases.StateEnded}
	f.leases["lease-y"] = &leases.Lease{ID: "lease-y", OwnerRef: "q", State: leases.StateRunning}
	f.err["ListLeases"] = errors.New("down")
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "q"}); err == nil {
		t.Fatal("list")
	}
	f.leases["lease-y"].State = leases.StateEnded
	f.leases["lease-z"] = &leases.Lease{ID: "lease-z", OwnerRef: "r", State: leases.StateRunning}
	f.err["CreateLease"] = &leases.Refused{Status: 409, Code: leases.CodeLeaseExists}
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "q"}); err == nil || !strings.Contains(err.Error(), "lists none") {
		t.Fatal(err)
	}
}

// qits-4037: qits-system refuses the container of a request that resumes
// onto a node that is full again; Start answers target.ErrTargetFull.
func TestAStartOnAFullNodeIsTargetFull(t *testing.T) {
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	f.err["CreateLease"] = &leases.Refused{Status: 409, Code: leases.CodeReleaseTargetUnavailable}
	if _, err := tg.Start(t.Context(), target.Spec{OwnerRef: "o", WorkKey: "rel-a"}); !errors.Is(err, target.ErrTargetFull) {
		t.Fatalf("%v", err)
	}
	f.err["CreateLease"] = &leases.Refused{Status: 409, Code: leases.CodeWorkVolumeInUse}
	if _, err := tg.Start(t.Context(), target.Spec{OwnerRef: "o", WorkKey: "rel-a"}); err == nil || errors.Is(err, target.ErrTargetFull) {
		t.Fatalf("%v", err)
	}
}

// The standing preparer image is pinned to its registry digest on startup,
// refreshed periodically, drained cleanly when commands are running, and never
// falls back to an unpinned tag or downgrades across replicas.
func TestPreparerImagePinAndRefresh(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

	const (
		imgTag = "registry.test/qits/build-images/release-tools:latest"
		imgD1  = "registry.test/qits/build-images/release-tools@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		imgD2  = "registry.test/qits/build-images/release-tools@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		imgD3  = "registry.test/qits/build-images/release-tools@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	)

	current := imgD1
	var pinErr error
	pinCalls := 0
	tg := New(f, leases.LeaseSpec{Image: imgTag, User: "1000:1000"})
	tg.Pin = func(context.Context) (string, error) {
		pinCalls++
		if pinErr != nil {
			return "", pinErr
		}
		return current, nil
	}
	tg.RefreshEvery = time.Minute
	tg.Now = func() time.Time { return now }

	// Cold start: if Pin fails, never fall back to the unpinned :latest tag.
	pinErr = errors.New("registry down")
	if err := tg.SyncPreparer(ctx, false); err == nil {
		t.Fatal("expected cold-start pin error")
	}
	if f.puts != 0 {
		t.Fatalf("put unpinned tag on pin failure: puts=%d", f.puts)
	}

	// Cold start succeeds: puts digest D1 to qits-system.
	pinErr = nil
	if err := tg.SyncPreparer(ctx, false); err != nil {
		t.Fatal(err)
	}
	if f.puts != 1 || f.preparer == nil || f.preparer.Spec.Image != imgD1 {
		t.Fatalf("expected put of D1, got puts=%d spec=%+v", f.puts, f.preparer)
	}
	if tg.PreparerPendingUpdate() {
		t.Fatal("unexpected pending update")
	}

	// Within RefreshEvery: no extra Pin or Put calls.
	now = now.Add(30 * time.Second)
	if err := tg.SyncPreparer(ctx, false); err != nil {
		t.Fatal(err)
	}
	if pinCalls != 2 || f.puts != 1 {
		t.Fatalf("refreshed too early: pinCalls=%d puts=%d", pinCalls, f.puts)
	}

	// After RefreshEvery with transient Pin error: keep running on D1 without failing.
	now = now.Add(time.Minute)
	pinErr = errors.New("registry blip")
	if err := tg.SyncPreparer(ctx, false); err != nil {
		t.Fatalf("transient refresh error should not fail: %v", err)
	}
	if f.puts != 1 || f.preparer.Spec.Image != imgD1 {
		t.Fatalf("transient error changed preparer: puts=%d spec=%+v", f.puts, f.preparer.Spec)
	}

	// Digest moves to D2 while preparer commands are running (busy=true):
	// enters drain state without cutting in-flight commands.
	pinErr = nil
	current = imgD2
	now = now.Add(time.Minute)
	if err := tg.SyncPreparer(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !tg.PreparerPendingUpdate() {
		t.Fatal("expected PreparerPendingUpdate while busy")
	}
	if f.puts != 1 || f.preparer.Spec.Image != imgD1 {
		t.Fatalf("replaced preparer while busy: puts=%d spec=%+v", f.puts, f.preparer.Spec)
	}

	// Once in-flight commands drain (busy=false): immediately puts D2.
	if err := tg.SyncPreparer(ctx, false); err != nil {
		t.Fatal(err)
	}
	if tg.PreparerPendingUpdate() {
		t.Fatal("pending update did not clear after put")
	}
	if f.puts != 2 || f.preparer.Spec.Image != imgD2 {
		t.Fatalf("expected put of D2, got puts=%d spec=%+v", f.puts, f.preparer.Spec)
	}

	// While qits-system still lists a RUNNING preparer carrying the old image
	// D1, Preparer() refuses to hand it out and reports Queued until replaced.
	f.mu.Lock()
	f.preparer.Leases[0].Spec = &leases.LeaseSpec{Image: imgD1}
	f.mu.Unlock()
	c, err := tg.Preparer(ctx, "t-1")
	if err != nil || c.State != target.Queued || !strings.Contains(c.Detail, "replaced") {
		t.Fatalf("expected Queued while old preparer still running, got %+v %v", c, err)
	}
	// Once qits-system reports the preparer on D2, Preparer() returns Running.
	f.mu.Lock()
	f.preparer.Leases[0].Spec = &leases.LeaseSpec{Image: imgD2}
	f.mu.Unlock()
	c, err = tg.Preparer(ctx, "t-1")
	if err != nil || c.State != target.Running {
		t.Fatalf("expected Running on D2, got %+v %v", c, err)
	}

	// Multi-replica safety: another replica already updated qits-system to D3.
	// Reading Preparer() checks Pin, adopts D3, and does NOT downgrade to D2.
	current = imgD3
	f.mu.Lock()
	f.preparer.Spec = &leases.LeaseSpec{Image: imgD3}
	f.preparer.Leases[0].Spec = &leases.LeaseSpec{Image: imgD3}
	f.mu.Unlock()
	putsBefore := f.puts
	c, err = tg.Preparer(ctx, "t-1")
	if err != nil || c.State != target.Running || f.puts != putsBefore || f.preparer.Spec.Image != imgD3 {
		t.Fatalf("replica downgraded or failed to adopt D3: c=%+v err=%v puts=%d->%d spec=%+v",
			c, err, putsBefore, f.puts, f.preparer.Spec)
	}
}

// qits-5444: a process that just started does not replace the preparers another
// one put while commands run in them: it follows what is there, reads them
// too, and a newer image waits. Once nothing runs it puts its own spec, also
// when nothing visible changed, as env values are not answered.
func TestANewProcessReplacesNoPreparerThatIsBusy(t *testing.T) {
	ctx := t.Context()
	for name, c := range map[string]struct {
		image   string
		env     map[string]string
		pending bool
	}{
		"a newer image":     {image: "img@new", env: map[string]string{"D": "2"}, pending: true},
		"another variable":  {image: "img@old", env: map[string]string{"E": "1"}, pending: true},
		"nothing to be put": {image: "img@old", env: map[string]string{"D": "2"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			old := New(f, leases.LeaseSpec{Image: "img@old", Env: map[string]string{"D": "1"}})
			if err := old.SyncPreparer(ctx, false); err != nil {
				t.Fatal(err)
			}
			f.preparer.Leases[0].Spec = &leases.LeaseSpec{Image: "img@old"}
			tg := New(f, leases.LeaseSpec{Image: "img", Env: c.env})
			tg.Pin = func(context.Context) (string, error) { return c.image, nil }
			// A log or step read may come before the first pass.
			if p, err := tg.Preparer(ctx, "t-1"); err != nil || p.State != target.Running {
				t.Fatal(p, err)
			}
			if err := tg.SyncPreparer(ctx, true); err != nil {
				t.Fatal(err)
			}
			if f.puts != 1 || tg.PreparerPendingUpdate() != c.pending {
				t.Fatalf("puts %d, pending %v", f.puts, tg.PreparerPendingUpdate())
			}
			for range 2 {
				if err := tg.SyncPreparer(ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			if f.puts != 2 || f.preparer.Spec.Image != c.image || !maps.Equal(unmarked(f.preparer.Spec.Env), c.env) || tg.PreparerPendingUpdate() {
				t.Fatalf("puts %d, spec %+v", f.puts, f.preparer.Spec)
			}
		})
	}
}

// unmarked is env without the spec's mark, which it must hold.
func unmarked(env map[string]string) map[string]string {
	out := maps.Clone(env)
	if out[daemonproto.EnvPreparerSpec] == "" {
		return nil
	}
	delete(out, daemonproto.EnvPreparerSpec)
	return out
}

// qits-5451: each put marks its spec. The same spec has the same mark in every
// process; another image, variable or user another one. The mark is no part of
// what this process compares, and never of its own spec.
func TestThePreparersSpecIsMarked(t *testing.T) {
	ctx := t.Context()
	mark := func(spec leases.LeaseSpec) string {
		t.Helper()
		f := newFake()
		tg := New(f, spec)
		for range 2 {
			if err := tg.SyncPreparer(ctx, false); err != nil {
				t.Fatal(err)
			}
		}
		m := f.preparer.Spec.Env[daemonproto.EnvPreparerSpec]
		if len(m) != 64 || f.puts != 1 || tg.PreparerPendingUpdate() {
			t.Fatalf("%q, %d puts", m, f.puts)
		}
		if _, own := tg.Spec.Env[daemonproto.EnvPreparerSpec]; own || !maps.Equal(spec.Env, tg.Spec.Env) {
			t.Fatalf("the own env is %v", tg.Spec.Env)
		}
		// qits-system lost it: the other put marks it the same.
		f.preparer = nil
		if _, err := tg.Preparer(ctx, "t-1"); err != nil || f.preparer.Spec.Env[daemonproto.EnvPreparerSpec] != m {
			t.Fatal(err, f.preparer)
		}
		// A new process that finds it owes nothing for the mark.
		next := New(f, spec)
		if err := next.SyncPreparer(ctx, true); err != nil || next.PreparerPendingUpdate() {
			t.Fatal("owed", err)
		}
		return m
	}
	env := map[string]string{"A": "1", "B": "2"}
	one := mark(leases.LeaseSpec{Image: "img", Env: env})
	if mark(leases.LeaseSpec{Image: "img", Env: map[string]string{"B": "2", "A": "1"}}) != one {
		t.Fatal("the same spec has another mark")
	}
	for _, other := range []leases.LeaseSpec{{Image: "img2", Env: env}, {Image: "img", Env: map[string]string{"A": "1", "B": "3"}}, {Image: "img", Env: env, User: "1"}, {Image: "img"}} {
		if mark(other) == one {
			t.Fatalf("%s has the same mark", other)
		}
	}
}

// qits-5444: two replicas during a deployment. One that finds another image
// than its own does not replace it on a read, and one whose update waits
// learns that the other put it.
func TestTwoReplicasReplaceThePreparersOnce(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	img := "img@1"
	replica := func() *Target {
		tg := New(f, leases.LeaseSpec{Image: "img"})
		tg.Pin = func(context.Context) (string, error) { return img, nil }
		tg.RefreshEvery = time.Nanosecond
		return tg
	}
	a, b := replica(), replica()
	if err := errors.Join(a.SyncPreparer(ctx, false), b.SyncPreparer(ctx, true)); err != nil || f.puts != 1 {
		t.Fatal(err, f.puts)
	}
	img = "img@2"
	if err := errors.Join(a.SyncPreparer(ctx, true), b.SyncPreparer(ctx, true)); err != nil || !a.PreparerPendingUpdate() || !b.PreparerPendingUpdate() {
		t.Fatal(err)
	}
	if err := a.SyncPreparer(ctx, false); err != nil || f.puts != 2 {
		t.Fatal(err, f.puts)
	}
	if err := b.SyncPreparer(ctx, true); err != nil || b.PreparerPendingUpdate() || f.puts != 2 {
		t.Fatal("the other replica still waits", err, f.puts)
	}
	// b reads the preparer while the registry names a third image.
	f.preparer.Spec = &leases.LeaseSpec{Image: "img@other"}
	img = "img@3"
	if _, err := b.Preparer(ctx, "t-1"); err != nil || f.puts != 2 || !b.PreparerPendingUpdate() {
		t.Fatal("a read replaced the preparers", err, f.puts)
	}
}

// A request's container asks for no memory when it is made, grows by a
// resize, and counts as granted only what its runner has limited it to
// (qits-3945: rel-qargs-rr-19-c2 ran entity-exposure, 3000 MB, under the
// checkout's 1 GiB because the grant counted before docker update; and
// qrels-rr-109's checkout waited forever on a container made asking 6g).
func TestARequestLeaseAsksForNoMemoryAndCountsTheAppliedLimit(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	c, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-qargs-rr-19-c2", WorkKey: "rel-qargs-rr-19", Image: "img"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.created[0].ReleaseMemory; got == nil || *got != 0 {
		t.Fatalf("the c2 lease asked for %v MB", got)
	}
	if c.RequestedMB != 0 || c.GrantedMB != 0 {
		t.Fatalf("a new lease: %+v", c)
	}
	l := f.leases[c.ID]
	l.State = leases.StateRunning
	if c, err = tg.Resize(ctx, c.ID, 3000); err != nil || c.RequestedMB != 3000 || c.GrantedMB != 0 || c.HeldMB != 0 {
		t.Fatalf("a resize asked for: %+v %v", c, err)
	}
	// Granted in qits-system's store, still limited to the checkout's 1 GiB.
	three := 3000
	l.ReleaseMemory, l.ReleaseMemoryRequested = &three, nil
	gib := int64(1 << 30)
	l.MemoryLimitBytes = &gib
	if got, err := tg.Get(ctx, c.ID); err != nil || got.GrantedMB != 1024 || got.RequestedMB != 3000 || got.HeldMB != 3000 {
		t.Fatalf("a grant its runner has not applied counts: %+v %v", got, err)
	}
	l.MemoryLimitBytes = nil
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 0 {
		t.Fatalf("a grant with no limit reported counts: %+v", got)
	}
	applied := int64(3000) << 20
	l.MemoryLimitBytes = &applied
	got, err := tg.Get(ctx, c.ID)
	if err != nil || got.GrantedMB < 3000 || appliedMB(*l) < 3000 {
		t.Fatalf("the applied limit: %+v %v", got, err)
	}
	// Grown to 6000 in the store, the container still limited to 3000.
	six := 6000
	l.ReleaseMemory = &six
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 3000 || got.RequestedMB != 6000 || got.HeldMB != 6000 {
		t.Fatalf("a growth its runner has not applied: %+v", got)
	}
	// qits-3983: given back to 0 (the idle limit) and granted 2000 again at
	// once, while the runner still reports the 3000 before both. It may
	// apply the idle limit first: qits-system answers no limit until the
	// runner's report is for the 2000, and nothing is granted.
	two := 2000
	l.ReleaseMemory, l.MemoryLimitBytes = &two, nil
	// qits-4219: it holds the 2000 it asks for, so its ask waits for no
	// memory, though no command may start yet.
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 0 || got.RequestedMB != 2000 || got.HeldMB != 2000 {
		t.Fatalf("a shrink its runner has not applied counts: %+v", got)
	}
	idle := int64(128) << 20
	l.MemoryLimitBytes = &idle
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 128 {
		t.Fatalf("the idle limit on the way: %+v", got)
	}
	// qits-4348: the runner answers the 2000 with the 3000 it keeps, as a
	// smaller limit would kill something in the container. The grant counts,
	// never more than it.
	l.MemoryLimitBytes = &applied
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 2000 || got.RequestedMB != 2000 || got.HeldMB != 2000 {
		t.Fatalf("a limit its runner keeps above the grant: %+v", got)
	}
	// Grown past the kept limit: what the container has, until it grows.
	four := 4000
	l.ReleaseMemory = &four
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 3000 || got.RequestedMB != 4000 {
		t.Fatalf("a growth past the kept limit: %+v", got)
	}
	l.ReleaseMemory = &two
	exact := int64(2000) << 20
	l.MemoryLimitBytes = &exact
	if got, _ := tg.Get(ctx, c.ID); got.GrantedMB != 2000 {
		t.Fatalf("the grant applied: %+v", got)
	}
}

// qits-3950: the preparers are listed with their applied limits and
// resized like any lease; an older qits-system's refusal to resize a
// preparer is ErrFixed, and a growth that never fits says why.
func TestThePreparersAreListedAndResized(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{Image: "img"})
	if _, err := tg.Preparer(ctx, "t-1"); err != nil {
		t.Fatal(err)
	}
	six := int64(6000) << 20
	sixMB := 6000
	f.preparer.Leases[0].MemoryLimitBytes, f.preparer.Leases[0].ReleaseMemory = &six, &sixMB
	f.preparer.Leases = append(f.preparer.Leases, leases.Lease{ID: "prep-2", TargetID: "t-2", State: leases.StateEnded})
	cs, err := tg.Preparers(ctx)
	if err != nil || len(cs) != 1 || cs[0].ID != "prep-1" || cs[0].Root != PreparerRoot || cs[0].GrantedMB != 6000 {
		t.Fatalf("%+v %v", cs, err)
	}
	prep := f.preparer.Leases[0]
	f.leases[prep.ID] = &prep
	if c, err := tg.Resize(ctx, "prep-1", 0); err != nil || c.RequestedMB != 0 || c.Root != PreparerRoot {
		t.Fatalf("%+v %v", c, err)
	}
	f.err["ResizeLeaseMemory"] = &leases.Refused{Op: "resize", Status: 409, Code: "LEASE_IS_PREPARER"}
	if _, err := tg.Resize(ctx, "prep-1", 1000); !errors.Is(err, target.ErrFixed) {
		t.Fatal(err)
	}
	f.err["ResizeLeaseMemory"] = &leases.Refused{Op: "resize", Status: 409, Code: "RELEASE_MEMORY_NEVER_FITS",
		Message: "target t-1 offers 13000 MB of release memory, less than the 14000 MB asked"}
	var never *target.NeverFitsError
	if _, err := tg.Resize(ctx, "prep-1", 14000); !errors.As(err, &never) || !strings.Contains(never.Detail, "13000 MB") {
		t.Fatal(err)
	}
}

// qits-3510: a request's lease asked with GitReadOnly mounts its git store
// read-only (spec.mountPolicy GIT_READ_ONLY); without it, none. (A step
// that carries a token takes it as files: the step daemon's, qits-5338.)
func TestARequestLeaseIsIsolated(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	_, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a", Image: "img", GitReadOnly: true})
	if err != nil || f.created[0].Spec.MountPolicy != leases.MountPolicyGitReadOnly {
		t.Fatalf("%+v %v", f.created, err)
	}
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-b-c1", WorkKey: "rel-b", Image: "img"}); err != nil || f.created[1].Spec.MountPolicy != "" {
		t.Fatalf("%+v %v", f.created[1], err)
	}
}

// qits-4173: a request's lease carries release.yml's requires:, and one
// without it asks for none.
func TestARequestLeaseCarriesRequires(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{})
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a", Image: "img", Requires: []string{"kvm"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-b-c1", WorkKey: "rel-b", Image: "img"}); err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 2 || !slices.Equal(f.created[0].Requires, []string{"kvm"}) || f.created[1].Requires != nil {
		t.Fatalf("%+v", f.created)
	}
}

// The preparer's spec never carries a mount policy: it writes the store.
func TestThePreparerWritesTheStore(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{Image: "tools"})
	if _, err := tg.Preparer(ctx, "target-1"); err != nil {
		t.Fatal(err)
	}
	if f.preparer == nil || f.preparer.Spec == nil || f.preparer.Spec.MountPolicy != "" {
		t.Fatalf("the preparer's spec: %+v", f.preparer)
	}
}

// ranking is a lease client with qits-system-golib's SetLeasePriority
// (qits-3950): it moves a live lease's request, and answers found=false
// for one that no longer waits or runs.
type ranking struct {
	*fake
	asked []string
}

func (r *ranking) SetLeasePriority(_ context.Context, id string, priority int) (leases.Lease, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, fmt.Sprintf("%s=%d", id, priority))
	l, ok := r.leases[id]
	if !ok || !l.State.Live() {
		return leases.Lease{}, false, nil
	}
	l.Priority = priority
	return *l, true, nil
}

// Re-ranking moves the container's lease and never makes one: a lease
// that is gone answers false and nothing is created. A lease client
// without the call answers ErrFixed, and nothing is created either.
func TestReRankingNeverMakesALease(t *testing.T) {
	ctx := t.Context()
	r := &ranking{fake: newFake()}
	tg := New(r, leases.LeaseSpec{})
	c, err := tg.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a", Image: "img", Priority: 2})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := tg.Rerank(ctx, c.ID, 5); err != nil || !found || r.leases[c.ID].Priority != 5 {
		t.Fatalf("found %v, err %v, priority %d", found, err, r.leases[c.ID].Priority)
	}
	if _, _, err := r.EndLease(ctx, c.ID, "gone"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{c.ID, "lease-404"} {
		if found, err := tg.Rerank(ctx, id, 1); err != nil || found {
			t.Fatalf("%s: found %v, err %v", id, found, err)
		}
	}
	if len(r.created) != 1 {
		t.Fatalf("re-ranking made leases: %+v", r.created)
	}
	old := newFake()
	if _, err := New(old, leases.LeaseSpec{}).Rerank(ctx, "lease-1", 5); !errors.Is(err, target.ErrFixed) || len(old.created) != 0 {
		t.Fatalf("err %v, created %+v", err, old.created)
	}
}

// The step daemon's variables (qits-5338): set before the first put they ride
// on it; set again with the same values nothing changes; another value is
// owed, waits while the preparers are busy and is put once.
func TestThePreparersEnvIsPutOnce(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{Image: "img", Env: map[string]string{"REG": "r"}})
	tg.SetPreparerEnv(map[string]string{"D": "1"})
	if err := tg.SyncPreparer(ctx, false); err != nil || f.puts != 1 {
		t.Fatal(err, f.puts)
	}
	if got := f.preparer.Spec.Env; got["REG"] != "r" || got["D"] != "1" {
		t.Fatalf("%v", got)
	}
	tg.SetPreparerEnv(map[string]string{"D": "1"})
	if tg.PreparerPendingUpdate() {
		t.Fatal("the same values are owed")
	}
	if err := tg.SyncPreparer(ctx, false); err != nil || f.puts != 1 {
		t.Fatal(err, f.puts)
	}
	tg.SetPreparerEnv(map[string]string{"D": "2"})
	if !tg.PreparerPendingUpdate() {
		t.Fatal("a new value is not owed")
	}
	if err := tg.SyncPreparer(ctx, true); err != nil || f.puts != 1 {
		t.Fatal("a busy preparer is replaced", err, f.puts)
	}
	if err := tg.SyncPreparer(ctx, false); err != nil || f.puts != 2 || f.preparer.Spec.Env["D"] != "2" || f.preparer.Spec.Env["REG"] != "r" {
		t.Fatal(err, f.puts, f.preparer.Spec.Env)
	}
	if tg.PreparerPendingUpdate() {
		t.Fatal("still owed after the put")
	}
	if err := tg.SyncPreparer(ctx, false); err != nil || f.puts != 2 {
		t.Fatal(err, f.puts)
	}
}

func (f *fake) BeginImageBuild(_ context.Context, leaseID, buildID, image string) (leases.SharedImageBuild, error) {
	f.asked = append(f.asked, "begin "+leaseID+" "+buildID+" "+image)
	return leases.SharedImageBuild{Address: "tcp://shared:1", Detail: "d"}, f.buildErr
}

func (f *fake) EndImageBuild(_ context.Context, leaseID, buildID string) error {
	f.asked = append(f.asked, "end "+leaseID+" "+buildID)
	return f.buildErr
}

// qits-5338: the shared builder's refusal waits; a runner
// or a qits-system without the calls is told apart from a lease that is gone,
// and any other failure stays what it is.
func TestTheSharedBuilderIsAskedFor(t *testing.T) {
	f := &fake{}
	var s target.SharedBuilder = New(f, leases.LeaseSpec{})
	if a, why, err := s.BeginImageBuild(t.Context(), "l1", "b1", "x"); a != "tcp://shared:1" || why != "d" || err != nil {
		t.Fatal(a, why, err)
	}
	if err := s.EndImageBuild(t.Context(), "l1", "b1"); err != nil || !slices.Equal(f.asked, []string{"begin l1 b1 x", "end l1 b1"}) {
		t.Fatal(err, f.asked)
	}
	raw := errors.New("raw")
	for _, c := range []struct {
		status     int
		code       string
		begin, end error
	}{
		{409, leases.CodeImageBuildRefused, target.ErrNotReady, raw},
		{409, leases.CodeSharedBuilderUnsupported, target.ErrNoSharedBuilder, target.ErrNoSharedBuilder},
		{404, "", target.ErrNoSharedBuilder, target.ErrNoSharedBuilder},
		{405, "", target.ErrNoSharedBuilder, target.ErrNoSharedBuilder},
		{404, leases.CodeNoSuchLease, raw, target.ErrNotFound},
		{409, "TARGET_UNAVAILABLE", raw, raw},
		{504, "", raw, raw},
		{0, "", raw, raw},
	} {
		f.buildErr = &leases.Refused{Op: "x", Status: c.status, Code: c.code}
		is := func(err, want error) bool {
			if want == raw {
				return err == f.buildErr
			}
			return errors.Is(err, want)
		}
		if _, _, err := s.BeginImageBuild(t.Context(), "l1", "b1", "x"); !is(err, c.begin) {
			t.Errorf("begin %d %s: %v", c.status, c.code, err)
		}
		if err := s.EndImageBuild(t.Context(), "l1", "b1"); !is(err, c.end) {
			t.Errorf("end %d %s: %v", c.status, c.code, err)
		}
	}
}

// The nodes that are online are those whose runner is connected (qits-5338).
func TestWhoIsOnline(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	tg := New(f, leases.LeaseSpec{Image: "tools"})
	at := time.Now()
	f.targets = []leases.Target{{ID: "t-1", Connected: true, ConnectedSince: &at}, {ID: "t-2"}, {ID: "t-3", Connected: true}}
	up, err := tg.Online(ctx)
	if err != nil || len(up) != 2 || !up["t-1"].Equal(at) || !up["t-3"].IsZero() {
		t.Fatal(up, err)
	}
	f.err["ListTargets"] = errors.New("down")
	if _, err := tg.Online(ctx); err == nil {
		t.Fatal("no error")
	}
}
