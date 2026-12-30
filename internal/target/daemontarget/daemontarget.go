// Package daemontarget is target.Target with the step daemon (qits-5338):
// the containers are the inner target's (internal/nodehome), and every step
// runs through the step daemon that is its container's first process and has
// dialled this service's door (internal/daemonhost). There is no other way to
// run a step.
//
//   - Every request container, and every standing preparer, starts the
//     daemon as its first process: its spec carries QITS_RELEASE_STEP (the
//     daemon, exec'd, so the container lives as long as the daemon does),
//     the door's URL and a token of its own (kind release-daemon at
//     qits-idp, no platform role). A request container's token is its owner
//     ref's, minted once and reused, so the same spec is asked for again. A
//     preparer's is its container's (BuilderEnv, internal/releasefiles).
//   - A request container is of the tools image, which carries the daemon:
//     internal/checkout refuses a step of any other image when it plans it,
//     and Start refuses one that reaches it all the same.
//   - Run offers a step to its container's daemon; one whose daemon is not
//     connected waits (target.ErrNotReady). State, Log and Cancel read the
//     step's row of release_daemon_step; a step with none is
//     target.ErrNotFound.
//   - A build that asks for the node's shared builder (target.EnvSharedBuild)
//     gets its address first (builds.go), and uses its request's own builder
//     where the target cannot be asked for it.
//   - A preparer's command starts only in a container of the spec put last
//     (qits-5451, nodefiles.go).
//   - End deletes the container's token and rows; Sweep deletes those of
//     containers that went without an End, and the release-daemon tokens at
//     qits-idp that no row holds.
package daemontarget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Kind is the token kind of a step daemon at qits-idp.
const Kind = "release-daemon"

// Binary is the qits-release-service binary in the tools image
// (qits-build-images-oci release-tools.Dockerfile).
const Binary = "/usr/local/bin/qits-release-service"

// StepEnv is the variable the runner runs as a release container's first
// process (qits-system-golib protocol.EnvReleaseStep).
const StepEnv = "QITS_RELEASE_STEP"

// StepCommand is what a container runs first: the daemon, exec'd, so the
// container lives as long as the daemon does. The daemon ends, and the
// container with it, when it is stopped (SIGTERM, as at the container's end)
// or its environment names no door or token; a door that refuses its token
// it keeps dialling (internal/stepdaemon).
const StepCommand = "exec " + Binary + " " + daemonproto.Command

// OfferWait is how long Run waits for the daemon to take a step.
const OfferWait = 10 * time.Second

// orphanAge is how old a release-daemon token at qits-idp, or a token row
// with no lease, must be before the sweep deletes it: younger, its
// container may be on its way.
const orphanAge = 10 * time.Minute

// Tokens is the part of the idp tokens client the target calls.
type Tokens interface {
	Commission(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error)
	Delete(ctx context.Context, tokenID string) bool
	List(ctx context.Context) ([]idptokens.Live, bool)
}

// Builders is a SharedBuilder with builders of its own.
type Builders interface {
	target.SharedBuilder
	// BuildEnv is what a build that has an address of BeginImageBuild needs beside it
	// (target.EnvSharedBuildCA and the others).
	BuildEnv(ctx context.Context, containerID, buildID string) (map[string]string, error)
}

// Target is a release target whose steps run through the step daemon.
type Target struct {
	// Inner holds the containers.
	Inner target.Containers
	// Builders gives an image build its node's shared builder (qits-5760,
	// internal/imagebuilder); nil: none has one.
	Builders Builders
	Hub      *daemonhost.Hub
	DB       store.DBTX
	Tokens   Tokens
	Logger   *slog.Logger
	// ToolsImage is the tools image, by any tag or digest: the one image
	// that carries the daemon, so the one a request container may run.
	ToolsImage string
	// URL is the door's wss URL (wss://release.qits.<domain>/release/daemon).
	URL string
	// OfferWait is how long Run waits for the daemon; OfferWait when 0.
	OfferWait time.Duration
	Now       func() time.Time

	mu       sync.Mutex
	targetOf map[string]string
	// nodeKinds: nodefiles.go.
	nodeKinds map[string]string
	// kick wakes RunBuildEnds; said is why a build got no address, by lease
	// and step, once logged.
	kick chan struct{}
	said map[string]map[string]string
}

var (
	_ target.Target = (*Target)(nil)
	_ target.Ranker = (*Target)(nil)
)

func (t *Target) log() *slog.Logger {
	if t.Logger != nil {
		return t.Logger
	}
	return slog.Default()
}

func (t *Target) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Target) offerWait() time.Duration {
	if t.OfferWait > 0 {
		return t.OfferWait
	}
	return OfferWait
}

func (t *Target) q() *store.Queries { return store.Open(t.DB) }

// tools says whether image is the tools image, whichever registry, tag or
// digest names it.
func (t *Target) tools(image string) bool { return target.SameImage(image, t.ToolsImage) }

// daemonEnv is what a container with the daemon carries.
func (t *Target) daemonEnv(token string) map[string]string {
	return map[string]string{StepEnv: StepCommand, daemonproto.EnvURL: t.URL, daemonproto.EnvToken: token}
}

// token is the daemon token of owner, minted once.
func (t *Target) token(ctx context.Context, owner string) (store.ReleaseDaemonToken, error) {
	q := t.q()
	row, err := q.GetDaemonToken(ctx, owner)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return row, err
	}
	if t.Tokens == nil {
		return row, errors.New("daemontarget: no idp tokens client")
	}
	issued, err := t.Tokens.Commission(ctx, Kind, owner, nil, []string{}, 0)
	if err != nil {
		return row, fmt.Errorf("the step daemon's token of %s: %w", owner, err)
	}
	row, err = q.InsertDaemonToken(ctx, store.InsertDaemonTokenParams{OwnerRef: owner, TokenID: issued.TokenID,
		Subject: issued.Subject, Token: issued.Token})
	if errors.Is(err, pgx.ErrNoRows) {
		// Another pass stored one first: that one stands.
		t.Tokens.Delete(ctx, issued.TokenID)
		return q.GetDaemonToken(ctx, owner)
	}
	if err != nil {
		t.Tokens.Delete(ctx, issued.TokenID)
	}
	return row, err
}

// Start asks for a request's container, whose first process is the daemon.
// A container of another image than the tools image has no daemon, and is
// never asked for: internal/checkout fails such a step when it plans it.
func (t *Target) Start(ctx context.Context, s target.Spec) (target.Container, error) {
	if !t.tools(s.Image) {
		return target.Container{}, fmt.Errorf("the image %s is not the tools image %s, so a container of it has no step daemon to run its steps", s.Image, t.ToolsImage)
	}
	tok, err := t.token(ctx, s.OwnerRef)
	if err != nil {
		return target.Container{}, err
	}
	env := make(map[string]string, len(s.Env)+3)
	maps.Copy(env, s.Env)
	maps.Copy(env, t.daemonEnv(tok.Token))
	s.Env = env
	c, err := t.Inner.Start(ctx, s)
	if err != nil {
		return c, err
	}
	t.remember(c)
	if c.ID != "" && (tok.LeaseID == nil || *tok.LeaseID != c.ID) {
		if err := t.q().SetDaemonTokenLease(ctx, store.SetDaemonTokenLeaseParams{OwnerRef: s.OwnerRef, LeaseID: &c.ID}); err != nil {
			return c, err
		}
	}
	return c, nil
}

func (t *Target) remember(c target.Container) {
	if c.ID == "" || c.TargetID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.targetOf == nil {
		t.targetOf = map[string]string{}
	}
	t.targetOf[c.ID] = c.TargetID
}

// Preparer answers the standing preparer of targetID: QUEUED, with
// target.ReplacingDetail, while it is exchanged (qits-5451).
func (t *Target) Preparer(ctx context.Context, targetID string) (target.Container, error) {
	c, err := t.Inner.Preparer(ctx, targetID)
	if err == nil {
		t.remember(c)
	}
	return c, err
}

// Preparers answers every live standing preparer.
func (t *Target) Preparers(ctx context.Context) ([]target.Container, error) {
	list, err := t.Inner.Preparers(ctx)
	for _, c := range list {
		t.remember(c)
	}
	return list, err
}

// SyncPreparer is the inner target's.
func (t *Target) SyncPreparer(ctx context.Context) error {
	s, ok := t.Inner.(interface {
		SyncPreparer(ctx context.Context) error
	})
	if !ok {
		return nil
	}
	return s.SyncPreparer(ctx)
}

// Rerank is the inner target's; target.ErrFixed without one.
func (t *Target) Rerank(ctx context.Context, containerID string, priority int) (bool, error) {
	r, ok := t.Inner.(target.Ranker)
	if !ok {
		return false, target.ErrFixed
	}
	return r.Rerank(ctx, containerID, priority)
}

// Get reads a container.
func (t *Target) Get(ctx context.Context, id string) (target.Container, error) {
	c, err := t.Inner.Get(ctx, id)
	if err == nil {
		t.remember(c)
	}
	return c, err
}

// Resize is the inner target's.
func (t *Target) Resize(ctx context.Context, containerID string, mb int) (target.Container, error) {
	return t.Inner.Resize(ctx, containerID, mb)
}

// stateOf is a row's exec state.
func stateOf(r store.ReleaseDaemonStep) target.ExecState {
	s := target.ExecState{ID: r.Key, OOMKilled: r.OomKilled, StartedAt: r.StartedAt, EndedAt: r.EndedAt}
	if r.ExitCode != nil {
		code := int(*r.ExitCode)
		s.ExitCode = &code
	}
	if r.Detail != nil {
		s.Detail = *r.Detail
	}
	switch r.State {
	case daemonhost.Running, daemonhost.Offered:
		s.State = target.ExecRunning
	case daemonhost.Exited:
		s.State = target.ExecExited
	case daemonhost.Cancelled:
		s.State = target.ExecCancelled
	default:
		s.State = target.ExecLost
	}
	return s
}

func (t *Target) step(ctx context.Context, containerID, id string) (store.ReleaseDaemonStep, bool, error) {
	r, err := t.q().GetDaemonStep(ctx, store.GetDaemonStepParams{LeaseID: containerID, Key: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// Run starts a step through the container's daemon, or answers the one of
// the same id. A container whose daemon is not connected waits for it
// (target.ErrNotReady).
func (t *Target) Run(ctx context.Context, containerID string, e target.Exec) (target.ExecState, error) {
	r, found, err := t.step(ctx, containerID, e.ID)
	if err != nil {
		return target.ExecState{}, err
	}
	b, asks := t.sharedBuilder()
	asks = asks && e.Env[target.EnvSharedBuild] != ""
	if found && r.State != daemonhost.Offered {
		return t.settled(r), nil
	}
	conn := t.conn(containerID)
	if conn == nil {
		return target.ExecState{}, notConnected(containerID, e.ID)
	}
	if found && r.CancelRequestedAt != nil {
		// Its end was asked for, and now it is wanted again: from the start, once
		// the daemon certainly has not the offer before.
		if r.UnheldAt == nil {
			offer := ""
			if r.Offer != nil && r.OfferedAt != nil && t.now().Sub(*r.OfferedAt) > time.Minute {
				offer = *r.Offer // no other caller is about to send it any more
			}
			go t.Hub.Settle(context.WithoutCancel(ctx), conn, e.ID, offer)
			return target.ExecState{}, fmt.Errorf("%w: the end of the step %s was asked for, and its step daemon is asked whether it has it", target.ErrNotReady, e.ID)
		}
		if err := t.q().ReviveDaemonStep(ctx, store.ReviveDaemonStepParams{LeaseID: containerID, Key: e.ID, CancelRequestedAt: *r.CancelRequestedAt}); err != nil {
			return target.ExecState{}, err
		}
	}
	if asks {
		return t.runBuild(ctx, b, conn, containerID, e)
	}
	return t.offer(ctx, conn, containerID, e, nil)
}

func (t *Target) conn(containerID string) *daemonhost.Conn {
	if t.Hub == nil {
		return nil
	}
	return t.Hub.Conn(containerID)
}

func notConnected(containerID, key string) error {
	return &target.DaemonAwayError{ContainerID: containerID, Key: key}
}

// offer offers e down conn, with the shared builder's variables when it has one,
// and answers what the daemon did with it within OfferWait. conn was taken before
// the offer is stored (daemonhost.Hub.Offer).
func (t *Target) offer(ctx context.Context, conn *daemonhost.Conn, containerID string, e target.Exec, builder map[string]string) (target.ExecState, error) {
	run := daemonproto.Run{Type: daemonproto.TypeRun, Key: e.ID, Script: e.Script, Env: buildEnv(e.Env, builder), Workdir: e.Workdir, SecretFiles: e.SecretFiles}
	kind, err := t.nodeKind(ctx, containerID)
	if err != nil {
		return target.ExecState{}, err
	}
	if kind == nodePreparer {
		run.WorkKey = e.WorkKey
	}
	var row store.ReleaseDaemonStep
	err = t.offering(ctx, containerID, e.ID, func(q *store.Queries) (err error) {
		row, err = q.OfferDaemonStep(ctx, store.OfferDaemonStepParams{LeaseID: containerID, Key: e.ID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// It runs or ended meanwhile.
		return t.State(ctx, containerID, e.ID)
	}
	if err != nil {
		return target.ExecState{}, err
	}
	// Looked at once the row is stored: a replica that puts a new spec writes
	// its mark first and looks for such rows then (Write), so one of the two
	// sees the other.
	if err := t.mayStart(ctx, conn, containerID, e.ID, row.Offer); err != nil {
		return target.ExecState{}, err
	}
	o, answered, err := t.Hub.Offer(ctx, conn, run, *row.Offer, t.offerWait())
	if errors.Is(err, daemonhost.ErrNotConnected) {
		return target.ExecState{}, notConnected(containerID, e.ID)
	}
	if err != nil {
		return target.ExecState{}, err
	}
	switch {
	case !answered:
		return target.ExecState{}, fmt.Errorf("%w: the step daemon of %s has not taken %s yet", target.ErrNotReady, containerID, e.ID)
	case o.Refused != nil && o.Refused.Busy:
		return target.ExecState{}, fmt.Errorf("%w: the step daemon: %s", target.ErrBusy, o.Refused.Reason)
	case o.Refused != nil:
		return target.ExecState{}, fmt.Errorf("%w: the step daemon refused %s: %s", target.ErrNotReady, e.ID, o.Refused.Reason)
	}
	r, found, err := t.step(ctx, containerID, e.ID)
	if err != nil {
		return target.ExecState{}, err
	}
	if !found {
		return target.ExecState{}, fmt.Errorf("%w: the step daemon of %s took %s and its row is gone", target.ErrNotFound, containerID, e.ID)
	}
	return t.settled(r), nil
}

// State reads a step.
func (t *Target) State(ctx context.Context, containerID, execID string) (target.ExecState, error) {
	r, found, err := t.step(ctx, containerID, execID)
	if err != nil {
		return target.ExecState{}, err
	}
	if !found {
		return target.ExecState{}, target.ErrNotFound
	}
	switch r.State {
	case daemonhost.Offered:
		return target.ExecState{}, target.ErrNotFound
	case daemonhost.Running:
		if t.Hub != nil && t.Hub.Connected(containerID) {
			break
		}
		gone, err := t.gone(ctx, containerID)
		if err != nil {
			return target.ExecState{}, err
		}
		if !gone {
			break
		}
		now := t.now()
		ended, err := t.q().EndDaemonStep(ctx, store.EndDaemonStepParams{LeaseID: containerID, Key: execID, State: daemonhost.Lost,
			Detail: ptr("the container ended while its step daemon was away"), StartedAt: r.StartedAt, EndedAt: &now})
		if errors.Is(err, pgx.ErrNoRows) {
			// It ended meanwhile.
			r, _, err = t.step(ctx, containerID, execID)
			if err != nil {
				return target.ExecState{}, err
			}
			return t.settled(r), nil
		}
		if err != nil {
			return target.ExecState{}, err
		}
		r = ended
	}
	return t.settled(r), nil
}

func ptr[T any](v T) *T { return &v }

// Log reads one page of a step's log after after, a byte offset.
func (t *Target) Log(ctx context.Context, containerID, execID, after string) (target.LogPage, error) {
	r, found, err := t.step(ctx, containerID, execID)
	if err != nil {
		return target.LogPage{}, err
	}
	if !found {
		return target.LogPage{}, fmt.Errorf("%w: the step daemon of %s holds no step %s", target.ErrNotFound, containerID, execID)
	}
	var offset int64
	if after != "" {
		n, err := strconv.ParseInt(after, 10, 64)
		if err != nil || n < 0 {
			return target.LogPage{}, fmt.Errorf("%w: %q is no byte offset", target.ErrBadCursor, after)
		}
		offset = n
	}
	if r.State == daemonhost.Offered {
		return target.LogPage{}, fmt.Errorf("%w: the step daemon of %s has not started %s", target.ErrNotFound, containerID, execID)
	}
	if t.Hub == nil {
		return target.LogPage{}, notConnected(containerID, execID)
	}
	p, err := t.Hub.ReadLog(ctx, containerID, execID, offset, daemonproto.PageBytes)
	if err != nil {
		return target.LogPage{}, fmt.Errorf("the log of %s in %s: %w", execID, containerID, err)
	}
	switch {
	case p.Missing:
		return target.LogPage{}, fmt.Errorf("%w: the step daemon of %s holds no log of %s", target.ErrNotFound, containerID, execID)
	case p.Error == daemonproto.Withheld:
		// Started with a secret its daemon, restarted since, no longer
		// holds: the log cannot be redacted, for good.
		return target.LogPage{}, fmt.Errorf("%w: the step daemon of %s: %s", target.ErrLogWithheld, containerID, p.Error)
	case p.Error != "":
		return target.LogPage{}, fmt.Errorf("the step daemon of %s cannot read the log of %s: %s", containerID, execID, p.Error)
	}
	// The page is the log's bytes [offset, Next), redacted: the next one
	// starts at Next, which the redacted text's length does not tell. A
	// Next that does not move on is no next page.
	out := target.LogPage{Text: p.Text, End: strconv.FormatInt(p.Next, 10)}
	if p.Next > offset && p.Next < p.Size {
		out.Next = strconv.FormatInt(p.Next, 10)
	}
	return out, nil
}

// Cancel stops a step; one ended, or one the daemon never had, is no
// error.
func (t *Target) Cancel(ctx context.Context, containerID, execID string) error {
	r, found, err := t.step(ctx, containerID, execID)
	if err != nil || !found {
		return err
	}
	if _, err := t.q().CancelDaemonStep(ctx, store.CancelDaemonStepParams{LeaseID: containerID, Key: execID, CancelRequestedAt: ptr(t.now())}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if t.Hub != nil {
		// Not connected here: the Cancel is sent once the daemon connects, or on
		// a heartbeat by the process it is connected to (Hub.sendCancels).
		_ = t.Hub.Cancel(ctx, containerID, execID)
	}
	if openBuild(r) {
		t.wake()
	}
	return nil
}

// End ends a request's container, then its image builds, its daemon's token
// and rows.
func (t *Target) End(ctx context.Context, containerID, reason string) error {
	if err := t.Inner.End(ctx, containerID, reason); err != nil && !errors.Is(err, target.ErrNotFound) {
		return err
	}
	return t.forget(ctx, containerID)
}

// forget deletes the daemon token of the container's lease, at idp and
// here, ends its image builds and deletes its rows. A token idp did not
// delete stays for the sweep.
func (t *Target) forget(ctx context.Context, lease string) error {
	q := t.q()
	rows, err := q.ListDaemonTokensOfLease(ctx, &lease)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if t.Tokens == nil || !t.Tokens.Delete(ctx, r.TokenID) {
			t.log().Warn("the step daemon's token could not be deleted at qits-idp; the sweep tries again", "owner_ref", r.OwnerRef, "token_id", r.TokenID)
			continue
		}
		if err := q.DeleteDaemonToken(ctx, r.OwnerRef); err != nil {
			return err
		}
	}
	if err := t.forgetSteps(ctx, lease); err != nil {
		return err
	}
	t.mu.Lock()
	delete(t.targetOf, lease)
	delete(t.nodeKinds, lease)
	t.mu.Unlock()
	return nil
}

// gone says whether a container ended, or is not known. An image builder, and what
// internal/releasefiles keeps, is there until this service gives it up.
func (t *Target) gone(ctx context.Context, lease string) (bool, error) {
	if builder, err := t.q().HasImageBuilderContainer(ctx, lease); err != nil || builder {
		return false, err
	}
	c, err := t.Inner.Get(ctx, lease)
	if errors.Is(err, target.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return c.State == target.Ended, nil
}

// Sweep deletes the tokens and rows of containers that went without an
// End, and the release-daemon tokens at qits-idp that no row holds.
func (t *Target) Sweep(ctx context.Context) error {
	q := t.q()
	tokens, err := q.ListDaemonTokens(ctx)
	if err != nil {
		return err
	}
	known, bound := map[string]bool{}, map[string]bool{}
	for _, r := range tokens {
		known[r.TokenID] = true
		if r.LeaseID == nil {
			if t.now().Sub(r.CreatedAt) > orphanAge && t.Tokens != nil && t.Tokens.Delete(ctx, r.TokenID) {
				if err := q.DeleteDaemonToken(ctx, r.OwnerRef); err != nil {
					return err
				}
			}
			continue
		}
		bound[*r.LeaseID] = true
		gone, err := t.gone(ctx, *r.LeaseID)
		if err != nil {
			t.log().Warn("the sweep could not read a step daemon's lease", "lease", *r.LeaseID, "error", err)
			continue
		}
		if gone {
			if err := t.forget(ctx, *r.LeaseID); err != nil {
				return err
			}
		}
	}
	// The rows of a preparer that went, and those kept for a build whose end
	// failed.
	leases, err := q.ListDaemonStepLeases(ctx)
	if err != nil {
		return err
	}
	for _, lease := range leases {
		if bound[lease] {
			continue
		}
		gone, err := t.gone(ctx, lease)
		if err != nil {
			t.log().Warn("the sweep could not read a step daemon's lease", "lease", lease, "error", err)
			continue
		}
		if gone {
			if err := t.forgetSteps(ctx, lease); err != nil {
				return err
			}
		}
	}
	if t.Tokens == nil {
		return nil
	}
	live, ok := t.Tokens.List(ctx)
	if !ok {
		return nil
	}
	for _, l := range live {
		if l.ContextKind != Kind || known[l.TokenID] || t.now().Sub(l.CreatedAt) < orphanAge {
			continue
		}
		// A token younger than orphanAge may be between its commission and
		// its row; an older one no row holds is nobody's.
		t.Tokens.Delete(ctx, l.TokenID)
	}
	return nil
}

// RunSweep sweeps every every until ctx ends.
func (t *Target) RunSweep(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := t.Sweep(ctx); err != nil && ctx.Err() == nil {
			t.log().Warn("the step daemons' sweep failed; it runs again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
