package daemontarget

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Which spec a preparer's container was made from (qits-5451).
//
// qits-system takes a new preparer spec at once and keeps the lease; the runner
// of each node exchanges the container later. Until then the old container's
// daemon is connected under the same lease, and a command it takes is cut off
// with it. So each spec carries a mark, the daemon names its container's, and
// release_preparer_spec holds the one put last: a command waits while the two
// differ. There is no time after which it starts anyway.

// recording is an inner target that writes its puts of the preparers' spec to
// a record (systemtarget.Target.RecordPreparer).
type recording interface {
	RecordPreparer(r target.PreparerRecord)
}

func (t *Target) keepRecord() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.Inner.(recording); ok && !t.recorded {
		r.RecordPreparer(record{t})
		t.recorded = true
	}
}

// record is the target.PreparerRecord of release_preparer_spec.
type record struct{ t *Target }

func (r record) Unaccepted(ctx context.Context) (bool, error) {
	row, found, err := r.t.specRow(ctx)
	return found && row.SpecHash == nil, err
}

// Write stores the mark, and then looks once more for a command that another
// replica just started: this one cannot know of it yet. A row counts for 30
// seconds, so that a stale one does not hold the update for ever (qits-5444).
func (r record) Write(ctx context.Context, mark, held string) error {
	q := r.t.q()
	row, err := q.WritePreparerSpec(ctx, store.WritePreparerSpecParams{Mark: mark, PutAt: r.t.now(), Held: held})
	if err != nil {
		return fmt.Errorf("the preparers' spec could not be written down, and is not put: %w", err)
	}
	if row.SpecHash != nil {
		return nil // qits-system holds it already: nothing is exchanged
	}
	started, err := q.PreparerCommandJustStarted(ctx)
	if err != nil {
		return err
	}
	if started {
		return target.ErrUpdateWaits
	}
	return nil
}

func (r record) Accept(ctx context.Context, mark, hash string, changedAt *time.Time) error {
	return r.t.q().AcceptPreparerSpec(ctx, store.AcceptPreparerSpecParams{Mark: mark, SpecHash: hash, ChangedAt: changedAt})
}

func (t *Target) specRow(ctx context.Context) (store.ReleasePreparerSpec, bool, error) {
	row, err := t.q().GetPreparerSpec(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, err
}

// onSpec says whether the container of a connected daemon is of row's spec. A
// daemon older than the mark names none: it counts when it connected after
// the put, and never before qits-system accepted the spec.
func onSpec(row store.ReleasePreparerSpec, p daemonhost.Peer) bool {
	if p.Spec != "" {
		return p.Spec == row.Mark
	}
	return row.SpecHash != nil && p.At.After(row.PutAt)
}

// speaks says whether row is about the spec of hash, the one qits-system holds.
// Another one was put by a version that writes no row.
func speaks(row store.ReleasePreparerSpec, hash string) bool {
	return row.SpecHash == nil || *row.SpecHash == hash
}

// held says whether the preparer lease's container is still to be exchanged;
// hash is the hash of the spec qits-system holds. Without a connected daemon
// it is not known, and nothing starts there: mayStart looks again.
func (t *Target) held(ctx context.Context, lease, hash string) (bool, error) {
	if t.Hub == nil || hash == "" { // nodes-control has the container: internal/releasefiles says it
		return false, nil
	}
	p, connected := t.Hub.Peer(lease)
	if !connected {
		return false, nil
	}
	row, found, err := t.specRow(ctx)
	if err != nil || !found {
		return false, err
	}
	return speaks(row, hash) && !onSpec(row, p), nil
}

// mayStart is nil when the command key, whose row is stored, may be offered to
// the container's daemon now. When the container is to be exchanged, it takes
// back offer, which was stored and is not sent. When the step was offered before,
// its daemon is asked whether it has it: the row holds up the exchange (Write).
func (t *Target) mayStart(ctx context.Context, conn *daemonhost.Conn, containerID, key string, offer *string) error {
	kind, err := t.nodeKind(ctx, containerID)
	if err != nil {
		return err
	}
	if kind == nodePreparer {
		err := t.nodeMayStart(ctx, containerID, key)
		if errors.Is(err, target.ErrReplacing) {
			return t.takeBack(ctx, conn, containerID, key, offer)
		}
		return err
	}
	if kind != "" || !t.isPreparer(containerID) {
		return nil
	}
	p, connected := t.Hub.Peer(containerID)
	if !connected {
		return notConnected(containerID, key)
	}
	row, found, err := t.specRow(ctx)
	if err != nil || !found {
		return err
	}
	if !speaks(row, t.heldHash()) {
		// The remembered hash may be from before the put: asked now, after the
		// row was read, it is not.
		cs, err := t.Preparers(ctx)
		if err != nil && !(system.IsPartial(err) && slices.ContainsFunc(cs, func(c target.Container) bool { return c.ID == containerID })) {
			return err
		}
	}
	if !speaks(row, t.heldHash()) || onSpec(row, p) {
		return nil
	}
	return t.takeBack(ctx, conn, containerID, key, offer)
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

func (t *Target) heldHash() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.specHash
}

// PreparerSpecPut names the put of the spec qits-system accepted last, and its
// time; "" when there is none.
func (t *Target) PreparerSpecPut(ctx context.Context) (string, time.Time, error) {
	row, found, err := t.specRow(ctx)
	if err != nil || !found || row.SpecHash == nil {
		return "", time.Time{}, err
	}
	return row.Mark + "@" + row.PutAt.UTC().Format(time.RFC3339Nano), row.PutAt, nil
}

// PreparersOnSpec answers each live preparer, and whether it runs that spec;
// none when qits-system holds another one.
func (t *Target) PreparersOnSpec(ctx context.Context) ([]target.PreparerOnSpec, error) {
	row, found, err := t.specRow(ctx)
	if err != nil || !found {
		return nil, err
	}
	list, err := t.Preparers(ctx)
	if err != nil {
		return nil, err
	}
	var out []target.PreparerOnSpec
	for _, c := range list {
		if c.SpecHash == "" { // of nodes-control
			continue
		}
		if !speaks(row, c.SpecHash) {
			return nil, nil
		}
		on := target.PreparerOnSpec{TargetID: c.TargetID, Running: c.State == target.Running}
		if t.Hub != nil {
			p, connected := t.Hub.Peer(c.ID)
			on.On = connected && onSpec(row, p)
		}
		out = append(out, on)
	}
	return out, nil
}
