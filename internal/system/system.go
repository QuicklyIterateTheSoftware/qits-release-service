// Package system has the words in which this service speaks of where a release request runs:
// the place of its files on a node (Volume), the room of the nodes, and the commands of its
// steps and image builds (Lease). internal/nodehome gives the places, at nodes-control, and
// the pipeline of internal/checkout runs the commands there. The words are from the time when
// both were leases of qits-system, which this service no longer knows (qits-6002).
package system

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// The states of a command.
const (
	Queued  = "QUEUED"
	Granted = "GRANTED"
	Running = "RUNNING"
	Exited  = "EXITED"
	Failed  = "FAILED"
	Ending  = "ENDING"
	Ended   = "ENDED"
)

// Volume is a held work volume and where it lives.
type Volume struct {
	WorkKey    string
	TargetID   string
	VolumeName string
}

// StepLease asks for one step container: a RELEASE lease on the request's
// work volume. MemoryMB is 0 for a checkout or dependency step, which
// takes no release memory of its own and runs under a fixed limit. Env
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
	DeclaredMB int
	// Place and TargetID are for the pipeline runner (qits-3601): where
	// the step runs, and the target that holds the request's volume.
	Place    string
	TargetID string
	// SecretFiles: Env holds the step's token (getsToken), and the
	// pipeline runner's command takes it as a file, never in its
	// environment (qits-3510).
	SecretFiles bool
	// CredentialID is the id of the token in Env, for the pipeline runner:
	// it starts a step's command, or an image's build or push, only while
	// the step or the build still holds that token (qits-4732, qits-4733).
	CredentialID string
	// TimeoutSeconds is the step's run limit.
	TimeoutSeconds int
	// ImageBuild, when non-nil, asks for the build of an image
	// instead of a step (qits-3379).
	ImageBuild *ImageBuild
	// Builds is the name of the repository an image build builds from, for
	// the node's shared builder to know its latest build by (qits-5447).
	Builds string
	// KeepTimestamps: the image build's export leaves the layers' file
	// times as they are (qits-5243). It is for the pipeline runner's own
	// build.
	KeepTimestamps bool
	// Priority is the request's (requests.Rank), higher first: memory
	// is given to a request's work by it, then by when the request started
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
// RFC 3339 timestamp. The step daemon redacts the secrets it knows; this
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

// Places is where the release requests run.
type Places interface {
	// HoldVolume gives the request a place on a node; one it has already is answered as it is.
	// requires is release.yml's requires: (qits-4173): a new place is only on a node that
	// reports every one, and with none the answer is a *CapabilityError
	// (ErrCapabilityUnavailable).
	HoldVolume(ctx context.Context, workKey string, requires []string) (Volume, error)
	// HoldVolumeOn gives a new place on targetID alone (qits-3964); "" is HoldVolume. The
	// node takes the request only while it takes one more (qits-4022); with force (a person's
	// move by name) whatever its load; and only when it reports every one of requires.
	HoldVolumeOn(ctx context.Context, workKey, targetID string, force bool, requires []string) (Volume, error)
	// Room is the release memory that each node would give now (qits-3964), and how many
	// more requests it takes (qits-4022).
	Room(ctx context.Context) ([]Room, error)
	// ReleaseVolume gives the place back; one not held is no error.
	ReleaseVolume(ctx context.Context, workKey string) error
}

// System is the places of the requests and their commands.
type System interface {
	Places
	// StartStep asks for a step's command.
	StartStep(ctx context.Context, l StepLease) (Lease, error)
	// FindStep finds the command of an owner ref: the one a StartStep
	// whose answer was lost made.
	FindStep(ctx context.Context, ownerRef string) (Lease, bool, error)
	// Step reads a command; found is false when there is none.
	Step(ctx context.Context, id string) (Lease, bool, error)
	// EndStep ends a command; one already gone is no error.
	EndStep(ctx context.Context, id, reason string) error
	// LogPage reads one page of a command's log after after ("" from
	// the start).
	LogPage(ctx context.Context, id, after string) (LogPage, error)
}

// ErrNoLog says that there is no log: no such command, or its container has not begun or is
// gone. A caller tells them apart by the command's state (qits-3497).
var ErrNoLog = errors.New("there is no log of the command")

// Room is what one target would grant now (qits-3964): FreeMB of release
// memory, 0 with Detail saying why (not connected, quarantined, full).
// RequestsFree is how many more release requests it takes now: a request moves only to
// a target with one free (qits-4022).
type Room struct {
	TargetID     string
	Name         string
	FreeMB       int
	Detail       string
	RequestsFree int
	// MemoryFree is how many more release requests fit on the node by the
	// memory rule alone, ignoring the load rule (qits-6014): 0 when the node
	// is full by memory or away.
	MemoryFree int
	// Away says why it takes no request at all now, whatever it has free: it
	// is not connected, quarantined or in maintenance. "" when it is there.
	// RequestsFree and MemoryFree are 0 then.
	Away string
	// Held says that it is connected and yet takes nothing, because it is
	// quarantined or in maintenance: a request on it may move off.
	Held bool
	// MaintenanceUntil is when the maintenance window that holds the target
	// ends; nil outside a window, and in one that a person ends by hand
	// (qits-5200).
	MaintenanceUntil *time.Time
	// Provisioned is how many release requests are on it now.
	Provisioned int
	// Capabilities are the capabilities the target's runner reports true
	// (qits-4173): a request whose release.yml requires one moves only to a
	// target that reports it.
	Capabilities []string
	// TotalMB is all the memory for releases there, when nothing uses it; 0 when it is
	// not known (qits-5342).
	TotalMB int
	// MostMB is what a step is not to wait for more than there: beside what always runs on the
	// node, and what others held there for a while. FitsMB is the same as others hold it now,
	// by which a new place is chosen. Neither counts release requests. 0 when it is not known
	// (qits-5342).
	MostMB, FitsMB int
	// SizeMB is the most that one step can ever have there: the memory of the node less what
	// always runs on it for releases, whatever others use. 0 when it is not known.
	SizeMB int
	// Work is how much the node has to do, counted in release requests: those that are there,
	// or its load when that is more (room.Facts.Work). CPUs is its size, 0 when either is not
	// known (qits-5342).
	Work, CPUs int
	// BeginsMB is what a request's container is asked for with there, however little its step
	// needs (room.BeginMB).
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
			// What others hold there is not known.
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

// ErrNoNodes is HoldVolume's answer when no node is listed for releases (GET
// /placement-nodes): the request waits until one is (qits-6002).
var ErrNoNodes = errors.New("no node is on the list of nodes for releases")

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

// ImageBuild is what a build of an image builds (qits-3379).
type ImageBuild struct {
	Worktree      string
	Context       string
	DockerfileDir string
	Dockerfile    string
	// DockerfileContent, when non-empty, is the Dockerfile supplied by the
	// platform (qits-3026). OwnBuildScript writes it into its temp directory
	// and passes that directory as --local dockerfile=..., leaving the
	// worktree untouched and preserving the repository's root .dockerignore.
	DockerfileContent []byte
	Target            string
	Image             string
	Push              bool
	OutputDir         string
	BuildArgs         map[string]string
	// Tags are further full image refs that the same build is pushed as beside Image
	// (qits-3883): one build, one digest, several names. Push only.
	Tags []string
	// CacheFrom is an image ref whose inline layer cache the build imports
	// (qits-3883); a ref that does not exist yet costs only the cache.
	CacheFrom string
	// CacheInline exports the build's layer cache inline in the pushed image
	// (qits-3883): cache metadata in the image config, no extra blobs.
	CacheInline bool
}
