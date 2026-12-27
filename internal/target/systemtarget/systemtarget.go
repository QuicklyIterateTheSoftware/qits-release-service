// Package systemtarget is the containers of a release target
// (target.Containers) on qits-system's leases API (qits-system-golib
// leases, qits-3601): the standing release preparer is the RELEASE lease
// qits-system keeps per target from one spec (PUT /release-preparer), a
// request's container is a RELEASE lease of 0 MB, both resized in place for
// each step (qits-3950). The steps themselves are not qits-system's: each
// container's first process is the step daemon, which runs them
// (internal/target/daemontarget, qits-5338).
//
// What does not map one to one:
//   - A container has no user per step: its steps run as its lease's user
//     (the preparer's spec, a request lease's spec). A preparer's memory is
//     the sum of its steps', resized as they start and end (qits-3950). An
//     older qits-system refuses that (LEASE_IS_PREPARER): target.ErrFixed,
//     and its steps share the preparer's fixed limit.
//   - A request whose node is full (RELEASE_TARGET_UNAVAILABLE) is
//     target.ErrTargetFull.
//   - The shared builder's refusal (IMAGE_BUILD_REFUSED) is
//     target.ErrNotReady: the build waits.
package systemtarget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// DefaultRefreshEvery is how often a pinned preparer image's tag is re-read
// from the registry.
const DefaultRefreshEvery = time.Minute

// The roots of a request's volume, as qits-system's runner mounts it. Both
// containers see the request's directory at <root>/<work key>, so a path
// written in the preparer is the same path in the request's lease.
const (
	// PreparerRoot holds one directory per work key in a preparer.
	PreparerRoot = "/work"
	// RequestRoot holds the request's own directory in its lease.
	RequestRoot = "/work"
)

// Leases is the part of the leases client the target calls.
type Leases interface {
	CreateLease(ctx context.Context, req leases.CreateLease) (leases.Lease, error)
	ListLeases(ctx context.Context, f leases.ListFilter) ([]leases.Lease, error)
	GetLease(ctx context.Context, id string) (leases.Lease, bool, error)
	EndLease(ctx context.Context, id, reason string) (leases.Lease, bool, error)
	ResizeLeaseMemory(ctx context.Context, leaseID string, memoryMB int) (leases.Lease, error)
	GetReleasePreparer(ctx context.Context) (leases.ReleasePreparer, error)
	PutReleasePreparer(ctx context.Context, spec leases.LeaseSpec) (leases.ReleasePreparer, error)
	ListTargets(ctx context.Context) ([]leases.Target, error)
	BeginImageBuild(ctx context.Context, leaseID, buildID, image string) (leases.SharedImageBuild, error)
	EndImageBuild(ctx context.Context, leaseID, buildID string) error
}

// Target drives qits-system's leases.
type Target struct {
	L Leases
	// Spec is the spec of the standing preparers. When Pin is set, Spec.Image
	// is replaced with the digest Pin resolves from the registry so runners
	// pull each new release-tools image instead of reusing a stale tag.
	Spec leases.LeaseSpec
	// Pin resolves the standing preparer's image tag to an immutable digest
	// reference. Nil keeps Spec.Image as configured (tests).
	Pin func(ctx context.Context) (string, error)
	// RefreshEvery is how often Pin is called again to detect a newer
	// preparer image. DefaultRefreshEvery when <= 0.
	RefreshEvery time.Duration
	// Now is the clock for RefreshEvery; time.Now when nil.
	Now func() time.Time
	// Logger records preparer image refreshes; slog.Default() when nil.
	Logger *slog.Logger

	mu  sync.Mutex
	put bool
	// record keeps the spec put last (RecordPreparer); nil in tests that do
	// not need it. unaccepted: qits-system is not known to have accepted the
	// spec written there, by this process or another one.
	record     target.PreparerRecord
	unaccepted bool
	// putImage is the image last put to qits-system for the standing preparer;
	// wantedImage is the newest image resolved by Pin (differing from putImage
	// while in-flight preparer commands drain before replacement).
	putImage    string
	wantedImage string
	checkedAt   time.Time
	// envOwed: SetPreparerEnv changed the spec after it was put; the
	// change waits for the preparers' commands as a newer image does.
	envOwed bool
	// adopted: the spec qits-system held was taken over as it is, by a new
	// process while commands ran under it (adopt). Its env's values are not
	// answered, so this process's own spec is put once nothing runs.
	adopted bool
	// preparers are the preparer leases' ids.
	preparers map[string]bool
}

var (
	_ target.Containers    = (*Target)(nil)
	_ target.SharedBuilder = (*Target)(nil)
)

// New is a target on l whose preparers run spec.
func New(l Leases, spec leases.LeaseSpec) *Target { return &Target{L: l, Spec: spec} }

func (t *Target) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Target) refreshEvery() time.Duration {
	if t.RefreshEvery > 0 {
		return t.RefreshEvery
	}
	return DefaultRefreshEvery
}

func (t *Target) log() *slog.Logger {
	if t.Logger != nil {
		return t.Logger
	}
	return slog.Default()
}

// PreparerPendingUpdate says a newer preparer image digest was resolved from
// the registry and is waiting for active preparer commands to finish before
// qits-system replaces the standing preparers.
func (t *Target) PreparerPendingUpdate() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.put && (t.envOwed || t.unaccepted || t.wantedImage != "" && t.wantedImage != t.putImage)
}

// RecordPreparer has every put of the preparers' spec written to r.
func (t *Target) RecordPreparer(r target.PreparerRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.record = r
}

func (t *Target) recorder() target.PreparerRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.record
}

func (t *Target) setUnaccepted(v bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unaccepted = v
}

// marked is spec with its mark in the env, and the mark: a hash of all of
// spec, so the same spec has the same mark in every process and replaces no
// preparer (qits-5451). spec's own env is not changed.
func marked(spec leases.LeaseSpec) (leases.LeaseSpec, string, error) {
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	delete(env, daemonproto.EnvPreparerSpec)
	spec.Env = env
	b, err := json.Marshal(spec) // a map's keys are sorted
	if err != nil {
		return spec, "", err
	}
	sum := sha256.Sum256(b)
	mark := hex.EncodeToString(sum[:])
	env[daemonproto.EnvPreparerSpec] = mark
	return spec, mark, nil
}

// putSpec puts spec with its mark. The mark is written down before the put, so
// that no process starts a command in a container of the spec before, and the
// hash qits-system answers after it. held is the hash it holds now. Until the
// hash is stored the put is owed, also when it may have arrived.
func (t *Target) putSpec(ctx context.Context, spec leases.LeaseSpec, held string) (leases.ReleasePreparer, error) {
	spec, mark, err := marked(spec)
	if err != nil {
		return leases.ReleasePreparer{}, err
	}
	r := t.recorder()
	if r == nil {
		return t.L.PutReleasePreparer(ctx, spec)
	}
	err = r.Write(ctx, mark, held)
	if err == nil || errors.Is(err, target.ErrUpdateWaits) {
		t.setUnaccepted(true)
	}
	if err != nil {
		return leases.ReleasePreparer{}, err
	}
	at := t.now()
	p, err := t.L.PutReleasePreparer(ctx, spec)
	if err != nil {
		return p, err
	}
	var changedAt *time.Time
	if p.SpecHash != held {
		changedAt = &at
	}
	if err := r.Accept(ctx, mark, p.SpecHash, changedAt); err != nil {
		return p, fmt.Errorf("the preparers' spec was put and its hash not stored; it is put again: %w", err)
	}
	t.setUnaccepted(false)
	return p, nil
}

// SetPreparerEnv adds env to the standing preparers' spec, over what it
// holds (qits-5338: the step daemon's variables). Set before the first put,
// it rides on that put; set later with another value, it is owed: it waits
// like a newer image (PreparerPendingUpdate) and is put once, when the
// preparers' commands drained. The same values again change nothing.
func (t *Target) SetPreparerEnv(env map[string]string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	merged := make(map[string]string, len(t.Spec.Env)+len(env))
	maps.Copy(merged, t.Spec.Env)
	maps.Copy(merged, env)
	if maps.Equal(merged, t.Spec.Env) {
		return
	}
	t.Spec.Env = merged
	if t.put {
		t.envOwed = true
	}
}

// spec is a copy of Spec, read under the lock SetPreparerEnv writes it
// under. Its Env is never written in place, only replaced.
func (t *Target) spec() leases.LeaseSpec {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Spec
}

// SyncPreparer resolves the preparer image digest (on startup and every
// RefreshEvery) and puts the updated spec to qits-system so standing preparers
// automatically roll onto new release-tools releases. When busy is true and a
// pinned spec was already put, the replacement waits for active preparer
// commands to drain instead of cutting them mid-flight. A new process that
// finds the spec another one put does the same (qits-5444): busy, it takes that
// one over as it stands, and a newer image waits.
func (t *Target) SyncPreparer(ctx context.Context, busy bool) error {
	_, _, err := t.syncPreparer(ctx, busy)
	return err
}

func (t *Target) syncPreparer(ctx context.Context, busy bool) (leases.ReleasePreparer, bool, error) {
	r := t.recorder()
	if r != nil {
		// Read anew each time: another process may have left it, or put it.
		un, err := r.Unaccepted(ctx)
		if err != nil {
			return leases.ReleasePreparer{}, false, err
		}
		t.setUnaccepted(un)
	}
	t.mu.Lock()
	put := t.put
	putImage := t.putImage
	wantedImage := t.wantedImage
	checkedAt := t.checkedAt
	t.mu.Unlock()

	now := t.now()
	if t.Pin != nil && (!put || checkedAt.IsZero() || now.Sub(checkedAt) >= t.refreshEvery()) {
		img, err := t.Pin(ctx)
		if err != nil {
			if !put {
				return leases.ReleasePreparer{}, false, err
			}
			t.mu.Lock()
			t.checkedAt = now
			t.mu.Unlock()
			t.log().Warn("could not refresh release preparer image; keeping current digest", "image", putImage, "error", err)
			return leases.ReleasePreparer{}, false, nil
		}
		t.mu.Lock()
		t.checkedAt = now
		t.wantedImage = img
		wantedImage = img
		t.mu.Unlock()
	} else if t.Pin == nil && wantedImage == "" {
		t.mu.Lock()
		t.wantedImage = t.Spec.Image
		wantedImage = t.Spec.Image
		t.mu.Unlock()
	}
	t.mu.Lock()
	owed, adopted := t.envOwed || t.unaccepted, t.adopted
	t.mu.Unlock()

	if put && wantedImage == putImage && !owed && (busy || !adopted) {
		return leases.ReleasePreparer{}, false, nil
	}
	held := ""
	if busy || r != nil {
		cur, err := t.L.GetReleasePreparer(ctx)
		if err != nil {
			return leases.ReleasePreparer{}, false, err
		}
		if busy && (t.adopt(cur, wantedImage) || put) {
			return cur, true, nil
		}
		// Busy, qits-system holds no spec: there is nothing to cut off.
		held = cur.SpecHash
	}

	spec := t.spec()
	spec.Image = wantedImage
	p, err := t.putSpec(ctx, spec, held)
	if err != nil {
		return leases.ReleasePreparer{}, false, err
	}
	t.mu.Lock()
	prev := t.putImage
	t.put = true
	t.putImage = wantedImage
	// What was owed is put, unless the env changed again meanwhile.
	if maps.Equal(spec.Env, t.Spec.Env) {
		t.envOwed, t.adopted = false, false
	}
	t.mu.Unlock()
	if prev != "" && prev != wantedImage {
		t.log().Info("updated standing release preparer image", "previous", prev, "image", wantedImage)
	} else if prev == "" && t.Pin != nil {
		t.log().Info("configured standing release preparer image", "image", wantedImage)
	}
	return p, true, nil
}

// adopt takes over cur, the spec qits-system holds, while commands may run
// under it: false when it holds none. A process that put none yet follows it,
// with this process's env owed when it names other variables. One whose own
// update waits only learns whether another replica put it already.
func (t *Target) adopt(cur leases.ReleasePreparer, want string) bool {
	if cur.OwnerApp == "" || cur.Spec == nil || cur.Spec.Image == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.put {
		t.put, t.adopted, t.putImage = true, true, cur.Spec.Image
		t.envOwed = !slices.Equal(envNames(cur.Spec.Env), envNames(t.Spec.Env))
	} else if cur.Spec.Image == want {
		t.putImage = want
	}
	return true
}

// envNames are env's names, sorted, without the spec's mark: each put adds it,
// and this process's own env never holds it.
func envNames(env map[string]string) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(env)), func(k string) bool { return k == daemonproto.EnvPreparerSpec })
}

// replacing is the preparer of a target whose container is exchanged.
func replacing(targetID string) target.Container {
	return target.Container{TargetID: targetID, State: target.Queued, Root: PreparerRoot, Detail: target.ReplacingDetail}
}

// Preparer answers the standing preparer of targetID, putting the pinned spec
// first when qits-system holds none. It replaces none that is there, as it
// does not know what runs in it: SyncPreparer does, once told that nothing
// runs (qits-5444).
func (t *Target) Preparer(ctx context.Context, targetID string) (target.Container, error) {
	t.mu.Lock()
	put := t.put
	t.mu.Unlock()

	var p leases.ReleasePreparer
	var haveP bool
	var err error
	if !put {
		p, haveP, err = t.syncPreparer(ctx, true)
		if errors.Is(err, target.ErrUpdateWaits) {
			return replacing(targetID), nil
		}
		if err != nil {
			return target.Container{}, err
		}
	}
	if !haveP {
		if p, err = t.L.GetReleasePreparer(ctx); err != nil {
			return target.Container{}, err
		}
		t.mu.Lock()
		want := t.putImage
		t.mu.Unlock()
		switch {
		case p.OwnerApp == "":
			spec := t.spec()
			if want != "" {
				spec.Image = want
			}
			p, err = t.putSpec(ctx, spec, p.SpecHash)
			if errors.Is(err, target.ErrUpdateWaits) {
				return replacing(targetID), nil
			}
			if err != nil {
				return target.Container{}, err
			}
			t.mu.Lock()
			t.put = true
			if maps.Equal(spec.Env, t.Spec.Env) {
				t.envOwed = false
			}
			if want != "" {
				t.putImage = want
			}
			t.mu.Unlock()
		case t.Pin != nil && want != "" && p.Spec != nil && p.Spec.Image != want:
			// Another replica (or an older process) put a different spec. Ask
			// the registry what the tag resolves to now so replicas never
			// downgrade each other.
			if img, perr := t.Pin(ctx); perr == nil {
				t.mu.Lock()
				t.checkedAt, t.wantedImage, t.putImage = t.now(), img, p.Spec.Image
				t.mu.Unlock()
			}
		}
	}
	l, ok, err := t.preparerOn(ctx, p, targetID)
	if err != nil {
		return target.Container{}, err
	}
	if !ok {
		return target.Container{TargetID: targetID, State: target.Queued, Root: PreparerRoot,
			Detail: "qits-system keeps no preparer on this target yet"}, nil
	}
	t.mu.Lock()
	want := t.putImage
	t.mu.Unlock()
	if l.State == leases.StateRunning && want != "" && l.Spec != nil && l.Spec.Image != "" && l.Spec.Image != want {
		return replacing(targetID), nil
	}
	t.mu.Lock()
	if t.preparers == nil {
		t.preparers = map[string]bool{}
	}
	t.preparers[l.ID] = true
	t.mu.Unlock()
	c := containerOf(l, PreparerRoot)
	c.SpecHash = p.SpecHash
	return c, nil
}

// preparerOn is the preparer of p on targetID: the one that runs there, or
// the one that waits, pinned there. One that waits is found by its target's
// name. With a waiting preparer whose target has no name that can be read, a
// target without another preparer is answered with an error, not with none
// (system.ErrUnnamed): the caller asks again. This service makes no preparer
// either way; qits-system keeps one on each target.
func (t *Target) preparerOn(ctx context.Context, p leases.ReleasePreparer, targetID string) (leases.Lease, bool, error) {
	name, read, unnamed := "", false, ""
	for _, l := range p.Leases {
		if l.TargetID != "" {
			if l.TargetID == targetID {
				return l, true, nil
			}
			continue
		}
		if l.PinTargetName == "" {
			unnamed = l.ID
			continue
		}
		if !read {
			list, err := t.L.ListTargets(ctx)
			if err != nil {
				return leases.Lease{}, false, err
			}
			for _, on := range list {
				if on.ID == targetID {
					name = on.Name
				}
			}
			read = true
		}
		if name == l.PinTargetName {
			return l, true, nil
		}
	}
	if unnamed != "" {
		return leases.Lease{}, false, fmt.Errorf("the preparer %s waits: %w", unnamed, system.ErrUnnamed)
	}
	return leases.Lease{}, false, nil
}

// Start asks for a request's lease of 0 MB (qits-system limits it to its
// checkout limit; Resize grows it for a command), or answers the live one
// of its owner ref.
//
// With Spec.GitReadOnly the lease mounts the request's git store read-only
// (qits-3510): what runs in a request's container is the repository's code
// and what it pulls in, and none of it may write the store the checkout and
// the pushes trust. Only the preparer, which runs the platform's code
// alone, writes it.
func (t *Target) Start(ctx context.Context, s target.Spec) (target.Container, error) {
	zero := 0
	req := leases.CreateLease{SlotType: leases.SlotRelease, OwnerRef: s.OwnerRef, WorkKey: s.WorkKey, ReleaseMemory: &zero,
		Priority:  s.Priority,
		ProjectID: s.ProjectID, Repository: system.LeaseRepository(s.ProjectID, s.Repository),
		Spec:     leases.LeaseSpec{Image: s.Image, User: s.User, Env: s.Env},
		Requires: s.Requires}
	if s.GitReadOnly {
		req.Spec.MountPolicy = leases.MountPolicyGitReadOnly
	}
	l, err := t.L.CreateLease(ctx, req)
	if r, ok := leases.AsRefused(err); ok && r.Code == leases.CodeLeaseExists {
		var found bool
		if l, found, err = t.byOwner(ctx, s.OwnerRef); err == nil && !found {
			err = fmt.Errorf("qits-system holds a lease for %s and lists none", s.OwnerRef)
		}
	}
	if leases.HasCode(err, leases.CodeReleaseTargetUnavailable) {
		return target.Container{}, fmt.Errorf("%w: %v", target.ErrTargetFull, err)
	}
	if err != nil {
		return target.Container{}, err
	}
	return containerOf(l, RequestRoot), nil
}

func (t *Target) byOwner(ctx context.Context, ref string) (leases.Lease, bool, error) {
	list, err := t.L.ListLeases(ctx, leases.ListFilter{SlotType: leases.SlotRelease})
	if err != nil {
		return leases.Lease{}, false, err
	}
	for _, l := range list {
		if l.OwnerRef == ref && l.State.Live() {
			return l, true, nil
		}
	}
	return leases.Lease{}, false, nil
}

// Get reads a container.
func (t *Target) Get(ctx context.Context, id string) (target.Container, error) {
	l, found, err := t.L.GetLease(ctx, id)
	if err != nil {
		return target.Container{}, err
	}
	if !found {
		return target.Container{}, target.ErrNotFound
	}
	return containerOf(l, t.root(id)), nil
}

func (t *Target) root(leaseID string) string {
	if t.isPreparer(leaseID) {
		return PreparerRoot
	}
	return RequestRoot
}

// isPreparer says whether leaseID is a standing preparer's lease.
func (t *Target) isPreparer(leaseID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.preparers[leaseID]
}

// containerOf maps a lease onto a container.
func containerOf(l leases.Lease, root string) target.Container {
	c := target.Container{ID: l.ID, TargetID: l.TargetID, Detail: l.Detail, Root: root}
	switch l.State {
	case leases.StateQueued:
		c.State = target.Queued
	case leases.StateGranted:
		c.State = target.Starting
	case leases.StateRunning:
		c.State = target.Running
	default:
		c.State = target.Ended
	}
	if l.ReleaseMemory != nil {
		c.GrantedMB, c.RequestedMB = *l.ReleaseMemory, *l.ReleaseMemory
	}
	if l.ReleaseMemoryRequested != nil {
		c.RequestedMB = *l.ReleaseMemoryRequested
	}
	if l.State == leases.StateQueued {
		// A queued lease holds nothing of what it asks for.
		c.GrantedMB = 0
	}
	c.HeldMB = c.GrantedMB
	if l.State == leases.StateRunning && c.GrantedMB > 0 {
		c.GrantedMB = min(c.GrantedMB, appliedMB(l))
	}
	return c
}

// A limit above the grant is one the runner keeps, and counts as the grant
// (qits-4348): while a smaller limit would kill something in the container,
// the runner leaves the larger one, for as long as that takes. A command
// that needs no more than its grant starts under it.
//
// A limit from before the grant is not told here but by qits-system, which
// answers none (qits-3983). When a command ends, its memory is given back
// at once: the container goes to what still runs, the 128m idle limit when nothing does. A command
// of the same container that waited is granted its memory again at once,
// while the runner still reports the old, larger limit; it then applies
// the idle limit and only after that the new one. Counted as applied, the
// command started under the idle limit: qcons-rr-30's
// golden-recordings-maven (step 75002, 6000 MB) on workstation at
// 2026-12-16 09:41Z started one second after entity-exposure ended, and its
// JVM, which sizes its heap from the limit it starts under, ran out of
// heap in javac. Since then qits-system numbers each limit it asks for, the
// runner names the number its limit answers, and MemoryLimitBytes is null
// until that is the current one: a shrink still to come reads as 0 MB. A
// limit reported without a number, as by an older runner, is answered as it
// is, so there a shrink still to come reads as kept.
//
// appliedMB is the release memory a running request lease's container is
// limited to now: the limit its runner last applied and reported, in MB as
// qits-system writes it (<MB>m, MiB). 0 until the runner reported one.
//
// qits-system grants a resize in its own store at once (or when its pool
// has room) and the runner applies it to the container with docker update
// seconds later. Counted at the grant, a command started under the old
// limit: on target 983a0438 at 2026-12-15 01:21:20Z rel-qargs-rr-19-c2
// started entity-exposure (3000 MB) in a container still limited to the
// checkout's 1 GiB, and the kernel killed its go compile six times before
// the runner set 6000m at 01:21:37Z; at 01:21:53Z another command started
// 2 s before its 3000m landed (qits-3945). Only what the container is
// limited to counts as granted.
func appliedMB(l leases.Lease) int {
	if l.MemoryLimitBytes == nil || *l.MemoryLimitBytes <= 0 {
		return 0
	}
	return int(*l.MemoryLimitBytes / (1 << 20))
}

// Online answers the targets whose runner is connected, and since when; zero
// when qits-system does not say.
func (t *Target) Online(ctx context.Context) (map[string]time.Time, error) {
	list, err := t.L.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	up := map[string]time.Time{}
	for _, on := range list {
		if on.Connected {
			up[on.ID] = time.Time{}
			if on.ConnectedSince != nil {
				up[on.ID] = *on.ConnectedSince
			}
		}
	}
	return up, nil
}

// BeginImageBuild asks for the shared builder of the node containerID is on.
func (t *Target) BeginImageBuild(ctx context.Context, containerID, buildID, image string) (address, why string, err error) {
	b, err := t.L.BeginImageBuild(ctx, containerID, buildID, image)
	if leases.HasCode(err, leases.CodeImageBuildRefused) {
		return "", "", fmt.Errorf("%w: %v", target.ErrNotReady, err)
	}
	return b.Address, b.Detail, noSharedBuilder(err)
}

// EndImageBuild says a build BeginImageBuild began is over.
func (t *Target) EndImageBuild(ctx context.Context, containerID, buildID string) error {
	err := noSharedBuilder(t.L.EndImageBuild(ctx, containerID, buildID))
	if errors.Is(err, target.ErrNoSharedBuilder) {
		return err
	}
	return notFound(err)
}

// noSharedBuilder maps the answers of a runner, or a qits-system, that does not
// know the calls onto target.ErrNoSharedBuilder. An older qits-system answers
// the path 404 or 405 without a code.
func noSharedBuilder(err error) error {
	r, ok := leases.AsRefused(err)
	if ok && (r.Code == leases.CodeSharedBuilderUnsupported || r.Code == "" && (r.Status == 404 || r.Status == 405)) {
		return fmt.Errorf("%w: %v", target.ErrNoSharedBuilder, err)
	}
	return err
}

// notFound maps qits-system's 404 onto target.ErrNotFound.
func notFound(err error) error {
	if r, ok := leases.AsRefused(err); ok && r.Status == 404 {
		return target.ErrNotFound
	}
	return err
}

// Codes of qits-system's resize refusals (qits-3950).
const (
	// codeLeaseIsPreparer: an older qits-system keeps a preparer's memory
	// fixed.
	codeLeaseIsPreparer = "LEASE_IS_PREPARER"
	// codeNeverFits: more than the target's whole release memory.
	codeNeverFits = "RELEASE_MEMORY_NEVER_FITS"
)

// prioritizer is a lease client that re-ranks a lease; qits-system-golib
// has it from qits-3950 on.
type prioritizer interface {
	SetLeasePriority(ctx context.Context, leaseID string, priority int) (leases.Lease, bool, error)
}

// Rerank moves the container's lease, and every live lease of its request,
// to priority (PUT /leases/{id}/priority). It never makes a lease: a lease
// that no longer waits or runs answers found=false. A lease client without
// the call answers target.ErrFixed.
func (t *Target) Rerank(ctx context.Context, containerID string, priority int) (bool, error) {
	p, ok := t.L.(prioritizer)
	if !ok {
		return false, target.ErrFixed
	}
	// A qits-system without the API answers 404 for its path: found=false,
	// and nothing is made either way.
	_, found, err := p.SetLeasePriority(ctx, containerID, priority)
	return found, err
}

// Resize asks for mb of release memory in place, for a request's container
// or a preparer.
func (t *Target) Resize(ctx context.Context, containerID string, mb int) (target.Container, error) {
	l, err := t.L.ResizeLeaseMemory(ctx, containerID, mb)
	if r, ok := leases.AsRefused(err); ok {
		switch r.Code {
		case codeLeaseIsPreparer:
			return target.Container{}, target.ErrFixed
		case codeNeverFits:
			return target.Container{}, &target.NeverFitsError{Detail: r.Message}
		}
	}
	if err != nil {
		return target.Container{}, notFound(err)
	}
	return containerOf(l, t.root(containerID)), nil
}

// Preparers answers every live standing preparer qits-system keeps for
// this service.
func (t *Target) Preparers(ctx context.Context) ([]target.Container, error) {
	p, err := t.L.GetReleasePreparer(ctx)
	if err != nil {
		return nil, err
	}
	var out []target.Container
	for _, l := range p.Leases {
		if !l.State.Live() {
			continue
		}
		t.mu.Lock()
		if t.preparers == nil {
			t.preparers = map[string]bool{}
		}
		t.preparers[l.ID] = true
		t.mu.Unlock()
		c := containerOf(l, PreparerRoot)
		c.SpecHash = p.SpecHash
		out = append(out, c)
	}
	return out, nil
}

// End ends a request's lease; one gone is no error.
func (t *Target) End(ctx context.Context, containerID, reason string) error {
	_, _, err := t.L.EndLease(ctx, containerID, leases.CutReason(strings.TrimSpace(reason)))
	return err
}
