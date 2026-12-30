package daemontarget

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The standing containers of a node of nodes-control (qits-5342, internal/releasefiles),
// its preparer and its keeper. Like an image builder each has a token of its own
// (BuilderEnv).

const nodePreparer = "PREPARER"

// DaemonSpec is the mark that the daemon of a container names (daemonproto.EnvPreparerSpec),
// and whether one is connected to this process.
func (t *Target) DaemonSpec(containerID string) (mark string, connected bool) {
	if t.Hub == nil {
		return "", false
	}
	p, connected := t.Hub.Peer(containerID)
	return p.Spec, connected
}

// nodeKind is the kind of a standing container of a node, "" for any other container. It
// is remembered: the row is there before the container, and its kind never changes.
func (t *Target) nodeKind(ctx context.Context, containerID string) (string, error) {
	t.mu.Lock()
	kind, known := t.nodeKinds[containerID]
	t.mu.Unlock()
	if known {
		return kind, nil
	}
	row, err := t.q().FindNodeStanding(ctx, containerID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.nodeKinds == nil {
		t.nodeKinds = map[string]string{}
	}
	t.nodeKinds[containerID] = row.Kind
	return row.Kind, nil
}

// mayStart is nil when the command key, whose row is stored, may be offered to
// the container's daemon now. When the container is to be exchanged, it takes
// back offer, which was stored and is not sent.
func (t *Target) mayStart(ctx context.Context, conn *daemonhost.Conn, containerID, key string, offer *string) error {
	kind, err := t.nodeKind(ctx, containerID)
	if err != nil || kind != nodePreparer {
		return err
	}
	if err = t.nodeMayStart(ctx, containerID, key); errors.Is(err, target.ErrReplacing) {
		return t.takeBack(ctx, conn, containerID, key, offer)
	}
	return err
}

// takeBack answers that a command waits for the exchange of its preparer. Its offer,
// when it was stored just now, was not sent.
func (t *Target) takeBack(ctx context.Context, conn *daemonhost.Conn, containerID, key string, offer *string) error {
	if offer != nil {
		if err := t.q().DeleteUnsentDaemonStep(ctx, store.DeleteUnsentDaemonStepParams{LeaseID: containerID, Key: key, Offer: *offer}); err != nil {
			return err
		}
		go t.Hub.Settle(context.WithoutCancel(ctx), conn, key, *offer)
	}
	return target.ErrReplacing
}

// nodeMayStart is mayStart for a node's preparer: not while it waits to be exchanged,
// nor in the container from before, which runs on while the next one is made (qits-5451).
func (t *Target) nodeMayStart(ctx context.Context, containerID, key string) error {
	mark, connected := t.DaemonSpec(containerID)
	if !connected {
		return notConnected(containerID, key)
	}
	row, err := t.q().FindNodeStanding(ctx, containerID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.Exchanging || row.RequestHash != mark) {
		return target.ErrReplacing
	}
	return err
}
