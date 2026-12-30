// Package targettest is a release target for tests: a preparer and request
// containers whose commands run for real, as local bash processes, on
// directories that stand in for the volumes.
package targettest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit/steptmp"
)

// Ran is one command a container was given.
type Ran struct {
	ContainerID string
	Preparer    bool
	WorkKey     string
	ExecID      string
	Env         map[string]string
	Script      string
	Workdir     string
	MemoryMB    int
	// SecretFiles: the command took its secrets as files (qits-3510).
	SecretFiles bool
}

// PreparerRoot is where the fake's preparer shows the volumes: one
// directory per work key, as qits-system-runner-daemon's /work.
const PreparerRoot = "/work"

// Fake is a target. Volume maps a work key to its directory; Env is the
// environment every process starts with (PATH first); Tmp holds each
// container's /tmp.
type Fake struct {
	Volume func(workKey string) string
	Env    []string
	Tmp    string
	// Capacity is the release memory of the target in MB, the preparer's
	// and every request container's together (qits-3950); 0 is no limit.
	// A Resize past what is free is granted later, oldest ask first, as
	// qits-system grants it; one past Capacity is refused.
	Capacity int
	// KeepMB turns on qits-system's run order (qits-3950): asks go by
	// their request's start (its first container), the preparer's by the
	// oldest request's, then by ask time; and a request with a live
	// container keeps max(its peak, KeepMB) less what it holds, which no
	// request that started after it may take. 0 is plain ask order.
	KeepMB int
	// FixedPreparer is an older qits-system: the preparer's memory is
	// fixed and a Resize of it is target.ErrFixed.
	FixedPreparer bool
	// IdleFloorMB, with SetMemory, is what a request container holds of
	// Memory when it holds less, as qits-system holds an idle one at its
	// floor (release.idle-memory, 128 MB) whatever limit it started at.
	// 0: it holds its start limit.
	IdleFloorMB int
	// Hold keeps new request containers STARTING until Release.
	Hold bool
	// Queue keeps new request containers QUEUED until Release.
	Queue bool
	// Where names the target a request container goes on: the one that
	// holds its work key's volume (qits-3964). Nil, or "", is target-1.
	Where func(workKey string) string
	// PerTarget makes Capacity each target's own (qits-3964), and asks wait
	// in order on their own target only; Take holds on target-1.
	PerTarget bool
	// Refuse, when set and it answers an error, refuses a new request
	// container with it, as qits-system refuses the container of a request
	// that resumes onto a full node (qits-4037, target.ErrTargetFull).
	Refuse func(s target.Spec) error
	// Closed, when set, is why a target starts no new request container
	// now, "" when it does: one asked there is QUEUED with those words, as
	// qits-system queues it while the target is in maintenance (qits-5200).
	// It is called with the fake's lock held.
	Closed func(targetID string) string
	// PageBytes, when set, pages a command's log by byte offsets, at most
	// this many bytes a page, as qits-system's runner does (qits-3984).
	PageBytes int
	// LogHook, when set, is given each log page read of command execID
	// before it is answered, and answers it instead: an error stands for
	// the target refusing the read, as the step daemon withholds the log of
	// a step that took a secret once it restarted (target.ErrLogWithheld,
	// qits-4267). It is called with the fake's lock held.
	LogHook  func(execID string, page target.LogPage) (target.LogPage, error)
	logReads int
	// ShrinkKills, when set and it answers true for a request container
	// whose memory is given back down to mb, ends that container, and its
	// commands' logs with it: the kernel kills a container whose processes
	// use more than the limit it shrinks to (qits-4050, qrels-rr-154). It
	// is called with the fake's lock held.
	ShrinkKills func(c target.Container, mb int) bool
	// InUseMB, when set, is the memory that container id uses and cannot give
	// back: one that is given back down to less holds that much on, as at
	// nodes-control, where a lower limit comes into force only once it kills
	// nothing (qits-5342). It is called with the fake's lock held.
	InUseMB func(id string) int
	// PreparerEnv is the preparer's own environment, as a request
	// container's is its Spec.Env: a command's Env is added on top.
	PreparerEnv map[string]string
	// memory is the target's memory in MB outside its release memory, as
	// qits-system places leases on it; 0 bounds nothing. A live preparer
	// holds preparerMB of it, and every request container that is not
	// queued its limit (Spec.LimitMB, or its release memory when that is
	// more). A container, the preparer too, that does not fit is QUEUED
	// until it does, oldest first (qits-3951). SetMemory sets both.
	memory, preparerMB int

	mu         sync.Mutex
	n          int
	containers map[string]*box
	byRef      map[string]string
	ran        []Ran
	starts     int
	images     []string
	specs      []target.Spec
	procs      map[string]*exec.Cmd
	// sessions are the commands whose session may have processes yet, by the
	// session, with their container.
	sessions map[int]string
	wg       sync.WaitGroup
	closed   bool
	// Most is the most commands that ran at once in a preparer; mostOne
	// the most of one request's.
	most, running int
	mostOne       int
	runningOf     map[string]int
	// other is memory held for something else (Take); seq orders the asks
	// that wait; mostTaken is the most ever held.
	other, seq, mostTaken int
	// started and peak are each request's start and the most one of its
	// containers held (KeepMB).
	started  map[string]int
	peak     map[string]int
	priority map[string]int
	reranks  int
}

// live says whether a container of workKey's request has not ended.
func (f *Fake) live(workKey string) bool {
	for _, o := range f.containers {
		if !o.preparer && o.workKey == workKey && o.State != target.Ended {
			return true
		}
	}
	return false
}

// Rerank moves a live container's request to priority, as qits-system's
// PUT /leases/{id}/priority; it never makes a container.
func (f *Fake) Rerank(_ context.Context, containerID string, priority int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reranks++
	b, ok := f.containers[containerID]
	if !ok || b.preparer || b.State == target.Ended {
		return false, nil
	}
	f.priority[b.workKey] = priority
	f.grant()
	return true, nil
}

// Reranks counts the re-rank calls.
func (f *Fake) Reranks() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reranks
}

// PriorityOf is the priority the request of workKey was last asked at.
func (f *Fake) PriorityOf(workKey string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.priority[workKey]
}

type box struct {
	target.Container
	preparer bool
	workKey  string
	ownerRef string
	// limitMB is what a request container holds of Memory; placing, that
	// it waits for its share of Memory.
	limitMB int
	placing bool
	askedAt int
	execs   map[string]*run
	tmp     string
	env     map[string]string
	// closed: it waits for its target to start new ones (Closed).
	closed bool
	// killed: ShrinkKills ended it, and its commands' logs went with it.
	killed bool
}

type run struct {
	state target.ExecState
	log   bytes.Buffer
	// forgotten: its log is gone, and its row; its key is not (Forget).
	forgotten, noRow bool
}

func (f *Fake) init() {
	if f.containers == nil {
		f.containers, f.byRef, f.procs = map[string]*box{}, map[string]string{}, map[string]*exec.Cmd{}
		f.sessions = map[int]string{}
	}
}

func (f *Fake) newBox(c target.Container, preparer bool, workKey, ownerRef string) *box {
	f.n++
	c.ID = fmt.Sprintf("ctr-%d", f.n)
	b := &box{Container: c, preparer: preparer, workKey: workKey, ownerRef: ownerRef, execs: map[string]*run{},
		tmp: filepath.Join(f.Tmp, c.ID)}
	_ = os.MkdirAll(b.tmp, 0o700)
	f.containers[c.ID] = b
	return b
}

// Preparer answers the target's preparer, made on the first call.
func (f *Fake) Preparer(_ context.Context, targetID string) (target.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	ref := "preparer-" + targetID
	if id, ok := f.byRef[ref]; ok && f.containers[id].State != target.Ended {
		f.grant()
		return f.containers[id].Container, nil
	}
	b := f.newBox(target.Container{TargetID: targetID, State: target.Queued, Root: PreparerRoot}, true, "", ref)
	b.env = f.PreparerEnv
	b.placing = true
	f.byRef[ref] = b.ID
	f.grant()
	return b.Container, nil
}

// Start makes a request's container, or answers the one of its owner ref.
func (f *Fake) Start(_ context.Context, s target.Spec) (target.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if f.started == nil {
		f.started, f.peak, f.priority = map[string]int{}, map[string]int{}, map[string]int{}
	}
	if id, ok := f.byRef[s.OwnerRef]; ok && f.containers[id].State != target.Ended {
		return f.containers[id].Container, nil
	}
	if f.Refuse != nil {
		if err := f.Refuse(s); err != nil {
			return target.Container{}, err
		}
	}
	// A new container: the request goes at the highest priority of its
	// live ones, as in qits-system.
	if f.live(s.WorkKey) {
		f.priority[s.WorkKey] = max(f.priority[s.WorkKey], s.Priority)
	} else {
		f.priority[s.WorkKey] = s.Priority
	}
	f.starts++
	f.images = append(f.images, s.Image)
	f.specs = append(f.specs, s)
	state := target.Running
	switch {
	case f.Queue:
		state = target.Queued
	case f.Hold:
		state = target.Starting
	}
	on := "target-1"
	if f.Where != nil {
		if t := f.Where(s.WorkKey); t != "" {
			on = t
		}
	}
	b := f.newBox(target.Container{TargetID: on, State: state, Root: PreparerRoot}, false, s.WorkKey, s.OwnerRef)
	if _, ok := f.started[s.WorkKey]; !ok {
		f.seq++
		f.started[s.WorkKey] = f.seq
	}
	b.env = s.Env
	b.limitMB = s.LimitMB
	if f.Closed != nil && state == target.Running {
		b.State, b.closed = target.Queued, true
		f.open()
	}
	if f.memory > 0 && state == target.Running {
		b.State, b.placing = target.Queued, true
	}
	f.byRef[s.OwnerRef] = b.ID
	return b.Container, nil
}

// Says sets the detail the target gives for every live container.
func (f *Fake) Says(detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.containers {
		if b.State != target.Ended {
			b.Detail = detail
		}
	}
}

// Images are the images of the request containers asked for, in order.
func (f *Fake) Images() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.images...)
}

// Release lets every held or queued container run.
func (f *Fake) Release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Hold, f.Queue = false, false
	for _, b := range f.containers {
		if b.State == target.Queued || b.State == target.Starting {
			b.State = target.Running
		}
	}
}

// Get reads a container.
func (f *Fake) Get(_ context.Context, id string) (target.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return target.Container{}, target.ErrNotFound
	}
	f.grant()
	return b.Container, nil
}

// SetMemory bounds the target's memory outside its release memory
// (Memory): the preparer holds preparerMB of it. 0 bounds nothing.
func (f *Fake) SetMemory(memoryMB, preparerMB int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	f.memory, f.preparerMB = memoryMB, preparerMB
	f.grant()
}

// holds is what b holds of Memory.
func (f *Fake) holds(b *box) int {
	switch {
	case b.State == target.Ended || b.State == target.Queued:
		return 0
	case b.preparer:
		return f.preparerMB
	case f.IdleFloorMB > 0:
		return max(f.IdleFloorMB, b.GrantedMB)
	}
	return max(b.limitMB, b.GrantedMB)
}

// place starts the containers that wait for their share of Memory while
// it is free, oldest first, as qits-system queues leases on a target.
func (f *Fake) place() {
	for i := 1; i <= f.n; i++ {
		b, ok := f.containers[fmt.Sprintf("ctr-%d", i)]
		if !ok || !b.placing || b.State != target.Queued {
			continue
		}
		b.State = target.Running
		used := 0
		for _, o := range f.containers {
			used += f.holds(o)
		}
		if f.memory > 0 && used > f.memory {
			b.State = target.Queued
			b.Detail = fmt.Sprintf("target %s has no memory for this lease", b.TargetID)
			continue
		}
		b.placing, b.Detail = false, ""
	}
}

// grant gives waiting containers their memory while it is free, oldest
// ask first: a younger ask never passes an older one (qits-3950).
func (f *Fake) grant() {
	f.place()
	f.open()
	var waiting []*box
	for _, b := range f.containers {
		if b.State != target.Ended && b.RequestedMB > b.GrantedMB {
			waiting = append(waiting, b)
		}
	}
	sort.Slice(waiting, func(i, j int) bool {
		if f.KeepMB > 0 {
			if a, b := f.rankOf(waiting[i]), f.rankOf(waiting[j]); a != b {
				return a > b
			}
			if a, b := f.startOf(waiting[i]), f.startOf(waiting[j]); a != b {
				return a < b
			}
		}
		return waiting[i].askedAt < waiting[j].askedAt
	})
	blocked := map[string]bool{}
	for _, b := range waiting {
		used, on := f.taken()+f.other, ""
		if f.PerTarget {
			used, on = f.takenOn(b.TargetID), b.TargetID
			if on == "target-1" {
				used += f.other
			}
		}
		if blocked[on] {
			continue
		}
		if f.Capacity > 0 && used+f.keptFrom(b)-f.takes(b)+max(f.takes(b), b.RequestedMB) > f.Capacity {
			// A younger ask never passes an older one on the same target.
			blocked[on] = true
			continue
		}
		b.GrantedMB, b.askedAt = b.RequestedMB, 0
		if !b.preparer && f.peak != nil {
			f.peak[b.workKey] = max(f.peak[b.workKey], b.GrantedMB)
		}
	}
	f.mostTaken = max(f.mostTaken, f.taken())
}

// open starts the containers whose target is closed no longer.
func (f *Fake) open() {
	for _, b := range f.containers {
		if !b.closed || b.State != target.Queued {
			continue
		}
		if b.Detail = f.Closed(b.TargetID); b.Detail == "" {
			b.State, b.closed = target.Running, false
		}
	}
}

// startOf is the order key of b's asks (KeepMB): its request's start; the
// preparer's is the oldest live request's.
func (f *Fake) startOf(b *box) int {
	if !b.preparer {
		return f.started[b.workKey]
	}
	oldest := 0
	for _, o := range f.containers {
		if !o.preparer && o.State != target.Ended {
			if s := f.started[o.workKey]; oldest == 0 || s < oldest {
				oldest = s
			}
		}
	}
	return oldest
}

// rankOf is the priority of b's request; the preparer's is the highest.
func (f *Fake) rankOf(b *box) int {
	if !b.preparer {
		return f.priority[b.workKey]
	}
	best := 0
	for _, o := range f.containers {
		if !o.preparer && o.State != target.Ended {
			best = max(best, f.priority[o.workKey])
		}
	}
	return best
}

// before says whether request a goes before request b: higher priority,
// then started first.
func (f *Fake) before(a, b string) bool {
	if f.priority[a] != f.priority[b] {
		return f.priority[a] > f.priority[b]
	}
	return f.started[a] < f.started[b]
}

// keptFrom is what the requests that go before b's keep (KeepMB): a
// higher priority, then started first. The preparer's asks see no keeps.
func (f *Fake) keptFrom(b *box) int {
	if f.KeepMB == 0 || b.preparer {
		return 0
	}
	held := map[string]int{}
	for _, o := range f.containers {
		if !o.preparer && o.State != target.Ended {
			held[o.workKey] += o.GrantedMB
		}
	}
	kept := 0
	for key, h := range held {
		if key != b.workKey && f.before(key, b.workKey) {
			kept += max(0, max(f.peak[key], f.KeepMB)-h)
		}
	}
	return kept
}

// Free is the release memory target has free now (PerTarget): what
// qits-system's capacity read answers for it.
func (f *Fake) Free(targetID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	used := f.takenOn(targetID)
	if targetID == "target-1" {
		used += f.other
	}
	return max(0, f.Capacity-used)
}

// takenOn is what the containers on target hold (PerTarget).
func (f *Fake) takenOn(targetID string) int {
	n := 0
	for _, b := range f.containers {
		if b.State != target.Ended && b.TargetID == targetID {
			n += f.takes(b)
		}
	}
	return n
}

func (f *Fake) taken() int {
	n := 0
	for _, b := range f.containers {
		if b.State != target.Ended {
			n += f.takes(b)
		}
	}
	return n
}

// takes is what b takes of the release memory: what it uses, when that is more than its limit.
func (f *Fake) takes(b *box) int {
	if f.InUseMB == nil {
		return b.GrantedMB
	}
	return max(b.GrantedMB, f.InUseMB(b.ID))
}

// Resize asks for mb; giving memory back is granted at once and drops a
// growth that waits, as qits-system does.
func (f *Fake) Resize(_ context.Context, id string, mb int) (target.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok || b.State == target.Ended {
		return target.Container{}, target.ErrNotFound
	}
	if b.preparer && f.FixedPreparer {
		return target.Container{}, target.ErrFixed
	}
	if f.Capacity > 0 && mb > f.Capacity {
		return target.Container{}, &target.NeverFitsError{Detail: fmt.Sprintf(
			"target-1 offers %d MB of release memory, less than the %d MB asked: it never runs there", f.Capacity, mb)}
	}
	if mb < b.GrantedMB && !b.preparer && f.ShrinkKills != nil && f.ShrinkKills(b.Container, mb) {
		f.end(b, id)
		b.killed = true
		f.grant()
		return b.Container, nil
	}
	if mb <= b.GrantedMB {
		b.GrantedMB, b.RequestedMB, b.askedAt = mb, mb, 0
	} else {
		if b.askedAt == 0 {
			f.seq++
			b.askedAt = f.seq
		}
		b.RequestedMB = mb
	}
	f.grant()
	return b.Container, nil
}

// Take holds mb of the target's memory for something else; Take(-mb)
// gives it back.
func (f *Fake) Take(mb int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	f.other += mb
	f.grant()
}

// MostTaken is the most release memory the containers ever held at once.
func (f *Fake) MostTaken() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mostTaken
}

// Preparers answers the live preparers.
func (f *Fake) Preparers(_ context.Context) ([]target.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	var out []target.Container
	for i := 1; i <= f.n; i++ {
		if b, ok := f.containers[fmt.Sprintf("ctr-%d", i)]; ok && b.preparer && b.State != target.Ended {
			out = append(out, b.Container)
		}
	}
	return out, nil
}

// End ends a container and kills what runs in it.
func (f *Fake) End(_ context.Context, id, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return nil
	}
	f.end(b, id)
	f.grant()
	return nil
}

// end ends container id, b, and every process in it. Locked by the caller.
func (f *Fake) end(b *box, id string) {
	b.State, b.GrantedMB, b.RequestedMB, b.askedAt = target.Ended, 0, 0, 0
	for _, r := range b.execs {
		if r.state.State == target.ExecRunning {
			r.state.State = target.ExecLost
		}
	}
	sids := map[int]bool{}
	for sid, ctr := range f.sessions {
		if ctr == id {
			sids[sid] = true
		}
	}
	killSessions(sids)
}

// Run starts a command.
func (f *Fake) Run(_ context.Context, id string, e target.Exec) (target.ExecState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok || b.State == target.Ended {
		return target.ExecState{}, target.ErrNotFound
	}
	if b.State != target.Running {
		return target.ExecState{}, errors.New("targettest: the container does not run yet")
	}
	if r, ok := b.execs[e.ID]; ok {
		r.noRow = false
		return r.state, nil
	}
	workKey := b.workKey
	if b.preparer {
		workKey = e.WorkKey
	} else if e.WorkKey != "" && e.WorkKey != b.workKey {
		return target.ExecState{}, errors.New("targettest: a request's container sees its own volume alone")
	}
	now := time.Now()
	r := &run{state: target.ExecState{ID: e.ID, State: target.ExecRunning, StartedAt: &now}}
	b.execs[e.ID] = r
	env := map[string]string{}
	for k, v := range e.Env {
		env[k] = v
	}
	f.ran = append(f.ran, Ran{ContainerID: id, Preparer: b.preparer, WorkKey: workKey, ExecID: e.ID, Env: env, Script: e.Script,
		Workdir: e.Workdir, MemoryMB: e.MemoryMB, SecretFiles: e.SecretFiles})
	if f.closed {
		return r.state, nil
	}
	volume := f.Volume(workKey)
	// The preparer shows each request's volume at PreparerRoot/<work key>,
	// a request's container its own at /work/<work key> and /workspace, as the runner does.
	paths := strings.NewReplacer(PreparerRoot+"/"+workKey, volume, "/workspace", volume)
	text := paths.Replace(e.Script)
	// A request's container has one /tmp; each command in the preparer
	// has its own, as several requests' commands run there at once.
	tmp := b.tmp
	if b.preparer {
		tmp = filepath.Join(b.tmp, e.ID)
		_ = os.MkdirAll(tmp, 0o700)
	}
	text = steptmp.Replace(text, "/tmp/qits-", filepath.Join(tmp, "qits-"))
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = append([]string{}, f.Env...)
	for k, v := range b.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range e.Env {
		cmd.Env = append(cmd.Env, k+"="+paths.Replace(v))
	}
	if e.SecretFiles {
		// As the runner does (qits-3510): each secret a 0400 file of the
		// command's own, named by <KEY>_FILE, and gone from its environment.
		var err error
		if cmd.Env, err = secretFiles(cmd.Env, filepath.Join(b.tmp, "shm", "qits-exec."+filepath.Base(e.ID))); err != nil {
			code := 73
			r.state.State, r.state.ExitCode = target.ExecExited, &code
			return r.state, nil
		}
	}
	if e.Workdir != "" {
		cmd.Dir = paths.Replace(e.Workdir)
	}
	out := &locked{mu: &f.mu, b: &r.log}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		code := 127
		r.state.State, r.state.ExitCode = target.ExecExited, &code
		return r.state, nil
	}
	key := id + "/" + e.ID
	f.procs[key] = cmd
	f.sessions[cmd.Process.Pid] = id
	if b.preparer {
		f.running++
		f.most = max(f.most, f.running)
		if f.runningOf == nil {
			f.runningOf = map[string]int{}
		}
		f.runningOf[workKey]++
		f.mostOne = max(f.mostOne, f.runningOf[workKey])
	}
	f.wg.Add(1)
	go f.wait(b, r, key, cmd, workKey)
	return r.state, nil
}

func (f *Fake) wait(b *box, r *run, key string, cmd *exec.Cmd, workKey string) {
	defer f.wg.Done()
	err := cmd.Wait()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		code = 127
	}
	empty := len(members(map[int]bool{cmd.Process.Pid: true})) == 0
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.procs, key)
	if empty {
		delete(f.sessions, cmd.Process.Pid)
	}
	if b.preparer {
		f.running--
		f.runningOf[workKey]--
	}
	now := time.Now()
	r.state.EndedAt = &now
	if r.state.State == target.ExecRunning {
		r.state.State, r.state.ExitCode = target.ExecExited, &code
		// A process the kernel killed for its memory, as the runner reports it.
		r.state.OOMKilled = code == 137 && strings.Contains(r.log.String(), "qits-test: oom")
	}
}

type locked struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (l *locked) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// State reads a command.
func (f *Fake) State(_ context.Context, id, execID string) (target.ExecState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return target.ExecState{}, target.ErrNotFound
	}
	r, ok := b.execs[execID]
	if !ok || r.noRow {
		return target.ExecState{}, target.ErrNotFound
	}
	return r.state, nil
}

// Log answers a command's whole log as one page.
func (f *Fake) Log(_ context.Context, id, execID, after string) (target.LogPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok || b.killed {
		return target.LogPage{}, target.ErrNotFound
	}
	r, ok := b.execs[execID]
	if !ok {
		return target.LogPage{}, nil
	}
	if r.forgotten {
		return target.LogPage{}, fmt.Errorf("%w: the step daemon of %s holds no log of %s", target.ErrNotFound, id, execID)
	}
	var page target.LogPage
	var err error
	switch {
	case f.PageBytes > 0:
		// The page alone is copied: a huge log read page by page would
		// otherwise be copied whole for every page.
		page, err = f.page(r.log.Bytes(), after)
	case after == "":
		page = target.LogPage{Text: r.log.String()}
	}
	if err == nil && f.LogHook != nil {
		return f.LogHook(execID, page)
	}
	return page, err
}

// page is one page of log from the byte offset after, as qits-system's
// runner reads a command's log: at most PageBytes, whole lines while more
// follows, nothing past the end. Every read is counted (LogReads).
func (f *Fake) page(log []byte, after string) (target.LogPage, error) {
	f.logReads++
	off := 0
	if after != "" {
		n, err := strconv.Atoi(after)
		if err != nil || n < 0 {
			return target.LogPage{}, fmt.Errorf("%w: %q is no byte offset", target.ErrBadCursor, after)
		}
		off = n
	}
	if off >= len(log) {
		return target.LogPage{}, nil
	}
	end := min(len(log), off+f.PageBytes)
	text := log[off:end]
	if end < len(log) {
		if nl := bytes.LastIndexByte(text, '\n'); nl >= 0 {
			text = text[:nl+1]
		}
		return target.LogPage{Text: string(text), Next: strconv.Itoa(off + len(text))}, nil
	}
	return target.LogPage{Text: string(text)}, nil
}

// LogReads is how many pages were read while PageBytes was set.
func (f *Fake) LogReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logReads
}

// Cancel kills a command, which is CANCELLED once no process of its session is left.
func (f *Fake) Cancel(_ context.Context, id, execID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return nil
	}
	if r, ok := b.execs[execID]; ok && r.state.State == target.ExecRunning {
		if cmd := f.procs[id+"/"+execID]; cmd != nil {
			killSessions(map[int]bool{cmd.Process.Pid: true})
		}
		r.state.State = target.ExecCancelled
	}
	return nil
}

// ForgetCommand is what the step daemon does (stepdaemon.Daemon.forget, and
// daemonhost.Hub.Forget): the log and the row of an ended command go, its key
// and its end stay. The same key never runs again there; it answers its old end,
// without a log.
func (f *Fake) ForgetCommand(_ context.Context, id, execID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return
	}
	if r, ok := b.execs[execID]; ok && r.state.State != target.ExecRunning {
		r.forgotten, r.noRow = true, true
		r.log.Reset()
	}
}

// LoseCommand is a runner that restarted and lost a command: its processes are
// killed, and its key is unknown from then on, so it runs again.
func (f *Fake) LoseCommand(id, execID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	b, ok := f.containers[id]
	if !ok {
		return
	}
	if cmd := f.procs[id+"/"+execID]; cmd != nil {
		killSessions(map[int]bool{cmd.Process.Pid: true})
	}
	delete(b.execs, execID)
}

// Working says whether a command's process still runs that the test does
// not hold itself. A test holds a command with a gate: a file its script
// waits for, named in held; once the file is there, the command counts as
// working until it ends. A test that moves a clock by hand asks this
// first, or the clock runs a command into its limit on a busy machine.
func (f *Fake) Working(held ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.ran {
		if f.procs[r.ContainerID+"/"+r.ExecID] == nil {
			continue
		}
		waits := false
		for _, gate := range held {
			_, err := os.Stat(gate)
			waits = waits || strings.Contains(r.Script, gate) && errors.Is(err, os.ErrNotExist)
		}
		if !waits {
			return true
		}
	}
	return false
}

// Ran answers every command given so far.
func (f *Fake) Ran() []Ran {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Ran(nil), f.ran...)
}

// EnvOf is the own environment of container id: its spec's, or the
// preparer's.
func (f *Fake) EnvOf(id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if b, ok := f.containers[id]; ok {
		return b.env
	}
	return nil
}

// Specs answers the spec of every request container asked for.
func (f *Fake) Specs() []target.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]target.Spec(nil), f.specs...)
}

// Starts counts the request containers asked for.
func (f *Fake) Starts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// Most is the most commands that ran in a preparer at once.
func (f *Fake) Most() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.most
}

// Containers answers every container, the ended ones too.
func (f *Fake) Containers() []target.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []target.Container
	for i := 1; i <= f.n; i++ {
		if b, ok := f.containers[fmt.Sprintf("ctr-%d", i)]; ok {
			out = append(out, b.Container)
		}
	}
	return out
}

// MostOfOne is the most commands of one request that ran in a preparer at
// once.
func (f *Fake) MostOfOne() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mostOne
}

// Requests answers the request containers, the ended ones too.
func (f *Fake) Requests() []target.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []target.Container
	for i := 1; i <= f.n; i++ {
		if b, ok := f.containers[fmt.Sprintf("ctr-%d", i)]; ok && !b.preparer {
			out = append(out, b.Container)
		}
	}
	return out
}

// Lose ends a container as a target that lost it: its commands are LOST.
func (f *Fake) Lose(id string) { _ = f.End(context.Background(), id, "lost") }

// Stop kills every command still running and waits for them.
func (f *Fake) Stop() {
	f.mu.Lock()
	f.closed = true
	sids := map[int]bool{}
	for sid := range f.sessions {
		sids[sid] = true
	}
	f.mu.Unlock()
	killSessions(sids)
	f.wg.Wait()
}

var _ target.Target = (*Fake)(nil)

// secretSegments are the key segments the runner reads as a secret
// (qits-system-runner-daemon's SecretKeys).
var secretSegments = map[string]bool{"TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true,
	"CREDENTIAL": true, "CREDENTIALS": true, "APIKEY": true, "AUTHORIZATION": true}

// isSecret says whether the runner hands key's value as a file.
func isSecret(key string) bool {
	segs := strings.FieldsFunc(strings.ToUpper(key), func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	for i, seg := range segs {
		if secretSegments[seg] || i > 0 && seg == "KEY" && (segs[i-1] == "API" || segs[i-1] == "PRIVATE" || segs[i-1] == "SIGNING") ||
			seg == "AUTH" && i+1 < len(segs) && segs[i+1] == "HEADER" {
			return true
		}
	}
	return len(segs) > 0 && segs[len(segs)-1] == "AUTH"
}

// secretFiles writes env's secrets to files in dir and answers env with
// each one's <KEY>_FILE in its place; the last value of a key wins.
func secretFiles(env []string, dir string) ([]string, error) {
	values := map[string]string{}
	var out []string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if isSecret(k) {
			values[k] = v
			continue
		}
		out = append(out, kv)
	}
	if len(values) == 0 {
		return out, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for k, v := range values {
		file := filepath.Join(dir, k)
		_ = os.Remove(file)
		if err := os.WriteFile(file, []byte(v), 0o400); err != nil {
			return nil, err
		}
		out = append(out, k+"_FILE="+file)
	}
	return out, nil
}
