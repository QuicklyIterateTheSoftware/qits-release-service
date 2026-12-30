// Package target is what qits-release needs of a release target to run a
// fold's pipeline (ticket qits-3601): one standing preparer per target,
// one container per request, steps run in either, and the memory of a
// request's container resized in place.
//
// internal/target/systemtarget implements its containers (Containers) on
// qits-system's leases API (qits-system-golib); internal/target/daemontarget
// runs its steps (Steps) through the step daemon of each container
// (qits-5338); internal/target/targettest is a fake of both. Every call
// here is assumed to be idempotent by the key the caller gives (a step id,
// an owner ref), so a pass that lost an answer asks again and finds what it
// made.
package target

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The states of a container (the preparer and a request's container
// alike).
const (
	// Queued: asked for; no target holds it yet.
	Queued = "QUEUED"
	// Starting: placed on a target; its process does not run yet.
	Starting = "STARTING"
	// Running: commands may run in it.
	Running = "RUNNING"
	// Ended: gone, by End or because the target lost it.
	Ended = "ENDED"
)

// The states of a step (an Exec).
const (
	ExecRunning   = "RUNNING"
	ExecExited    = "EXITED"
	ExecCancelled = "CANCELLED"
	// ExecLost: the container went while the command ran; no exit code.
	ExecLost = "LOST"
)

// ErrNotFound: no such container or step of this service.
var ErrNotFound = errors.New("target: no such container or step")

// ErrLogWithheld: the step's log is held and not shown, for good: the step
// was started with a secret and its step daemon restarted since, so the log
// can no longer be redacted (qits-4763, qits-5338). Asking again never
// helps, not after the step ended either.
var ErrLogWithheld = errors.New("target: the step's log is withheld")

// ErrBadCursor: a log page asked after a cursor that is not this log's kind
// (a command's log pages by byte offset, qits-3990).
var ErrBadCursor = errors.New("target: no cursor of this log")

// ErrBusy: the container runs as many commands as it may, or one for that
// request already; the command waits and is run again later.
var ErrBusy = errors.New("target: the container runs as many commands as it may")

// ErrFixed: the container's memory cannot be resized; its commands run
// under the limit it has. An older qits-system keeps its preparer at a fixed
// limit (qits-3950).
var ErrFixed = errors.New("target: the container's memory is fixed")

// NeverFitsError: a size larger than the target's whole release memory. It
// never runs there; the target's release memory is the setting to raise.
type NeverFitsError struct {
	Detail string
	// Nowhere: no node of either home is large enough, so waiting and moving are both in
	// vain (qits-5342). Only the containers of nodes-control say it.
	Nowhere bool
	// MostMB, when known, is the most that one command can have there, beside what always
	// runs on the node. Only the containers of nodes-control say it.
	MostMB int
	// Node is the name of the node, with MostMB.
	Node string
	// Others: it would fit without what others than release requests use there now.
	Others bool
}

func (e *NeverFitsError) Error() string { return "target: " + e.Detail }

// WaitsError: the container cannot be asked for yet; the step waits, and shows why
// (qits-5342).
type WaitsError struct{ Detail string }

func (e *WaitsError) Error() string { return "target: " + e.Detail }

// RefusedError: the container is not to be had, and asking again does not help: the step
// fails with the reason (qits-5342).
type RefusedError struct{ Detail string }

func (e *RefusedError) Error() string { return "target: " + e.Detail }

// ErrNotReady: the target did not start the command for now (its container's
// step daemon is not connected, or refused it, as a preparer's does before the
// request's directory is there); the command waits and is run again later.
var ErrNotReady = errors.New("target: the command cannot start yet")

// ReplacingDetail is what a command reads that waits for its preparer's
// container to be exchanged for one of the newer spec.
const ReplacingDetail = "the preparer is being replaced with the newer image"

// ErrReplacing is the ErrNotReady of a preparer whose container is being
// exchanged: a command started now would be cut off with it (qits-5451).
var ErrReplacing = fmt.Errorf("%w: %s", ErrNotReady, ReplacingDetail)

// ErrUpdateWaits: the preparers' new spec is not put yet, because a command
// just started in one, perhaps by another replica. It is put on a later pass.
var ErrUpdateWaits = errors.New("target: the preparers' update waits for a command that just started")

// ErrTargetFull is Start's answer for a request that counts on no node now
// (its container ended at a gate) while the node of its work volume holds
// as many requests as it builds at once (qits-4037): it does not resume
// there, it moves, or waits in the queue.
var ErrTargetFull = errors.New("target: the node holds as many requests as it builds at once")

// Container is a preparer or a request's container.
type Container struct {
	ID       string
	TargetID string
	State    string
	// RequestedMB is the release memory the container asks for now;
	// GrantedMB what the target gives it and its container is limited to.
	// The preparer has both, like a request's container (qits-3950).
	RequestedMB int
	GrantedMB   int
	// HeldMB is what qits-system grants the container in its pool now,
	// applied by its runner or not; 0 when the target does not say
	// (GrantedMB counts then). It only says whether the container's ask
	// still waits for memory (qits-4219): never start a command by it,
	// only by GrantedMB (qits-3945).
	HeldMB int
	// KeepsItself: its home keeps what a step needed for the next one, for a moment and only
	// while nobody waits. So its ask is always what it needs (qits-5342); at qits-system the
	// ask stays instead (qits-4219).
	KeepsItself bool
	// RoomMB, of a request's container that waits for room on its node, is how much memory
	// that is; 0 when it does not, or when the target only says it in words (Detail), as
	// qits-system does (qits-5342).
	RoomMB int
	// NeverFits: what it asks for and waits for is more than its node had for one request for a
	// while, whatever other release requests do: Resize says so, and why (qits-5342).
	NeverFits bool
	// Detail says why a container is queued or ended, as the target says.
	Detail string
	// Home, of a preparer, tells the two apart that a node may have: AtNodesControl, or ""
	// for the one in a lease (qits-5342).
	Home string
	// SpecHash, of a preparer, is qits-system's hash of the preparers' spec
	// it holds now, which its container may not run yet (qits-5451).
	SpecHash string
	// Root holds a request's directory at Root/<work key>, in a preparer
	// and in a request's container alike (/work on
	// qits-system-runner-daemon), so a path is the same in both. Commands
	// are told it, never assume it.
	Root string
}

// AtNodesControl is the Home of what is a container of nodes-control.
const AtNodesControl = "nodes-control"

// PreparerRecord keeps which preparer spec was put last, across processes
// (qits-5451). qits-system answers no env value, so the spec's mark cannot be
// read back from it.
type PreparerRecord interface {
	// Unaccepted says whether a spec was written and qits-system is not known
	// to have accepted it: it must be put again, by whichever process.
	Unaccepted(ctx context.Context) (bool, error)
	// Write records the spec of mark right before it is put. held is the hash
	// of the spec qits-system holds now. ErrUpdateWaits: do not put it now.
	Write(ctx context.Context, mark, held string) error
	// Accept records that qits-system holds the spec of mark as hash.
	// changedAt is the time right before the put; nil when it changed nothing.
	Accept(ctx context.Context, mark, hash string, changedAt *time.Time) error
}

// PreparerOnSpec says whether the preparer of a target runs the spec put last.
type PreparerOnSpec struct {
	TargetID string
	// Running: its lease is RUNNING.
	Running bool
	// On: its step daemon is connected and its container is of that spec.
	On bool
}

// Spec asks for a request's container.
type Spec struct {
	// OwnerRef names the container; asking again with the same ref
	// answers the one already made.
	OwnerRef string
	// WorkKey is the request's volume: the container sees that volume
	// alone, at its Root.
	WorkKey string
	// Image is the container's image, pinned by digest.
	Image string
	// User is the uid:gid its commands run as; "" the image's.
	User string
	// Env is the container's own environment; a command's Env is added on
	// top of it, and wins.
	Env map[string]string
	// LimitMB is the memory limit the container starts with: no release
	// memory is asked for (0 MB requested); Resize grows it for a command.
	LimitMB int
	// Priority is the request's (requests.Rank), higher first
	// (qits-3950). A live container is re-ranked with Ranker, never by
	// asking for it again.
	Priority int
	// ProjectID (a UUID) and Repository name the request's repository
	// (qits-3545). The target mounts that repository's objects from its
	// node git mirror, read-only, at the path the checkout borrows them
	// from (dsl.NodeGitObjects), when the mirror holds it. Either empty:
	// nothing is mounted.
	ProjectID  string
	Repository string
	// GitReadOnly mounts the request's git store (<root>/git) read-only in
	// the container (qits-3510): what runs there is the repository's code,
	// and only the preparer writes the store.
	GitReadOnly bool
	// Requires is release.yml's requires: (qits-4173): the capabilities
	// the container's target must report (leases.CreateLease.Requires).
	Requires []string
}

// Exec is one step, a command run in a running container.
type Exec struct {
	// ID is the caller's: running a step of the same id again answers the
	// one already started.
	ID string
	// Script is run as bash -c with Env added to the container's own
	// environment; Workdir is its working directory.
	Script  string
	Env     map[string]string
	Workdir string
	// User is the uid:gid it runs as; "" the image's.
	User string
	// MemoryMB, in the preparer, caps this command alone (its own cgroup
	// below the preparer's): a dependency step that declares memory (pnpm
	// install, 3000 MB) gets that much, and no more, beside the others. 0
	// is the preparer's fixed share per command. A request's container
	// ignores it: its memory is the container's (Resize).
	MemoryMB int
	// WorkKey, in the preparer, is the request whose volume the command
	// sees, at Container.Root/<work key>, and no other. In a request's
	// container it is that request's own, or "". Each command in the
	// preparer also has its own /tmp and HOME.
	WorkKey string
	// SecretFiles hands the command its secrets (QITS_TOKEN and
	// QITS_TOKEN_SUBJECT) as files the step daemon writes to a tmpfs, each named
	// by <KEY>_FILE, never as variables of its environment (qits-3510).
	SecretFiles bool
}

// ExecState is what a command did.
type ExecState struct {
	ID        string
	State     string
	ExitCode  *int
	OOMKilled bool
	// Detail is the target's own reason for a command that ended without an
	// exit code; "" when it gave none.
	Detail    string
	StartedAt *time.Time
	EndedAt   *time.Time
}

// LogPage is one page of a step's log.
type LogPage struct {
	Text string
	// Next is where the next page starts; "" when there is no more now.
	Next string
	// End is where this page ends, also when there is no more now. "" when
	// the target does not say: Text is then as long as what it stands for.
	End string
}

// Ranker is a Target that re-ranks a request's work (qits-3950).
type Ranker interface {
	// Rerank moves the live container containerID, and every live lease of
	// its request, to priority. It never makes a container: found is false
	// when the container no longer waits or runs, and then there is nothing
	// to re-rank. ErrFixed: this qits-system cannot re-rank.
	Rerank(ctx context.Context, containerID string, priority int) (found bool, err error)
}

// EnvSharedBuild asks for the node's shared image builder (qits-5447) and
// names the image for its clean-up: SharedBuilder is asked for the address
// before the step is offered (daemontarget).
const EnvSharedBuild = "QITS_IMAGE_BUILD_SHARED"

// EnvSharedBuildHost is the shared builder's address as the build reads it.
// Without it the build uses its request's own builder.
const EnvSharedBuildHost = "QITS_IMAGE_BUILD_BUILDKIT_HOST"

// What a build in a builder of internal/imagebuilder gets beside its address (qits-5760):
// the builder's authority, a certificate for this build and its key, each a PEM in base64,
// and the name space of its cache mounts. The step daemon takes the key for a secret by
// its name: it is neither written down nor shown in a log.
const (
	EnvSharedBuildCA     = "QITS_IMAGE_BUILD_TLS_CA"
	EnvSharedBuildCert   = "QITS_IMAGE_BUILD_TLS_CERT"
	EnvSharedBuildKey    = "QITS_IMAGE_BUILD_TLS_PRIVATE_KEY"
	EnvSharedBuildCaches = "QITS_IMAGE_BUILD_CACHE_NS"
)

// SharedBuilderName is the name in the certificate of every such builder.
const SharedBuilderName = "qits-image-builder"

// ErrNoSharedBuilder: the target cannot be asked for its node's shared builder
// (an older runner or qits-system); the build uses its request's own.
var ErrNoSharedBuilder = errors.New("target: the node's shared builder cannot be asked for")

// SharedBuilder is a release target that is asked for its node's shared image
// builder (qits-5338).
type SharedBuilder interface {
	// BeginImageBuild answers the shared builder's address for build buildID
	// of image in a running container; "" and why when the build uses its
	// request's own. Asked again for a build not ended, it answers the same;
	// one that ended gets none. ErrNotReady: it waits. ErrNoSharedBuilder.
	BeginImageBuild(ctx context.Context, containerID, buildID, image string) (address, why string, err error)
	// EndImageBuild says the build is over; one not known is no error.
	// ErrNotFound: there is no such container. ErrNoSharedBuilder.
	EndImageBuild(ctx context.Context, containerID, buildID string) error
}

// Containers is the container part of a release target: the standing
// preparers and a request's containers, their memory, their end.
// internal/target/systemtarget implements it on qits-system's leases.
type Containers interface {
	// Preparer makes the standing preparer of a target live and answers
	// it. It reaches every request's volume on that target (each step sees
	// one, Exec.WorkKey) and is the only container a platform credential
	// enters. Its memory is resized for its commands like a request
	// container's (qits-3950).
	Preparer(ctx context.Context, targetID string) (Container, error)
	// Preparers answers every live standing preparer, so their memory can
	// be given back when nothing runs in them.
	Preparers(ctx context.Context) ([]Container, error)
	// Start asks for a request's container; asking again with the same
	// OwnerRef answers it.
	Start(ctx context.Context, s Spec) (Container, error)
	// Get reads a container; ErrNotFound when there is none.
	Get(ctx context.Context, id string) (Container, error)
	// Resize asks for mb of release memory for a container, a request's
	// or a preparer, in place: the container keeps running. The answer
	// says what is granted now; a grant that waits for memory comes later
	// (Get). ErrFixed: its memory is not resized (an older qits-system's
	// preparer). *NeverFitsError: mb is more than the target offers.
	Resize(ctx context.Context, containerID string, mb int) (Container, error)
	// End ends a request's container; one already gone is no error.
	End(ctx context.Context, containerID, reason string) error
}

// Steps is the step part of a release target: the commands run in a
// container, by the step daemon that is the container's first process
// (internal/target/daemontarget, qits-5338).
type Steps interface {
	// Run starts a step in a running container.
	Run(ctx context.Context, containerID string, e Exec) (ExecState, error)
	// State reads a step.
	State(ctx context.Context, containerID, execID string) (ExecState, error)
	// Log reads one page of a step's log after after ("" from its start).
	Log(ctx context.Context, containerID, execID, after string) (LogPage, error)
	// Cancel stops a step with all its processes; one already done is no
	// error.
	Cancel(ctx context.Context, containerID, execID string) error
}

// Target is a release target as qits-release drives it: its containers
// and the steps run in them.
type Target interface {
	Containers
	Steps
}

// SameImage says whether a and b name the same image repository, whichever
// registry host, tag or digest names it: a step of the tools image pinned
// by digest is still the tools image.
func SameImage(a, b string) bool {
	return a != "" && b != "" && hostless(a) == hostless(b)
}

// repository is an image's name without its tag or digest.
func repository(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

// hostless is an image's repository without a registry host.
func hostless(image string) string {
	r := repository(image)
	if first, rest, ok := strings.Cut(r, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return rest
	}
	return r
}

// DaemonAwayError is an ErrNotReady: the step daemon of the container is not
// connected, and Key waits for it.
type DaemonAwayError struct{ ContainerID, Key string }

func (e *DaemonAwayError) Error() string {
	return fmt.Sprintf("%v: the step daemon of %s is not connected; %s waits for it", ErrNotReady, e.ContainerID, e.Key)
}

func (e *DaemonAwayError) Unwrap() error { return ErrNotReady }

// Daemon is what is known of a container's step daemon in this process.
type Daemon struct {
	Connected bool
	// Seen is when it was last connected; zero when it never was.
	Seen time.Time
	// Refused is why the door refused it last; "" when it knows of no refusal
	// since the daemon was last connected.
	Refused string
}

// OpenStep is a step of a container with no stored end.
type OpenStep struct {
	Key string
	// Offered: it was offered, and its daemon did not say whether it took it.
	Offered bool
	// Stopped: its end was asked for (a cancel, its time limit, a newer move)
	// long enough ago that no offer of it is on its way any more.
	Stopped bool
}

// DaemonWatch is a Target whose steps wait for a step daemon (qits-5338).
type DaemonWatch interface {
	// Daemon answers for the container of ownerRef.
	Daemon(containerID, ownerRef string) Daemon
	// Online answers the targets whose runner is connected, and since when.
	Online(ctx context.Context) (map[string]time.Time, error)
	// OpenSteps lists the container's steps with no stored end.
	OpenSteps(ctx context.Context, containerID string) ([]OpenStep, error)
	// GiveUp decides to end a request's container for its daemon: from then on
	// no step is offered to it. false, and nothing decided, when the daemon is
	// connected or a step has no end and was not stopped.
	GiveUp(ctx context.Context, containerID string) (bool, error)
	// Withdraw asks for the end of a step that was only offered, if it was.
	Withdraw(ctx context.Context, containerID, key string) error
}
