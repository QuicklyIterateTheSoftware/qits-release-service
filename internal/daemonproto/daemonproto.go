// Package daemonproto is the wire between qits-release and the step daemon
// in a release container (qits-5338): one WebSocket the daemon dials, JSON
// text frames, each with a "type".
//
// The daemon is the container's first process. qits-release never calls into
// the container: it offers a step (Run), asks for a page of a step's log
// (ReadLog) and cancels a step (Cancel), all down the connection the daemon
// opened. The daemon reports what its steps do.
//
// Exactly once: a step is named by its key, the exec id qits-release gives it
// (step-<runID>-<attempt>); a key matches ^[A-Za-z0-9._-]{1,200}$ and is
// neither "." nor ".." (it names a directory), else the daemon refuses it. The daemon runs a key at most once for the life of
// its container, also when the same Run arrives again after a reconnect, and
// answers a repeated Run with the step's state. A Started, Exited or Refused
// frame is sticky: the daemon sends it again after every reconnect until
// qits-release acknowledges it (Ack.Keys). qits-release handles each of them
// idempotently.
//
// Hello lists every step the daemon holds, so qits-release can tell after a
// lost connection which of its steps run, which ended and which the daemon
// never received (those it offers again).
package daemonproto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Path is the daemon's door on qits-release (wss://release.qits.<domain>/release/daemon).
const Path = "/release/daemon"

// The environment of a release container that belongs to the daemon. None of
// it reaches a step.
const (
	// EnvURL is the door's full wss URL.
	EnvURL = "QITS_RELEASE_DAEMON_URL"
	// EnvToken is the lease's token, the daemon's bearer on the door.
	EnvToken = "QITS_RELEASE_DAEMON_TOKEN"
	// EnvState is the daemon's state directory (DefaultState when unset).
	EnvState = "QITS_RELEASE_DAEMON_STATE"
	// EnvPreparerSpec is the mark of the spec a preparer's container was made
	// from (Hello.Spec, qits-5451).
	EnvPreparerSpec = "QITS_RELEASE_PREPARER_SPEC"
	// EnvLeaseID and EnvTargetID are set by qits-system's runner in every
	// RELEASE lease's container (a request's and the preparer).
	EnvLeaseID  = "QITS_LEASE_ID"
	EnvTargetID = "QITS_TARGET_ID"
)

// DefaultState is the daemon's state directory: on the container's own
// filesystem, so it outlives a restart of the container (the preparer's) and
// not the container.
const DefaultState = "/tmp/qits-step-daemon"

// Command is the subcommand of the qits-release-service binary that runs the
// daemon.
const Command = "step-daemon"

// MaxRunning is how many steps a daemon runs at once; a Run beyond it is
// refused Busy.
const MaxRunning = 4

// Withheld is the Error of a LogPage the daemon cannot redact: the step was
// started with a secret this daemon, restarted since, no longer holds. It is
// for good.
const Withheld = "withheld: started with a secret this daemon no longer holds"

// PageBytes is the most a LogPage carries.
const PageBytes = 256 * 1024

// MinSecret is the shortest secret value, in characters, that a log page
// redacts.
const MinSecret = 6

// Redacted is what a secret reads as in a log page.
const Redacted = "***"

// CancelGrace is how long a cancelled step has after TERM before KILL.
const CancelGrace = 10 * time.Second

// HeartbeatEvery is how often the daemon sends a Heartbeat.
const HeartbeatEvery = 20 * time.Second

// VolumeNotHeld is why a Run whose WorkKey folder is missing is refused, formatted with that
// key. internal/checkout reads the words (volumeRefused).
const VolumeNotHeld = "the work volume of %s is not held on this target"

// What the node's runner says of the node mirror (qits-5518): two files in
// MirrorDir, which it mounts read-only into a release container and replaces
// whole. An older runner mounts none.
const (
	MirrorDir = "/run/qits-node-mirror"
	// FileReleaseWaits is a ReleaseWaits; missing or empty when nothing waits.
	FileReleaseWaits = "release-waits"
	// FileMirrorStopped is the time (RFC 3339 with nanoseconds, UTC) right
	// before the mirror was last stopped; missing when it never was.
	FileMirrorStopped = "mirror-stopped"
)

// ReleaseWaits is why no step may start on the node, and until when at most:
// a runner that dies holds up no step for good.
type ReleaseWaits struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

// EnvSharedBuildHost is target.EnvSharedBuildHost: a Run with it is an image
// build the runner let in on the node's shared builder.
const EnvSharedBuildHost = "QITS_IMAGE_BUILD_BUILDKIT_HOST"

// maxReason is the most characters of the runner's reason in a refusal.
const maxReason = 300

// MirrorWaits is why a Run is refused while the runner waits to replace the
// node mirror: the runner's reason, short and on one line. It never reads as
// VolumeNotHeld, for which internal/checkout would hold the volume anew.
func MirrorWaits(reason string) string {
	reason = strings.Join(strings.FieldsFunc(reason, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	_, volume, _ := strings.Cut(VolumeNotHeld, "%s")
	if reason == "" || strings.Contains(reason, volume) {
		return "the node mirror is about to be replaced; a release step waits for that"
	}
	if r := []rune(reason); len(r) > maxReason {
		return string(r[:maxReason-1]) + "…"
	}
	return reason
}

// Frame types.
const (
	// daemon → qits-release
	TypeHello     = "hello"
	TypeHeartbeat = "heartbeat"
	TypeStarted   = "started"
	TypeExited    = "exited"
	TypeRefused   = "refused"
	TypeLogPage   = "logPage"
	TypeUsage     = "usage"
	// qits-release → daemon
	TypeAck     = "ack"
	TypeRun     = "run"
	TypeCancel  = "cancel"
	TypeReadLog = "readLog"
	TypeForget  = "forget"
)

// The states of a step as the daemon reports it.
const (
	StateRunning   = "RUNNING"
	StateExited    = "EXITED"
	StateCancelled = "CANCELLED"
	// StateLost: the step's process is gone with no exit code (the
	// container restarted under it), or it failed after the node mirror was
	// stopped under it (qits-5518).
	StateLost = "LOST"
)

// Step is what the daemon holds of one step.
type Step struct {
	Key       string     `json:"key"`
	State     string     `json:"state"`
	ExitCode  *int       `json:"exitCode,omitempty"`
	OOMKilled bool       `json:"oomKilled,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	// LogBytes is the size of its log now.
	LogBytes int64 `json:"logBytes"`
	// Usage is what its container and its node did while it ran; nil while it
	// runs, and where that could not be read.
	Usage *StepUsage `json:"usage,omitempty"`
}

// SampleEvery is how often the daemon reads the usage counters.
const SampleEvery = 5 * time.Second

// Counters are the running totals of a container or a node. They only grow
// (but for MemoryBytes, which is what is in use now), so the difference of
// two samples is what happened between them, whatever was lost in between.
type Counters struct {
	CPUMs int64 `json:"cpuMs"`
	// ReadBytes and WriteBytes are nil where the disk cannot be measured.
	ReadBytes   *int64 `json:"readBytes,omitempty"`
	WriteBytes  *int64 `json:"writeBytes,omitempty"`
	MemoryBytes int64  `json:"memoryBytes"`
	// The time in which some process waited for the resource (Linux's
	// pressure counters).
	WaitCPUMs    int64 `json:"waitCpuMs"`
	WaitDiskMs   int64 `json:"waitDiskMs"`
	WaitMemoryMs int64 `json:"waitMemoryMs"`
}

// UsageSample is one reading of the container (Own) and its whole node.
type UsageSample struct {
	At time.Time `json:"at"`
	// Cores and MemoryBytes are the node's; MemoryBytes is 0 where it is not known.
	Cores       int      `json:"cores"`
	MemoryBytes int64    `json:"memoryBytes"`
	Own         Counters `json:"own"`
	Node        Counters `json:"node"`
	// DiskEstimated: the disk use of the container is summed over its
	// processes, as its filesystem (ZFS) is outside the kernel's counters.
	DiskEstimated bool `json:"diskEstimated,omitempty"`
}

// StepUsage is the first and the last reading of a step.
type StepUsage struct {
	Start UsageSample `json:"start"`
	End   UsageSample `json:"end"`
	// Shared: another step ran in the container at some time beside it, so
	// the numbers are of both.
	Shared bool `json:"shared,omitempty"`
}

// Usage brings samples, oldest first. Nobody acknowledges it: the counters
// are totals, so a lost one costs detail only.
type Usage struct {
	Type    string        `json:"type"`
	Samples []UsageSample `json:"samples"`
}

// Hello is the daemon's first frame on every connection.
type Hello struct {
	Type     string `json:"type"`
	LeaseID  string `json:"leaseId,omitempty"`
	TargetID string `json:"targetId,omitempty"`
	Version  string `json:"version,omitempty"`
	// Spec is EnvPreparerSpec: "" in a request's container, and from a daemon
	// older than qits-5451.
	Spec  string `json:"spec,omitempty"`
	Steps []Step `json:"steps"`
}

// Heartbeat keeps the connection's idle timers apart.
type Heartbeat struct {
	Type string `json:"type"`
}

// Started: the daemon started Key's process. Sticky.
type Started struct {
	Type      string    `json:"type"`
	Key       string    `json:"key"`
	StartedAt time.Time `json:"startedAt"`
}

// Exited: Key ended, with its exit code (EXITED), by Cancel (CANCELLED), or
// with no exit code (LOST). Sticky.
type Exited struct {
	Type string `json:"type"`
	Step
}

// Refused: the daemon did not start Key under this Run; Busy says it runs
// MaxRunning steps now and takes Key when offered again. A refusal that is not
// Busy may be offered again under the same key too: the step waits, for its
// work folder (VolumeNotHeld) or for the node mirror (MirrorWaits). Sticky.
type Refused struct {
	Type   string `json:"type"`
	Key    string `json:"key"`
	Busy   bool   `json:"busy,omitempty"`
	Reason string `json:"reason"`
}

// LogPage answers ReadLog. Text is the log's bytes [Offset, Next), at most
// Max (PageBytes when 0), with every secret of the step redacted (so Text's
// length says nothing of the bytes it covers). A page ends on a whole UTF-8
// character, so Next may be less than Offset+Max; an invalid byte reads as
// U+FFFD. The next ReadLog asks from Next. There is nothing more now when
// Next == Size, or when Next == Offset: while the step runs, a page ends before
// an end of the log that may be the first part of a secret, or of a character,
// and comes empty when nothing is before it (qits-5628). Next is Offset also
// on a page with Missing or Error, and on one asked at or past Size.
// Size is the log's size now; Missing says the daemon holds no such step or no
// log of it.
type LogPage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Key       string `json:"key"`
	Offset    int64  `json:"offset"`
	Text      string `json:"text"`
	Next      int64  `json:"next"`
	Size      int64  `json:"size"`
	Missing   bool   `json:"missing,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Ack acknowledges the Hello (Hello true) and sticky frames, by key: the
// daemon stops re-sending what Keys names for the frame's type.
type Ack struct {
	Type  string   `json:"type"`
	Hello bool     `json:"hello,omitempty"`
	Of    string   `json:"of,omitempty"` // started, exited or refused
	Keys  []string `json:"keys,omitempty"`
}

// Run offers a step. Script is run as bash -c (sh -c without bash) in its
// own process group, with stdin from /dev/null and stdout and stderr to its
// log. Env is added to the container's own environment (the daemon's
// variables taken out) and wins. Workdir is its working directory; "" is
// WorkKey's directory under the container's root (/work/<key>) when WorkKey
// is set, else /tmp. A Run whose WorkKey folder is missing is refused
// (VolumeNotHeld), and so is one that arrives while the node mirror is to be
// replaced (MirrorWaits), but for a build with EnvSharedBuildHost. SecretFiles: each secret variable of Env (by
// IsSecret) is written to a tmpfs file and named by <KEY>_FILE instead.
type Run struct {
	Type        string            `json:"type"`
	Key         string            `json:"key"`
	Script      string            `json:"script"`
	Env         map[string]string `json:"env,omitempty"`
	Workdir     string            `json:"workdir,omitempty"`
	WorkKey     string            `json:"workKey,omitempty"`
	SecretFiles bool              `json:"secretFiles,omitempty"`
}

// Cancel stops Key: TERM to each process of its session and their descendants,
// KILL after CancelGrace to what is left. Key is CANCELLED once none is left,
// and RUNNING until then. A repeat does nothing; one ended or unknown is no
// error.
type Cancel struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

// ReadLog asks for a page of Key's log from Offset.
type ReadLog struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Key       string `json:"key"`
	Offset    int64  `json:"offset"`
	Max       int    `json:"max,omitempty"`
}

// Forget lets the daemon drop an ended step's log and files. It still
// refuses the key after (it keeps the key itself).
type Forget struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

// ErrUnknown: a frame of a type this side does not know. The receiver logs
// and skips it, so either side can be newer.
var ErrUnknown = errors.New("daemonproto: unknown frame type")

// Encode writes v as a frame; v must be one of this package's frames with its
// Type set.
func Encode(v any) ([]byte, error) { return json.Marshal(v) }

// Decode reads one frame into the matching type of this package.
func Decode(b []byte) (any, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return nil, fmt.Errorf("daemonproto: not a frame: %w", err)
	}
	var v any
	switch head.Type {
	case TypeHello:
		v = &Hello{}
	case TypeHeartbeat:
		v = &Heartbeat{}
	case TypeStarted:
		v = &Started{}
	case TypeExited:
		v = &Exited{}
	case TypeRefused:
		v = &Refused{}
	case TypeLogPage:
		v = &LogPage{}
	case TypeUsage:
		v = &Usage{}
	case TypeAck:
		v = &Ack{}
	case TypeRun:
		v = &Run{}
	case TypeCancel:
		v = &Cancel{}
	case TypeReadLog:
		v = &ReadLog{}
	case TypeForget:
		v = &Forget{}
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknown, head.Type)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return nil, fmt.Errorf("daemonproto: a %s frame: %w", head.Type, err)
	}
	return v, nil
}
