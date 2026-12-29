package daemontarget

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The standing containers of a node of nodes-control (qits-5342, internal/releasefiles),
// its preparer and its keeper. Like an image builder each has a token of its own
// (BuilderEnv), and qits-system knows nothing of them: the spec that it holds for its own
// preparers (spec.go) says nothing about these.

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
	row, err := t.q().FindNodeContainer(ctx, containerID)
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

// nodeMayStart is mayStart for a node's preparer: not while it waits to be exchanged,
// nor in the container from before, which runs on while the next one is made (qits-5451).
func (t *Target) nodeMayStart(ctx context.Context, containerID, key string) error {
	mark, connected := t.DaemonSpec(containerID)
	if !connected {
		return notConnected(containerID, key)
	}
	row, err := t.q().FindNodeContainer(ctx, containerID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.Exchanging || row.RequestHash != mark) {
		return target.ErrReplacing
	}
	return err
}
