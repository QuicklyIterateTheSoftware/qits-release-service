// Package system is this service's seam to qits-system: the request's work
// volume, held for the request's whole life, and the RELEASE leases its
// steps run in (one lease, one step container). Client implements System
// with qits-system-golib's leases client; the tests use fakes.
package system

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// The lease states this service reads, as qits-system spells them.
const (
	Queued  = string(leases.StateQueued)
	Granted = string(leases.StateGranted)
	Running = string(leases.StateRunning)
	Exited  = string(leases.StateExited)
	Failed  = string(leases.StateFailed)
	Ending  = string(leases.StateEnding)
	Ended   = string(leases.StateEnded)
)

// Volume is a held work volume and where it lives.
type Volume struct {
	WorkKey    string
	TargetID   string
	VolumeName string
}

// StepLease asks for one step container: a RELEASE lease on the request's
// work volume. MemoryMB is 0 for a checkout or dependency step, which
// takes no release memory and runs under qits-system's fixed limit. Env
// holds the step's script (QITS_RELEASE_STEP) and may hold its bearer:
// never print it.
type StepLease struct {
	OwnerRef  string
	WorkKey   string
	ProjectID string
	// Repository is the request's repository's name in ProjectID: the
	// runner mounts its node git mirror's objects into the lease
	// (qits-3545).
	Repository string
	Image      string
	User       string
	Env        map[string]string
	MemoryMB   int
	// DeclaredMB, when above MemoryMB, is what the step declares where
	// MemoryMB is a figure it learned (qits-3958). The pipeline runner asks
	// the node's shared builder for it, as nothing measures a build there;
	// qits-system's lease API does not read it.
	DeclaredMB int
	// Place and TargetID are for the pipeline runner (qits-3601): where
	// the step runs, and the target that holds the request's volume.
	// qits-system's lease API reads neither.
	Place    string
	TargetID string
	// SecretFiles: Env holds the step's token (getsToken), and the
	// pipeline runner's command takes it as a file, never in its
	// environment (qits-3510).
	SecretFiles bool
	// CredentialID is the id of the token in Env, for the pipeline runner:
	// it starts a step's command, or an image's build or push, only while
	// the step or the build still holds that token (qits-4732, qits-4733).
	// qits-system's lease API does not read it.
	CredentialID string
	// TimeoutSeconds is the step's run limit.
	TimeoutSeconds int
	// ImageBuild, when non-nil, asks qits-system for a platform-owned
	// IMAGE_BUILD lease instead of a RELEASE lease (qits-3379).
	ImageBuild *leases.ImageBuild
	// Builds is the name of the repository an image build builds from, for
	// the node's shared builder to know its latest build by (qits-5447).
	// qits-system's lease API does not read it.
	Builds string
	// KeepTimestamps: the image build's export leaves the layers' file
	// times as they are (qits-5243). It is for the pipeline runner's own
	// build; qits-system's lease API does not read it.
	KeepTimestamps bool
	// Priority is the request's (requests.Rank), higher first: qits-system
	// grants a request's work by it, then by when the request started
	// (qits-3950).
	Priority int
	// Requires is release.yml's requires: (qits-4173), the capabilities
	// the lease's target must report. StartStep sends it on a RELEASE
	// lease only: an IMAGE_BUILD lease on the node's shared builder runs
	// no step of the repository's that could need one.
	Requires []string
}

// Lease is a step's lease as this service reads it.
type Lease struct {
	ID       string
	OwnerRef string
	State    string
	TargetID string
	// WorkKey and SlotType say what the lease is for: a step lease of this
	// service has the request's work key (rel-…) and the slot RELEASE or IMAGE_BUILD.
	WorkKey  string
	SlotType string
	// ExitCode is the step's verdict, set once the lease EXITED.
	ExitCode *int
	// OOMKilled: the kernel killed the step for its memory.
	OOMKilled bool
	Detail    string
	// Never: the lease FAILED because no node can run it, so asking again is in vain
	// (qits-5342).
	Never bool
	// OnNode: the lease is QUEUED because its node refused or failed to
	// start its command (qits-4386), not for memory, a turn or a target.
	OnNode bool
	// RoomMB: the lease is QUEUED until its node has that much memory for it; 0 for any other
	// wait, and when only Detail says it (qits-5342).
	RoomMB int
	// Digest is the image digest built/pushed by an IMAGE_BUILD lease (qits-3379).
	Digest string
	// Layout is the OCI image layout on the request's volume that a release
	// image's own build exported for the preparer to push (qits-4259); ""
	// for a build that pushed, or exported none.
	Layout string
	// LogErr is why the log of a release image's own build that exited 0
	// could not be read, so Digest and Layout are not known (qits-5285); nil
	// when it was read to its end.
	LogErr error
	// EndedAt is when a command ended, as its target says; nil when unknown.
	EndedAt *time.Time
	// DaemonAway is since when the step daemon that runs a RUNNING command is
	// away, once that lasts too long (qits-5338); nil while it is there.
	DaemonAway *time.Time
}

// LogPage is one page of a step's log: whole lines, each led by docker's
// RFC 3339 timestamp. qits-system redacts the secrets it knows; this
// service redacts again before it stores or answers any of it.
type LogPage struct {
	Text string
	// Truncated says more of the log is there now: ask again with Next.
	Truncated bool
	// Next is the after of the next page.
	Next string
	// End is the after of what comes behind this page, also when nothing is
	// there now; "" when unknown. Only a command's log has it.
	End string
}

// System is what this service asks qits-system.
type System interface {
	// HoldVolume holds the request's work volume; holding it again is no
	// error. requires is release.yml's requires: (qits-4173): a volume held
	// anew goes only on a target that reports every one, and with none
	// connected the answer is a *CapabilityError (ErrCapabilityUnavailable).
	HoldVolume(ctx context.Context, workKey string, requires []string) (Volume, error)
	// HoldVolumeOn holds it on targetID when it is held anew (qits-3964): a
	// request moves to a node with room. "" is HoldVolume. A volume held
	// already is answered where it is. The target takes it only while it
	// takes one more request (qits-4022); with force (a person's move by
	// name) whatever its load; and only when it reports every one of
	// requires (a *CapabilityError naming it otherwise).
	HoldVolumeOn(ctx context.Context, workKey, targetID string, force bool, requires []string) (Volume, error)
	// Room is the release memory each target would grant now, once its
	// queue is placed (qits-3964): qits-system's placement answer, for a
	// command (imageBuild false) or an image build on its builder; and how
	// many more requests it takes (qits-4022).
	Room(ctx context.Context, imageBuild bool) ([]Room, error)
	// ReleaseVolume lets the volume go; a volume not held is no error.
	ReleaseVolume(ctx context.Context, workKey string) error
	// StartStep asks for a step's lease.
	StartStep(ctx context.Context, l StepLease) (Lease, error)
	// FindStep finds the live lease of an owner ref: the one a StartStep
	// whose answer was lost made.
	FindStep(ctx context.Context, ownerRef string) (Lease, bool, error)
	// OwnLeases lists this service's leases that are not ENDED. qits-system
	// answers only the caller's own: the owner is the caller's bearer.
	OwnLeases(ctx context.Context) ([]Lease, error)
	// Step reads a lease; found is false when qits-system holds none.
	Step(ctx context.Context, id string) (Lease, bool, error)
	// EndStep ends a lease; one already gone is no error.
	EndStep(ctx context.Context, id, reason string) error
	// LogPage reads one page of a step's log after the instant after ("" from
	// the start).
	LogPage(ctx context.Context, id, after string) (LogPage, error)
}

// ErrNoLog is qits-system's 404 to a log page. It has four meanings: no
// such lease of this service, a lease on no target yet (queued), a
// container not started yet, or a container already gone. A caller tells
// them apart by the lease's state (ticket qits-3497).
var ErrNoLog = errors.New("system: qits-system has no step log for the lease")

// ErrBadCursor is qits-system's 400 to a log page: its after is not an
// RFC 3339 instant, the cursor a lease's own log pages by (qits-3990).
var ErrBadCursor = errors.New("system: qits-system reads no such log cursor")

// Exists says whether err is qits-system's refusal of a second live lease
// for one owner ref.
func Exists(err error) bool { return leases.HasCode(err, leases.CodeLeaseExists) }

// InUse says whether err refuses a volume that is not free yet: a live lease
// still mounts it (a purge), or its purge, which the runner makes, is not
// done (a hold; qits-4373). Asking again soon is all it needs.
func InUse(err error) bool {
	return leases.HasCode(err, leases.CodeWorkVolumeInUse) || leases.HasCode(err, leases.CodeWorkVolumePurging)
}

// CodeVolumeLost is qits-system's 409 to a hold, or a lease, of a work
// volume lost with its offline target (qits-3962): the volume is purged and
// held anew, on an online target.
const CodeVolumeLost = "WORK_VOLUME_LOST"

// Lost says whether err is qits-system's refusal of a lost work volume.
func Lost(err error) bool { return leases.HasCode(err, CodeVolumeLost) }

// Permanent says whether asking again will not help: qits-system refused
// the call as asked (a 4xx other than 409).
func Permanent(err error) bool {
	r, ok := leases.AsRefused(err)
	return ok && r.Permanent()
}

// Refused says whether qits-system answered that it did not do as asked, now
// or ever: a 4xx. After any other error the call may have been done.
func Refused(err error) bool {
	r, ok := leases.AsRefused(err)
	return ok && r.Status >= 400 && r.Status < 500
}

// Refusal is a refusal as qits-system sends it, for fakes: status and code.
func Refusal(op string, status int, code string) error {
	return &leases.Refused{Op: op, Status: status, Code: code, Message: http.StatusText(status)}
}

// Unreachable is a call qits-system did not answer, for fakes.
func Unreachable(op string) error {
	return &leases.Refused{Op: op, Err: errors.New("connection refused")}
}

// Room is what one target would grant now (qits-3964): FreeMB of release
// memory, 0 with Detail saying why (not connected, quarantined, full).
// RequestsFree is how many more release requests qits-system places on it
// now (its releaseMemory.requestsFree, qits-4019): a request moves only to
// a target with one free (qits-4022).
type Room struct {
	TargetID     string
	Name         string
	FreeMB       int
	Detail       string
	RequestsFree int
	// Away says why it takes no request at all now, whatever it has free: it
	// is not connected, quarantined or in maintenance. "" when it is there.
	// RequestsFree is 0 then: qits-system counts the free places of such a
	// target too, and refuses a hold there (qits-4373).
	Away string
	// Held says that it is connected and yet takes nothing, because it is
	// quarantined or in maintenance: a request on it may move off.
	Held bool
	// MaintenanceUntil is when the maintenance window that holds the target
	// ends; nil outside a window, and in one that a person ends by hand
	// (qits-5200).
	MaintenanceUntil *time.Time
	// Provisioned is how many release requests qits-system counts on it
	// now, and RequestsAtOnce how many it runs at once (qits-4049): when
	// that bound falls below what it holds, the requests over it that run
	// no step move off.
	Provisioned, RequestsAtOnce int
	// Capabilities are the capabilities the target's runner reports true
	// (qits-4173): a request whose release.yml requires one moves only to a
	// target that reports it.
	Capabilities []string
	// TotalMB is all the memory for releases there, when nothing uses it; 0 when it is
	// not known (qits-5342).
	TotalMB int
	// MostMB is what a step is not to wait for more than there: beside what always runs on the
	// node, and what others held there for a while. FitsMB is the same as others hold it now,
	// by which a new place is chosen. Neither counts release requests. 0 when it is not known,
	// as for every node of qits-system (qits-5342).
	MostMB, FitsMB int
	// SizeMB is the most that one step can ever have there: the memory of the node less what
	// always runs on it for releases, whatever others use. 0 when it is not known.
	SizeMB int
	// Work is how much the node has to do, counted in release requests: those that are there,
	// or its load when that is more (room.Facts.Work). CPUs is its size, 0 when either is not
	// known (qits-5342).
	Work, CPUs int
	// BeginsMB is what a request's container is asked for with there, however little its step
	// needs (room.BeginMB); 0 at qits-system.
	BeginsMB int
}

// begins says whether a request could begin there with the memory that is free now.
func (r Room) begins() bool { return r.FreeMB >= r.BeginsMB }

// ForNew are the nodes for a new release request whose largest step needs largestMB, the best
// first: the least work per CPU with the new one, and with as much of it the most free memory.
// A node whose work is not known (0 CPUs) comes after those where it is. One that does not have
// the memory for the largest step now comes last, by its free memory alone.
//
// A node where it could not even begin now is left out, as another may be free first; when it
// can never begin on any node they stay, and its first step says so.
func ForNew(rooms []Room, requires []string, largestMB int) []Room {
	ever := slices.ContainsFunc(rooms, func(r Room) bool {
		return r.Reports(requires) && (r.BeginsMB == 0 || r.SizeMB == 0 || r.SizeMB >= r.BeginsMB)
	})
	out := slices.DeleteFunc(slices.Clone(LargeEnough(rooms, requires, largestMB)), func(r Room) bool {
		return !r.Reports(requires) || ever && !r.begins()
	})
	fits := func(r Room) bool { return r.FreeMB >= max(1, largestMB, r.BeginsMB) }
	slices.SortStableFunc(out, func(a, b Room) int {
		order := 0
		switch {
		case fits(a) && fits(b):
			order = cmp.Compare((a.Work+1)*b.CPUs, (b.Work+1)*a.CPUs)
			if a.CPUs == 0 || b.CPUs == 0 {
				order = cmp.Compare(b.CPUs, a.CPUs)
			}
		case fits(a):
			return -1
		case fits(b):
			return 1
		}
		return cmp.Or(order, cmp.Compare(b.FreeMB, a.FreeMB), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// LargeEnough leaves out the nodes where a step of largestMB does not fit, or its request cannot
// begin, even when no other release request is there. When no node that could take the request is large enough, all stay:
// its step says so then.
func LargeEnough(rooms []Room, requires []string, largestMB int) []Room {
	fits := func(r Room) bool {
		if r.FitsMB == 0 {
			// A node of qits-system: a step that needs more than all its memory waits there for good.
			return r.TotalMB == 0 || r.TotalMB >= largestMB
		}
		return r.FitsMB >= max(largestMB, r.BeginsMB)
	}
	if !slices.ContainsFunc(rooms, func(r Room) bool { return fits(r) && (r.Away == "" || r.Held) && r.Reports(requires) }) {
		return rooms
	}
	return slices.DeleteFunc(slices.Clone(rooms), func(r Room) bool { return !fits(r) })
}

// Reports says whether the target reports every capability of requires.
func (r Room) Reports(requires []string) bool {
	for _, c := range requires {
		if !slices.Contains(r.Capabilities, c) {
			return false
		}
	}
	return true
}

// CodeTargetUnavailable is qits-system's 409 to a hold that names a target
// that is unknown, not available or offers no release memory (qits-3964).
const CodeTargetUnavailable = leases.CodeReleaseTargetUnavailable

// Unavailable says whether err refuses the target a hold named.
func Unavailable(err error) bool { return leases.HasCode(err, CodeTargetUnavailable) }

// NoTarget says whether err refuses a hold because the target it named is
// gone (404).
func NoTarget(err error) bool {
	r, ok := leases.AsRefused(err)
	return ok && r.Status == http.StatusNotFound
}

// Client is System on qits-system-golib's leases client.
type Client struct {
	Leases *leases.Client
	// Logs reads step logs, with a longer timeout; Leases when nil.
	Logs *leases.Client
}

// LogTimeout is how long one read of a step's log may take. qits-system
// asks the target's runner for it, and a slow target's runner (a laptop)
// took longer than the 30 s every other call gets.
const LogTimeout = 2 * time.Minute

// New is a Client for the qits-system opts names (leases.New). Its log
// reads wait up to LogTimeout; every other call keeps the client's timeout. While
// qits-system takes calls and answers none, most of them fail at once (silence.go).
func New(opts leases.Options) (*Client, error) {
	if opts.Client == nil {
		opts.Client = httpx.NewClient(opts.Tokens)
	}
	given := *opts.Client
	quiet := &silence{after: noAnswerIn, trial: trialTime}
	if given.Timeout > 0 {
		quiet.after, quiet.trial = min(quiet.after, given.Timeout*9/10), given.Timeout
	}
	opts.Client = guarded(given, quiet)
	c, err := leases.New(opts)
	if err != nil {
		return nil, err
	}
	given.Timeout = max(given.Timeout, LogTimeout)
	opts.Client = guarded(given, quiet)
	logs, err := leases.New(opts)
	if err != nil {
		return nil, err
	}
	return &Client{Leases: c, Logs: logs}, nil
}

// ErrTargetsBusy is HoldVolume's answer when every release target already
// holds as many requests as it runs at once: the request waits
// unprovisioned and asks again soon (qits-3950).
var ErrTargetsBusy = errors.New("every release target holds as many requests as it runs at once")

// Busy is an ErrTargetsBusy that says what each node has to do (qits-5342).
type Busy struct{ Nodes string }

func (b *Busy) Error() string { return ErrTargetsBusy.Error() + ": " + b.Nodes }
func (b *Busy) Unwrap() error { return ErrTargetsBusy }

// ErrCapabilityUnavailable is HoldVolume's answer when no connected release
// target reports a capability the request's release.yml requires, or the
// target a hold named does not (qits-4173): the request waits
// unprovisioned for one. A *CapabilityError says which.
var ErrCapabilityUnavailable = errors.New("no release target reports what the request requires")

// CapabilityError is ErrCapabilityUnavailable with what was required, and
// the target a hold named ("" for none).
type CapabilityError struct {
	Requires []string
	Target   string
}

func (e *CapabilityError) Error() string {
	what := strings.Join(e.Requires, ", ")
	if e.Target != "" {
		return "target " + e.Target + " does not report " + what + ", which .config/qits/release.yml requires"
	}
	return "no connected release target reports " + what + ", which .config/qits/release.yml requires"
}

// Is makes errors.Is(err, ErrCapabilityUnavailable) true.
func (e *CapabilityError) Is(target error) bool { return target == ErrCapabilityUnavailable }

// HoldVolume holds the work volume (PUT /work-volumes/{workKey}).
func (c *Client) HoldVolume(ctx context.Context, workKey string, requires []string) (Volume, error) {
	return c.HoldVolumeOn(ctx, workKey, "", false, requires)
}

// HoldVolumeOn holds the work volume on targetID (PUT
// /work-volumes/{workKey}?targetId=, &force=true with force, &requires=
// for each of requires); "" lets qits-system place it. The answer's target is
// read by its name (ErrUnnamed without one).
func (c *Client) HoldVolumeOn(ctx context.Context, workKey, targetID string, force bool, requires []string) (Volume, error) {
	hold := c.Leases.HoldWorkVolumeOnRequiring
	if force && targetID != "" {
		hold = c.Leases.ForceWorkVolumeOnRequiring
	}
	v, _, err := hold(ctx, workKey, targetID, requires)
	switch {
	case leases.HasCode(err, leases.CodeCapabilityUnsupported):
		return Volume{}, &CapabilityError{Requires: requires, Target: targetID}
	case leases.HasCode(err, leases.CodeUnknownCapability):
		return Volume{}, fmt.Errorf("qits-system does not know a capability of %s, which .config/qits/release.yml requires: %w",
			strings.Join(requires, ", "), err)
	case leases.HasCode(err, leases.CodeReleaseTargetsBusy):
		// qits-system answers busy both when every target is full and when
		// none reports what is required: only the targets tell them apart.
		if len(requires) > 0 && !c.anyReports(ctx, requires) {
			return Volume{}, &CapabilityError{Requires: requires}
		}
		return Volume{}, ErrTargetsBusy
	case err != nil:
		return Volume{}, err
	}
	// The volume is held now, wherever it is. With its target not named the
	// answer is an error and the hold is asked again: that answers the same
	// volume, and never makes a second one.
	on, err := c.targetID(ctx, v.TargetName, "the work volume "+workKey+" is held")
	if err != nil {
		return Volume{}, err
	}
	return Volume{WorkKey: v.WorkKey, TargetID: on, VolumeName: v.VolumeName}, nil
}

// anyReports says whether a connected release target reports every
// capability of requires. A list that cannot be read says yes: the request
// then waits as for busy targets, its reason not claimed on a guess.
func (c *Client) anyReports(ctx context.Context, requires []string) bool {
	targets, err := c.Leases.ListTargets(ctx)
	if err != nil {
		return true
	}
	for _, t := range targets {
		if t.Connected && !t.Quarantined && t.ReleaseMemory != nil && (Room{Capabilities: reported(t.Capabilities)}).Reports(requires) {
			return true
		}
	}
	return false
}

// reported is the capabilities a runner's hello reports true, sorted.
func reported(caps map[string]any) []string {
	var out []string
	for k, v := range caps {
		if b, ok := v.(bool); ok && b {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// Room reads what each target would grant now (GET
// /targets/capacity?slotType=RELEASE, or IMAGE_BUILD): MB, once the queue
// is placed, as qits-system's allocator counts it; and how many more
// requests each takes (GET /targets, releaseMemory.requestsFree), and
// what each reports (its capabilities, qits-4173). The two answers are joined
// by the targets' names. A target that only the first one has (renamed or
// deleted between them) makes the whole read ErrUnnamed: left out, it would
// read as gone, and a request on its way there would give it up.
func (c *Client) Room(ctx context.Context, imageBuild bool) ([]Room, error) {
	slot := leases.SlotRelease
	if imageBuild {
		slot = leases.SlotImageBuild
	}
	got, err := c.Leases.TargetCapacity(ctx, slot)
	if err != nil {
		return nil, err
	}
	targets, err := c.Leases.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	memory := make(map[string]leases.ReleaseMemory, len(targets))
	ids := make(map[string]string, len(targets))
	caps := make(map[string][]string, len(targets))
	away := make(map[string]string, len(targets))
	windows := make(map[string]leases.TargetMaintenance, len(targets))
	held := make(map[string]bool, len(targets))
	for _, t := range targets {
		ids[t.Name] = t.ID
		if t.ReleaseMemory != nil {
			memory[t.Name] = *t.ReleaseMemory
		}
		caps[t.Name] = reported(t.Capabilities)
		if t.Maintenance != nil && t.Maintenance.Active {
			windows[t.Name] = *t.Maintenance
		}
		switch {
		case !t.Connected:
			away[t.Name] = "it is not connected"
		case t.Quarantined:
			away[t.Name], held[t.Name] = "it is quarantined", true
		}
	}
	out := make([]Room, 0, len(got.Targets))
	for _, t := range got.Targets {
		id := ids[t.Name]
		if t.Name == "" || id == "" {
			return nil, fmt.Errorf("the room of the targets: qits-system lists no target %q: %w", t.Name, ErrUnnamed)
		}
		m, why := memory[t.Name], away[t.Name]
		window := windows[t.Name]
		if why == "" && window.Active {
			held[t.Name] = true
			// The detail names the window, its end and its reason; it is
			// another one when the window began between the two reads.
			if why = t.Detail; !strings.Contains(why, " is in maintenance ") {
				why = "it is in maintenance"
			}
		}
		if why != "" {
			m.RequestsFree = 0
		}
		out = append(out, Room{TargetID: id, Name: t.Name, FreeMB: t.Grantable, Detail: t.Detail,
			RequestsFree: m.RequestsFree, Provisioned: m.Provisioned, RequestsAtOnce: m.RequestsAtOnce, Capabilities: caps[t.Name], Away: why,
			Held: held[t.Name], MaintenanceUntil: window.Until, TotalMB: m.Total})
	}
	return out, nil
}

// ReleaseVolume marks the work volume for removal (DELETE /work-volumes/{workKey}).
func (c *Client) ReleaseVolume(ctx context.Context, workKey string) error {
	_, _, err := c.Leases.PurgeWorkVolume(ctx, workKey)
	return err
}

// StartStep creates the step's RELEASE or IMAGE_BUILD lease (POST /leases).
func (c *Client) StartStep(ctx context.Context, l StepLease) (Lease, error) {
	slotType := leases.SlotRelease
	repo := LeaseRepository(l.ProjectID, l.Repository)
	if l.ImageBuild != nil {
		slotType = leases.SlotImageBuild
		// qits-3952: an image build names its repository only when it
		// builds from git; then qits-system does not pin it to its volume.
		if l.ImageBuild.Worktree != "" {
			repo = nil
		}
	}
	req := leases.CreateLease{
		SlotType: slotType, OwnerRef: l.OwnerRef, ProjectID: l.ProjectID, WorkKey: l.WorkKey,
		Spec:          leases.LeaseSpec{Image: l.Image, Env: l.Env, User: l.User},
		Priority:      l.Priority,
		ReleaseMemory: leases.ReleaseMB(l.MemoryMB),
		Repository:    repo,
		ImageBuild:    l.ImageBuild,
	}
	if slotType == leases.SlotRelease {
		req.Requires = l.Requires
	}
	got, err := c.Leases.CreateLease(ctx, req)
	if err != nil {
		return Lease{}, err
	}
	return leaseOf(got), nil
}

// FindStep lists this service's leases (GET /leases; qits-system answers
// the caller's own, all RELEASE) for the live one of ownerRef.
func (c *Client) FindStep(ctx context.Context, ownerRef string) (Lease, bool, error) {
	list, err := c.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		return Lease{}, false, err
	}
	for _, l := range list {
		if l.OwnerRef == ownerRef && l.State.Live() {
			return leaseOf(l), true, nil
		}
	}
	return Lease{}, false, nil
}

// OwnLeases lists this service's leases (GET /leases): qits-system answers
// only the caller's own, and no ENDED one unless asked for.
func (c *Client) OwnLeases(ctx context.Context) ([]Lease, error) {
	list, err := c.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		return nil, err
	}
	out := make([]Lease, 0, len(list))
	for _, l := range list {
		out = append(out, leaseOf(l))
	}
	return out, nil
}

// Step reads a lease (GET /leases/{id}).
func (c *Client) Step(ctx context.Context, id string) (Lease, bool, error) {
	l, found, err := c.Leases.GetLease(ctx, id)
	if err != nil || !found {
		return Lease{}, false, err
	}
	return leaseOf(l), true, nil
}

// EndStep ends a lease (DELETE /leases/{id}).
func (c *Client) EndStep(ctx context.Context, id, reason string) error {
	_, _, err := c.Leases.EndLease(ctx, id, reason)
	return err
}

// LogPage reads one page of a step's log (GET /leases/{id}/log-page).
func (c *Client) LogPage(ctx context.Context, id, after string) (LogPage, error) {
	logs := c.Logs
	if logs == nil {
		logs = c.Leases
	}
	p, err := logs.LeaseLogPage(ctx, id, after)
	if errors.Is(err, leases.ErrNoStepLog) {
		return LogPage{}, fmt.Errorf("%w: %v", ErrNoLog, err)
	}
	if r, ok := leases.AsRefused(err); ok && r.Status == http.StatusBadRequest {
		return LogPage{}, fmt.Errorf("%w: %v", ErrBadCursor, err)
	}
	if err != nil {
		return LogPage{}, err
	}
	return LogPage{Text: p.Text, Truncated: p.Truncated, Next: p.Next}, nil
}

func leaseOf(l leases.Lease) Lease {
	return Lease{
		ID: l.ID, OwnerRef: l.OwnerRef, State: string(l.State), TargetID: l.TargetID, WorkKey: l.WorkKey,
		SlotType: string(l.SlotType), ExitCode: l.ExitCode,
		OOMKilled: l.OOMKilled != nil && *l.OOMKilled, Detail: l.Detail, Digest: l.Digest,
	}
}

// LeaseRepository is the repository a RELEASE lease names (qits-3545): nil
// when the project or the name is unknown, so qits-system mounts nothing.
func LeaseRepository(projectID, name string) *leases.LeaseRepository {
	if projectID == "" || name == "" {
		return nil
	}
	return &leases.LeaseRepository{ProjectID: projectID, Name: name}
}
