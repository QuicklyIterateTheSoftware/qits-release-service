// Package systemtarget is target.Target on qits-system's leases API
// (qits-system-golib leases, qits-3601): the standing release preparer is
// the RELEASE lease qits-system keeps per target from one spec (PUT
// /release-preparer), a request's container is a RELEASE lease of 0 MB
// that is resized in place, and a command is an exec in either.
//
// What does not map one to one:
//   - An exec's id is qits-system's. The caller's id rides as the start's
//     key (execKey): running the same id again finds the command already
//     started, also after a restart.
//   - A command has no user of its own: it runs as its lease's user (the
//     preparer's spec, a request lease's spec). Exec.User and
//     Exec.MemoryMB are not sent; a preparer command shares the
//     preparer's fixed limit (6144 MB).
//   - FAILED (its shell died, its container was recreated, its lease
//     stopped) is target.ExecLost.
//   - EXEC_BUSY and EXEC_LIMIT are target.ErrBusy: the command waits.
//   - EXEC_REFUSED is target.ErrNotReady: the command waits. The runner
//     refuses a preparer command until it has made the request's
//     directory; qits-release's own values never draw any other refusal.
//   - A command qits-system marked FAILED that never reached its runner
//     (a refused start: no start time) is no command: qits-system gives
//     its key to the next start, and it is run again.
package systemtarget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-system-golib/leases"
)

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
	StartExec(ctx context.Context, leaseID string, req leases.StartExec) (leases.Exec, error)
	FindExecs(ctx context.Context, leaseID, key string) ([]leases.Exec, error)
	GetExec(ctx context.Context, leaseID, execID string) (leases.Exec, bool, error)
	CancelExec(ctx context.Context, leaseID, execID string) (leases.Exec, error)
	ExecLogPage(ctx context.Context, leaseID, execID string, cursor int64) (leases.ExecLogPage, error)
	GetReleasePreparer(ctx context.Context) (leases.ReleasePreparer, error)
	PutReleasePreparer(ctx context.Context, spec leases.LeaseSpec) (leases.ReleasePreparer, error)
}

// Target drives qits-system's leases.
type Target struct {
	L Leases
	// Preparer is the spec of the standing preparers, put once per process.
	Spec leases.LeaseSpec

	mu  sync.Mutex
	put bool
	// ids maps lease/caller exec id to qits-system's exec id.
	ids map[string]string
	// preparers are the preparer leases' ids.
	preparers map[string]bool
}

var _ target.Target = (*Target)(nil)

// New is a target on l whose preparers run spec.
func New(l Leases, spec leases.LeaseSpec) *Target { return &Target{L: l, Spec: spec} }

// Preparer answers the standing preparer of targetID, putting the spec
// first when qits-system holds another or none.
func (t *Target) Preparer(ctx context.Context, targetID string) (target.Container, error) {
	t.mu.Lock()
	put := t.put
	t.mu.Unlock()
	var p leases.ReleasePreparer
	var err error
	if put {
		p, err = t.L.GetReleasePreparer(ctx)
	}
	if err == nil && (!put || p.OwnerApp == "") {
		if p, err = t.L.PutReleasePreparer(ctx, t.Spec); err == nil {
			t.mu.Lock()
			t.put = true
			t.mu.Unlock()
		}
	}
	if err != nil {
		return target.Container{}, err
	}
	l, ok := p.PreparerOn(targetID)
	if !ok {
		return target.Container{TargetID: targetID, State: target.Queued, Root: PreparerRoot,
			Detail: "qits-system keeps no preparer on this target yet"}, nil
	}
	t.mu.Lock()
	if t.preparers == nil {
		t.preparers = map[string]bool{}
	}
	t.preparers[l.ID] = true
	t.mu.Unlock()
	return containerOf(l, PreparerRoot), nil
}

// Start asks for a request's lease of 0 MB, or answers the live one of its
// owner ref.
func (t *Target) Start(ctx context.Context, s target.Spec) (target.Container, error) {
	zero := 0
	req := leases.CreateLease{SlotType: leases.SlotRelease, OwnerRef: s.OwnerRef, WorkKey: s.WorkKey, ReleaseMemory: &zero,
		ProjectID: s.ProjectID, Repository: system.LeaseRepository(s.ProjectID, s.Repository),
		Spec: leases.LeaseSpec{Image: s.Image, User: s.User, Env: s.Env}}
	l, err := t.L.CreateLease(ctx, req)
	if r, ok := leases.AsRefused(err); ok && r.Code == leases.CodeLeaseExists {
		var found bool
		if l, found, err = t.byOwner(ctx, s.OwnerRef); err == nil && !found {
			err = fmt.Errorf("qits-system holds a lease for %s and lists none", s.OwnerRef)
		}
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
	return c
}

// execKey is the start key of the caller's id: the id itself when
// qits-system takes it, else a digest of it.
func execKey(id string) string {
	if leases.CheckExecKey(id) == nil {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h-" + hex.EncodeToString(sum[:])
}

// Run starts a command, or answers the one of the same id.
func (t *Target) Run(ctx context.Context, containerID string, e target.Exec) (target.ExecState, error) {
	if x, found, err := t.find(ctx, containerID, e.ID); err != nil || found {
		return stateOf(e.ID, x), err
	}
	req := leases.StartExec{Script: e.Script, Env: e.Env, Workdir: e.Workdir, Key: execKey(e.ID)}
	if t.isPreparer(containerID) {
		req.WorkKey = e.WorkKey
	}
	x, err := t.L.StartExec(ctx, containerID, req)
	if errors.Is(err, leases.ErrExecBusy) || errors.Is(err, leases.ErrExecLimit) {
		return target.ExecState{}, fmt.Errorf("%w: %v", target.ErrBusy, err)
	}
	if leases.HasCode(err, leases.CodeExecRefused) {
		return target.ExecState{}, fmt.Errorf("%w: %v", target.ErrNotReady, err)
	}
	if err != nil {
		return target.ExecState{}, err
	}
	t.remember(containerID, e.ID, x.ID)
	return stateOf(e.ID, x), nil
}

func (t *Target) remember(containerID, id, execID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ids == nil {
		t.ids = map[string]string{}
	}
	t.ids[containerID+"/"+id] = execID
}

// find answers the command of the caller's id: remembered, else looked up
// by its key. Never the lease's whole list: a preparer runs thousands of
// commands, more than one answer holds (qits-3545).
func (t *Target) find(ctx context.Context, containerID, id string) (leases.Exec, bool, error) {
	t.mu.Lock()
	execID, ok := t.ids[containerID+"/"+id]
	t.mu.Unlock()
	if ok {
		x, found, err := t.L.GetExec(ctx, containerID, execID)
		if err != nil || found && !neverStarted(x) {
			return x, found && !neverStarted(x), err
		}
	}
	list, err := t.L.FindExecs(ctx, containerID, execKey(id))
	if err != nil {
		return leases.Exec{}, false, err
	}
	for i := len(list) - 1; i >= 0; i-- {
		if !neverStarted(list[i]) {
			t.remember(containerID, id, list[i].ID)
			return list[i], true, nil
		}
	}
	return leases.Exec{}, false, nil
}

// neverStarted says whether x is a start its runner refused or never
// answered: FAILED with no start time. It ran nothing.
func neverStarted(x leases.Exec) bool { return x.State == leases.ExecFailed && x.StartedAt == nil }

// stateOf maps a command onto an exec state, under the caller's id.
func stateOf(id string, x leases.Exec) target.ExecState {
	s := target.ExecState{ID: id, ExitCode: x.ExitCode, StartedAt: x.StartedAt, EndedAt: x.EndedAt}
	s.OOMKilled = x.OOMKilled != nil && *x.OOMKilled
	switch x.State {
	case leases.ExecRunning:
		s.State = target.ExecRunning
	case leases.ExecExited:
		s.State = target.ExecExited
	case leases.ExecCancelled:
		s.State = target.ExecCancelled
	default:
		s.State = target.ExecLost
	}
	return s
}

// State reads a command.
func (t *Target) State(ctx context.Context, containerID, id string) (target.ExecState, error) {
	x, found, err := t.find(ctx, containerID, id)
	if err != nil {
		return target.ExecState{}, notFound(err)
	}
	if !found {
		return target.ExecState{}, target.ErrNotFound
	}
	return stateOf(id, x), nil
}

// notFound maps qits-system's 404 onto target.ErrNotFound.
func notFound(err error) error {
	if r, ok := leases.AsRefused(err); ok && r.Status == 404 {
		return target.ErrNotFound
	}
	return err
}

// Log reads one page of a command's log; after is a byte offset.
func (t *Target) Log(ctx context.Context, containerID, id, after string) (target.LogPage, error) {
	var cursor int64
	if after != "" {
		n, err := strconv.ParseInt(after, 10, 64)
		if err != nil || n < 0 {
			return target.LogPage{}, fmt.Errorf("%q is no log cursor", after)
		}
		cursor = n
	}
	x, found, err := t.find(ctx, containerID, id)
	if err != nil {
		return target.LogPage{}, notFound(err)
	}
	if !found {
		return target.LogPage{}, target.ErrNotFound
	}
	p, err := t.L.ExecLogPage(ctx, containerID, x.ID, cursor)
	if err != nil {
		return target.LogPage{}, notFound(err)
	}
	out := target.LogPage{Text: p.Text}
	if p.Truncated {
		out.Next = strconv.FormatInt(p.Cursor, 10)
	}
	return out, nil
}

// Cancel stops a command; one gone is no error.
func (t *Target) Cancel(ctx context.Context, containerID, id string) error {
	x, found, err := t.find(ctx, containerID, id)
	if err != nil {
		return notFound(err)
	}
	if !found {
		return target.ErrNotFound
	}
	_, err = t.L.CancelExec(ctx, containerID, x.ID)
	return notFound(err)
}

// Resize asks for mb of release memory in place.
func (t *Target) Resize(ctx context.Context, containerID string, mb int) (target.Container, error) {
	l, err := t.L.ResizeLeaseMemory(ctx, containerID, mb)
	if err != nil {
		return target.Container{}, notFound(err)
	}
	return containerOf(l, RequestRoot), nil
}

// End ends a request's lease; one gone is no error.
func (t *Target) End(ctx context.Context, containerID, reason string) error {
	_, _, err := t.L.EndLease(ctx, containerID, leases.CutReason(strings.TrimSpace(reason)))
	t.mu.Lock()
	for k := range t.ids {
		if strings.HasPrefix(k, containerID+"/") {
			delete(t.ids, k)
		}
	}
	t.mu.Unlock()
	return err
}
