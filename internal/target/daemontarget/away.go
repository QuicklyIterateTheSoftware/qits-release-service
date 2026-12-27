package daemontarget

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// What internal/checkout asks of a container whose step daemon stays away
// (target.DaemonWatch, daemonwait.go there).

var _ target.DaemonWatch = (*Target)(nil)

// online is an inner target that knows which nodes are connected, and which
// commands of the version before still run (systemtarget.Target).
type online interface {
	Online(ctx context.Context) (map[string]time.Time, error)
	RunningExec(ctx context.Context, containerID string) (string, error)
}

// offering is daemonhost.Offering for the step key: a container that is being
// ended is one the step waits for the end of.
func (t *Target) offering(ctx context.Context, containerID, key string, f func(q *store.Queries) error) error {
	err := daemonhost.Offering(ctx, t.DB, containerID, f)
	if errors.Is(err, daemonhost.ErrEnding) {
		return fmt.Errorf("%w: %v; %s waits for the new one", target.ErrNotReady, err, key)
	}
	return err
}

// Daemon answers what this process knows of the container's daemon.
func (t *Target) Daemon(containerID, ownerRef string) target.Daemon {
	if t.Hub == nil {
		return target.Daemon{}
	}
	return target.Daemon{Connected: t.Hub.Connected(containerID), Seen: t.Hub.Seen(containerID), Refused: t.Hub.Refused(ownerRef)}
}

// Online is the inner target's.
func (t *Target) Online(ctx context.Context) (map[string]time.Time, error) {
	o, ok := t.Inner.(online)
	if !ok {
		return nil, errors.New("this target does not say which nodes are connected")
	}
	return o.Online(ctx)
}

// RunningExec is the inner target's.
func (t *Target) RunningExec(ctx context.Context, containerID string) (string, error) {
	o, ok := t.Inner.(online)
	if !ok {
		return "", errors.New("this target does not say which commands run")
	}
	return o.RunningExec(ctx, containerID)
}

// OpenSteps lists the container's steps with no stored end.
func (t *Target) OpenSteps(ctx context.Context, containerID string) ([]target.OpenStep, error) {
	rows, err := t.q().ListOpenDaemonSteps(ctx, containerID)
	if err != nil {
		return nil, err
	}
	out := make([]target.OpenStep, 0, len(rows))
	for _, r := range rows {
		out = append(out, target.OpenStep{Key: r.Key, Offered: r.State == daemonhost.Offered, Stopped: daemonhost.Stopped(r, t.now())})
	}
	return out, nil
}

// GiveUp decides to end the container, unless its daemon is connected here or a
// step may run in it (daemonhost.GiveUp).
func (t *Target) GiveUp(ctx context.Context, containerID string) (bool, error) {
	if t.Hub != nil && t.Hub.Connected(containerID) {
		return false, nil
	}
	return daemonhost.GiveUp(ctx, t.DB, containerID, t.now())
}

// Withdraw asks for the end of a step that was only offered: its daemon, which
// may have taken it, is told when it connects.
func (t *Target) Withdraw(ctx context.Context, containerID, key string) error {
	r, found, err := t.step(ctx, containerID, key)
	if err != nil || !found || r.State != daemonhost.Offered {
		return err
	}
	if err := t.Cancel(ctx, containerID, key); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}
