package daemonhost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// ErrEnding: the container is being ended because its step daemon stayed away;
// its steps wait for the new one.
var ErrEnding = errors.New("daemonhost: the container is being ended, as its step daemon was not connected for too long")

// begin starts a transaction on db.
func begin(ctx context.Context, db store.DBTX) (pgx.Tx, error) {
	b, ok := db.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		return nil, fmt.Errorf("daemonhost: %T begins no transaction", db)
	}
	return b.Begin(ctx)
}

// Offering runs f, which stores an offer to lease's daemon (or finds the one
// that is stored), unless the container is being ended: then it answers
// ErrEnding. It holds the container's row, which GiveUp locks: an offer is
// either stored before GiveUp looks for one, or is refused. A preparer has no
// such row and is never given up.
func Offering(ctx context.Context, db store.DBTX, lease string, f func(q *store.Queries) error) error {
	return locked(ctx, db, func(q *store.Queries) error {
		ending, err := q.ContainerGivenUp(ctx, &lease)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if ending {
			return ErrEnding
		}
		return f(q)
	})
}

func locked(ctx context.Context, db store.DBTX, f func(q *store.Queries) error) error {
	tx, err := begin(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := f(store.Open(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// stopPatience is how long after a step's end was asked for no offer of it can
// be on its way any more: a frame takes 10 s at most (conn.send).
const stopPatience = time.Minute

// Stopped says whether the end of r, which has none stored, was asked for long
// enough ago that ending its container only does what was asked.
func Stopped(r store.ReleaseDaemonStep, now time.Time) bool {
	return r.CancelRequestedAt != nil && now.Sub(*r.CancelRequestedAt) >= stopPatience
}

// GiveUp stores that lease's container is being ended for its daemon, unless
// one of its steps may run: one with no stored end that was not stopped. An
// OFFERED one counts, as its daemon may have taken it. A container given up
// already stays so.
func GiveUp(ctx context.Context, db store.DBTX, lease string, now time.Time) (bool, error) {
	given := false
	err := locked(ctx, db, func(q *store.Queries) error {
		row, err := q.LockLiveContainer(ctx, &lease)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.DaemonGivenUpAt != nil {
			given = true
			return nil
		}
		open, err := q.ListOpenDaemonSteps(ctx, lease)
		if err != nil {
			return err
		}
		for _, r := range open {
			if !Stopped(r, now) {
				return nil
			}
		}
		given = true
		return q.GiveUpContainer(ctx, store.GiveUpContainerParams{ID: row.ID, GivenUpAt: now})
	})
	return given && err == nil, err
}

// Seen is when lease's daemon was last connected to this process: now while it
// is, zero when it never was.
func (h *Hub) Seen(lease string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[lease] != nil {
		return h.now()
	}
	return h.seen[lease]
}

// left notes that a connection of lease ended.
func (h *Hub) left(lease string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen == nil {
		h.seen = map[string]time.Time{}
	}
	h.seen[lease] = h.now()
}

// Refused is why the door refused the daemon of owner last, since it was last
// admitted; "" for none.
func (h *Hub) Refused(owner string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refusals[owner]
}

// admitted notes the door's answer to owner's daemon: why it was refused, ""
// when it was not.
func (h *Hub) admitted(owner, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if why == "" {
		delete(h.refusals, owner)
		return
	}
	if h.refusals == nil {
		h.refusals = map[string]string{}
	}
	h.refusals[owner] = why
}

// offerable says whether the step, which its row held as OFFERED, may be
// offered again to the daemon that reconnected.
func (h *Hub) offerable(ctx context.Context, lease, key string) (bool, error) {
	ok := false
	err := Offering(ctx, h.DB, lease, func(q *store.Queries) error {
		r, err := q.GetDaemonStep(ctx, store.GetDaemonStepParams{LeaseID: lease, Key: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		ok = err == nil && r.State == Offered && r.CancelRequestedAt == nil
		return err
	})
	if errors.Is(err, ErrEnding) {
		return false, nil
	}
	return ok, err
}
