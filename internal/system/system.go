// Package system is this service's seam to qits-system: the request's work
// volume, held for the request's whole life, and the RELEASE leases its
// steps run in (one lease, one step container). Client implements System
// with qits-system-golib's leases client; the tests use fakes.
package system

import (
	"context"
	"errors"
	"net/http"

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
	Image     string
	User      string
	Env       map[string]string
	MemoryMB  int
}

// Lease is a step's lease as this service reads it.
type Lease struct {
	ID       string
	OwnerRef string
	State    string
	TargetID string
	// ExitCode is the step's verdict, set once the lease EXITED.
	ExitCode *int
	// OOMKilled: the kernel killed the step for its memory.
	OOMKilled bool
	Detail    string
}

// LogPage is one page of a step's log.
type LogPage struct {
	Text      string
	Truncated bool
	// Next is where the next page starts.
	Next string
}

// System is what this service asks qits-system.
type System interface {
	// HoldVolume holds the request's work volume; holding it again is no error.
	HoldVolume(ctx context.Context, workKey string) (Volume, error)
	// ReleaseVolume lets the volume go; a volume not held is no error.
	ReleaseVolume(ctx context.Context, workKey string) error
	// StartStep asks for a step's lease.
	StartStep(ctx context.Context, l StepLease) (Lease, error)
	// FindStep finds the live lease of an owner ref: the one a StartStep
	// whose answer was lost made.
	FindStep(ctx context.Context, ownerRef string) (Lease, bool, error)
	// Step reads a lease; found is false when qits-system holds none.
	Step(ctx context.Context, id string) (Lease, bool, error)
	// EndStep ends a lease; one already gone is no error.
	EndStep(ctx context.Context, id, reason string) error
	// LogPage reads a step's log after the line at after ("" from the start).
	LogPage(ctx context.Context, id, after string) (LogPage, error)
}

// ErrLogNotConnected is LogPage's answer until the log read is connected:
// qits-system serves GET /system/api/leases/{id}/log-page (qits-3408), and
// the leases client gains it with a release of qits-system-golib.
var ErrLogNotConnected = errors.New("system: the step log cannot be read yet; qits-system-golib has no log-page call in the version pinned here")

// Exists says whether err is qits-system's refusal of a second live lease
// for one owner ref.
func Exists(err error) bool { return leases.HasCode(err, leases.CodeLeaseExists) }

// InUse says whether err refuses to release a volume a live lease still uses.
func InUse(err error) bool { return leases.HasCode(err, leases.CodeWorkVolumeInUse) }

// Permanent says whether asking again will not help: qits-system refused
// the call as asked (a 4xx other than 409).
func Permanent(err error) bool {
	r, ok := leases.AsRefused(err)
	return ok && r.Permanent()
}

// Refusal is a refusal as qits-system sends it, for fakes: status and code.
func Refusal(op string, status int, code string) error {
	return &leases.Refused{Op: op, Status: status, Code: code, Message: http.StatusText(status)}
}

// Unreachable is a call qits-system did not answer, for fakes.
func Unreachable(op string) error {
	return &leases.Refused{Op: op, Err: errors.New("connection refused")}
}

// Client is System on qits-system-golib's leases client.
type Client struct {
	Leases *leases.Client
}

// New is a Client for the qits-system opts names (leases.New).
func New(opts leases.Options) (*Client, error) {
	c, err := leases.New(opts)
	if err != nil {
		return nil, err
	}
	return &Client{Leases: c}, nil
}

// HoldVolume holds the work volume (PUT /work-volumes/{workKey}).
func (c *Client) HoldVolume(ctx context.Context, workKey string) (Volume, error) {
	v, _, err := c.Leases.HoldWorkVolume(ctx, workKey)
	if err != nil {
		return Volume{}, err
	}
	return Volume{WorkKey: v.WorkKey, TargetID: v.TargetID, VolumeName: v.VolumeName}, nil
}

// ReleaseVolume marks the work volume for removal (DELETE /work-volumes/{workKey}).
func (c *Client) ReleaseVolume(ctx context.Context, workKey string) error {
	_, _, err := c.Leases.PurgeWorkVolume(ctx, workKey)
	return err
}

// StartStep creates the step's RELEASE lease (POST /leases).
func (c *Client) StartStep(ctx context.Context, l StepLease) (Lease, error) {
	got, err := c.Leases.CreateLease(ctx, leases.CreateLease{
		SlotType: leases.SlotRelease, OwnerRef: l.OwnerRef, ProjectID: l.ProjectID, WorkKey: l.WorkKey,
		Spec:          leases.LeaseSpec{Image: l.Image, Env: l.Env, User: l.User},
		ReleaseMemory: leases.ReleaseMB(l.MemoryMB),
	})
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

// LogPage is not connected yet: it answers ErrLogNotConnected.
func (c *Client) LogPage(context.Context, string, string) (LogPage, error) {
	return LogPage{}, ErrLogNotConnected
}

func leaseOf(l leases.Lease) Lease {
	return Lease{
		ID: l.ID, OwnerRef: l.OwnerRef, State: string(l.State), TargetID: l.TargetID, ExitCode: l.ExitCode,
		OOMKilled: l.OOMKilled != nil && *l.OOMKilled, Detail: l.Detail,
	}
}
