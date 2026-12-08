// Package pglock keeps one driver at a time for a piece of work, across
// processes and replicas, with Postgres session advisory locks. A key is
// bound to the schema, so two schemas of one database never share a lock.
//
// The locks of one pool live on one connection, held only while a lock is
// held, so they cost at most one connection. A lock is never waited for:
// work whose lock is taken is left to its holder.
package pglock

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

// Locker holds the advisory locks of one pool.
type Locker struct {
	pool *db.Pool
	mu   sync.Mutex
	conn *pgxpool.Conn
	held map[string]bool
}

var (
	lockersMu sync.Mutex
	lockers   = map[*db.Pool]*Locker{}
)

// New is a Locker of its own on pool. Use For: a second Locker of one pool
// does not see the first one's holders in this process.
func New(pool *db.Pool) *Locker { return &Locker{pool: pool, held: map[string]bool{}} }

// For is the one Locker of pool: every service sharing a pool shares it, so
// a lock is also refused to the same process.
func For(pool *db.Pool) *Locker {
	lockersMu.Lock()
	defer lockersMu.Unlock()
	l, ok := lockers[pool]
	if !ok {
		l = New(pool)
		lockers[pool] = l
	}
	return l
}

// Try takes key's lock if no one holds it. ok false: another holder has it
// (this process or another). The returned release gives it back; call it
// exactly once.
func (l *Locker) Try(ctx context.Context, key string) (release func(), ok bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[key] {
		return nil, false, nil
	}
	if l.conn == nil {
		if l.conn, err = l.pool.Acquire(ctx); err != nil {
			l.conn = nil
			return nil, false, err
		}
	}
	if err := l.conn.QueryRow(ctx, "select pg_try_advisory_lock(hashtextextended(current_schema() || ':' || $1, 0))", key).Scan(&ok); err != nil {
		l.drop()
		return nil, false, err
	}
	if !ok {
		l.idle()
		return nil, false, nil
	}
	l.held[key] = true
	return func() { l.release(key) }, true, nil
}

func (l *Locker) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held[key] {
		return
	}
	delete(l.held, key)
	if _, err := l.conn.Exec(context.Background(), "select pg_advisory_unlock(hashtextextended(current_schema() || ':' || $1, 0))", key); err != nil {
		// A lock that cannot be given back goes with its connection.
		l.drop()
		return
	}
	l.idle()
}

// idle gives the connection back to the pool when no lock is held on it.
func (l *Locker) idle() {
	if len(l.held) == 0 && l.conn != nil {
		l.conn.Release()
		l.conn = nil
	}
}

// drop closes the connection, which gives back every lock held on it; the
// holders still running are guarded by the conditional writes.
func (l *Locker) drop() {
	_ = l.conn.Conn().Close(context.Background())
	l.conn.Release()
	l.conn = nil
	clear(l.held)
}
