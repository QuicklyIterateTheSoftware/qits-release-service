package daemontarget

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// An image build that asks for its node's shared builder (qits-5338): the
// inner target is asked for the builder's address before the step is offered to
// the daemon, and told when the step is over, as the runner's clean-up waits
// for that. The step's row says that a build was asked for before the ask is
// sent, and that its end is owed until it was said (V0071), so neither a
// restart nor a lost answer leaves one open.

const (
	// endWait is how long one end may take.
	endWait = 10 * time.Second
	// endRetryMin and endRetryMax bound the wait before an end is tried
	// again; it doubles with each try.
	endRetryMin = 15 * time.Second
	endRetryMax = 10 * time.Minute
	// endTriesGone is how often the end of a build is tried before its row
	// is deleted with its container. Its runner then ends it by itself.
	endTriesGone = 5
	// askedAgain is how long an offered build may go without being asked for
	// again before it counts as given up.
	askedAgain = 5 * time.Minute
)

// sharedBuilder is who gives an image build its node's shared builder.
func (t *Target) sharedBuilder() (target.SharedBuilder, bool) {
	if t.Builders != nil {
		return t.Builders, true
	}
	b, ok := t.Inner.(target.SharedBuilder)
	return b, ok
}

// openBuild says whether a build of r's was asked for and not ended.
func openBuild(r store.ReleaseDaemonStep) bool { return r.BuildBegunAt != nil && r.BuildEndedAt == nil }

// buildID is the id of r's last build: its key, and from the second one on
// with its number, as an id that ended gets no builder again.
func buildID(r store.ReleaseDaemonStep) string {
	if r.BuildSeq > 1 {
		return r.Key + "." + strconv.Itoa(int(r.BuildSeq))
	}
	return r.Key
}

// sharedBuildEnv are the variables of a shared builder, which only runBuild sets.
var sharedBuildEnv = []string{target.EnvSharedBuildHost, target.EnvSharedBuildCA, target.EnvSharedBuildCert, target.EnvSharedBuildKey,
	target.EnvSharedBuildCaches}

// buildEnv is env with builder, the shared builder's variables, and never the ones the
// caller set. env itself is not changed.
func buildEnv(env, builder map[string]string) map[string]string {
	if len(builder) == 0 && !slices.ContainsFunc(sharedBuildEnv, func(k string) bool { _, set := env[k]; return set }) {
		return env
	}
	out := make(map[string]string, len(env)+len(builder))
	maps.Copy(out, env)
	for _, k := range sharedBuildEnv {
		delete(out, k)
	}
	maps.Copy(out, builder)
	return out
}

// settled is r's exec state. A step that is over has its build ended soon.
func (t *Target) settled(r store.ReleaseDaemonStep) target.ExecState {
	if openBuild(r) && r.State != daemonhost.Offered && r.State != daemonhost.Running {
		t.wake()
	}
	return stateOf(r)
}

// runBuild asks b for the shared builder and offers e to the daemon with its
// address. e has no row yet, or is OFFERED. Where the target cannot be asked,
// it is offered without one and uses its request's own builder.
func (t *Target) runBuild(ctx context.Context, b target.SharedBuilder, conn *daemonhost.Conn, containerID string, e target.Exec) (target.ExecState, error) {
	q := t.q()
	var r store.ReleaseDaemonStep
	began := true
	err := t.offering(ctx, containerID, e.ID, func(q *store.Queries) (err error) {
		r, err = q.BeginDaemonBuild(ctx, store.BeginDaemonBuildParams{LeaseID: containerID, Key: e.ID, BegunAt: t.now()})
		if began = !errors.Is(err, pgx.ErrNoRows); !began {
			return nil
		}
		return err
	})
	if err == nil && !began {
		r, found, err := t.step(ctx, containerID, e.ID)
		switch {
		case err != nil:
			return target.ExecState{}, err
		case !found:
			return target.ExecState{}, fmt.Errorf("%w: the row of %s in %s is gone", target.ErrNotReady, e.ID, containerID)
		case r.State != daemonhost.Offered:
			return t.settled(r), nil
		}
		t.ownBuilder(containerID, e.ID, "it was cancelled, or its build before is still being ended")
		return t.offer(ctx, conn, containerID, e, nil)
	}
	if err != nil {
		return target.ExecState{}, err
	}
	if err := t.mayStart(ctx, conn, containerID, e.ID, nil); err != nil {
		return target.ExecState{}, err
	}
	address, why, err := b.BeginImageBuild(ctx, containerID, buildID(r), e.Env[target.EnvSharedBuild])
	unasked := errors.Is(err, target.ErrNoSharedBuilder)
	if unasked {
		address, why, err = "", err.Error(), nil
	}
	if err != nil {
		// The step waits, and asks again. The build may have begun: its row
		// says so.
		return target.ExecState{}, err
	}
	var builder map[string]string
	if address != "" {
		if t.Builders != nil {
			if builder, err = t.Builders.BuildEnv(ctx, containerID, buildID(r)); err != nil {
				return target.ExecState{}, err
			}
		}
		if builder == nil {
			builder = map[string]string{}
		}
		builder[target.EnvSharedBuildHost] = address
	}
	r, err = q.AnswerDaemonBuild(ctx, store.AnswerDaemonBuildParams{LeaseID: containerID, Key: e.ID, BuildSeq: r.BuildSeq})
	if errors.Is(err, pgx.ErrNoRows) {
		return target.ExecState{}, fmt.Errorf("%w: the row of %s in %s went while it asked for the shared builder", target.ErrNotReady, e.ID, containerID)
	}
	if err != nil {
		return target.ExecState{}, err
	}
	if unasked {
		// This ask began no build, and a target that cannot be asked cannot be told of an
		// end: none is owed. The step asks under a new id if it is offered again.
		if err := q.EndDaemonBuild(ctx, store.EndDaemonBuildParams{LeaseID: containerID, Key: e.ID, BuildSeq: r.BuildSeq,
			BuildEndTries: r.BuildEndTries, EndedAt: t.now()}); err != nil {
			return target.ExecState{}, err
		}
		r.BuildEndedAt = ptr(t.now())
	}
	if r.State != daemonhost.Offered {
		return t.settled(r), nil
	}
	if address == "" {
		t.ownBuilder(containerID, e.ID, why)
	}
	return t.offer(ctx, conn, containerID, e, builder)
}

// ownBuilder logs, once per step and reason, why a build uses its request's own
// builder.
func (t *Target) ownBuilder(lease, key, why string) {
	if why == "" {
		why = "no reason was given"
	}
	t.mu.Lock()
	known := t.said[lease][key] == why
	if !known {
		if t.said == nil {
			t.said = map[string]map[string]string{}
		}
		if t.said[lease] == nil {
			t.said[lease] = map[string]string{}
		}
		t.said[lease][key] = why
	}
	t.mu.Unlock()
	if !known {
		t.log().Info("an image build gets no shared builder; it uses its request's own", "lease", lease, "step", key, "why", why)
	}
}

func (t *Target) kicks() chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.kick == nil {
		t.kick = make(chan struct{}, 1)
	}
	return t.kick
}

// wake has RunBuildEnds look now; it never blocks.
func (t *Target) wake() {
	select {
	case t.kicks() <- struct{}{}:
	default:
	}
}

// RunBuildEnds ends the builds whose step is over: at once when a read or a
// cancel of the step tells, else every every, until ctx ends.
func (t *Target) RunBuildEnds(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := t.EndBuilds(ctx, ""); err != nil && ctx.Err() == nil {
			t.log().Warn("the ended image builds could not be read; they are read again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-t.kicks():
		}
	}
}

// EndBuilds tries every end that is owed and due, of one lease or, with "", of
// all. One that fails is due again later, each time after a longer wait.
func (t *Target) EndBuilds(ctx context.Context, lease string) error {
	b, ok := t.sharedBuilder()
	if !ok {
		return nil
	}
	now := t.now()
	rows, err := t.q().ListOwedDaemonBuilds(ctx, store.ListOwedDaemonBuildsParams{Now: now, StaleAt: now.Add(-askedAgain)})
	if err != nil {
		return err
	}
	// Side by side: a target that does not answer holds up no other's.
	var wg sync.WaitGroup
	for _, r := range rows {
		if lease != "" && r.LeaseID != lease {
			continue
		}
		if r.State == daemonhost.Offered && r.CancelRequestedAt == nil && r.BuildEndTries == 0 {
			if t.Hub == nil || !t.Hub.Connected(r.LeaseID) {
				// The daemon may have taken it and could not say so yet.
				continue
			}
		}
		wg.Go(func() { t.endBuild(ctx, b, r) })
	}
	wg.Wait()
	return nil
}

func (t *Target) endBuild(ctx context.Context, b target.SharedBuilder, r store.ReleaseDaemonStep) {
	log := t.log().With("lease", r.LeaseID, "build", buildID(r))
	wait := min(endRetryMin<<min(r.BuildEndTries, 10), endRetryMax)
	c, err := t.q().ClaimDaemonBuildEnd(ctx, store.ClaimDaemonBuildEndParams{LeaseID: r.LeaseID, Key: r.Key, State: r.State,
		BuildSeq: r.BuildSeq, BegunAt: *r.BuildBegunAt, BuildEndTries: r.BuildEndTries, RetryAt: t.now().Add(wait)})
	if errors.Is(err, pgx.ErrNoRows) {
		// Another process ends it, or the step moved on.
		return
	}
	if err != nil {
		log.Warn("the end of an image build could not be claimed; it is tried again", "error", err)
		return
	}
	ectx, cancel := context.WithTimeout(ctx, endWait)
	defer cancel()
	if err := b.EndImageBuild(ectx, c.LeaseID, buildID(c)); err != nil && !errors.Is(err, target.ErrNotFound) {
		log.Warn("an image build could not be ended on its node; it is tried again", "tries", c.BuildEndTries, "after", wait, "error", err)
		return
	}
	if err := t.q().EndDaemonBuild(ctx, store.EndDaemonBuildParams{LeaseID: c.LeaseID, Key: c.Key, BuildSeq: c.BuildSeq,
		BuildEndTries: c.BuildEndTries, EndedAt: t.now()}); err != nil {
		log.Warn("the end of an image build could not be stored; it is said again", "error", err)
	}
}

// forgetSteps ends the builds of a container that ended and deletes its rows.
// The row of a build whose end failed stays for a few more tries.
func (t *Target) forgetSteps(ctx context.Context, lease string) error {
	q := t.q()
	tries := int32(0)
	if _, ok := t.sharedBuilder(); ok {
		tries = endTriesGone
		if err := q.LoseDaemonBuildSteps(ctx, store.LoseDaemonBuildStepsParams{LeaseID: lease, Detail: "the container ended", EndedAt: t.now()}); err != nil {
			return err
		}
		if err := t.EndBuilds(ctx, lease); err != nil {
			return err
		}
	}
	if err := q.DeleteDaemonSteps(ctx, store.DeleteDaemonStepsParams{LeaseID: lease, MaxTries: tries}); err != nil {
		return err
	}
	if t.Hub != nil {
		t.Hub.Drop(lease)
	}
	t.mu.Lock()
	delete(t.said, lease)
	t.mu.Unlock()
	return nil
}
