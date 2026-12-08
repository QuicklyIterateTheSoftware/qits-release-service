package pglock_test

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"

	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
)

var ctx = context.Background()

func TestMain(m *testing.M) { os.Exit(pgtest.Run(m)) }

// One holder at a time, in this process and in another (a second pool is
// a second replica); the connection goes back once nothing is held.
func TestOneHolderAtATime(t *testing.T) {
	pool := testdb.Database(t)
	l := pglock.For(pool)
	if pglock.For(pool) != l {
		t.Fatal("one locker per pool")
	}
	release, ok, err := l.Try(ctx, "a")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, _ := l.Try(ctx, "a"); ok {
		t.Fatal("taken twice in one process")
	}
	second, err := db.Open(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	other := pglock.New(second)
	if _, ok, err := other.Try(ctx, "a"); ok || err != nil {
		t.Fatal("taken by another replica", err)
	}
	b, ok, _ := l.Try(ctx, "b")
	if !ok {
		t.Fatal("another key")
	}
	release()
	b()
	b()
	if pool.Stat().AcquiredConns() != 0 {
		t.Fatal("the connection stays out with nothing held")
	}
	again, ok, err := other.Try(ctx, "a")
	if !ok || err != nil {
		t.Fatal("not given back", err)
	}
	again()
}

// Many goroutines racing for one key: exactly one runs at a time.
func TestRacing(t *testing.T) {
	l := pglock.For(testdb.Database(t))
	var inside, most atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				release, ok, err := l.Try(ctx, "k")
				if err != nil {
					t.Error(err)
					return
				}
				if !ok {
					continue
				}
				if n := inside.Add(1); n > most.Load() {
					most.Store(n)
				}
				inside.Add(-1)
				release()
			}
		}()
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Fatal("two holders at once:", most.Load())
	}
}

// A pool that cannot give a connection, and a lock whose connection broke.
func TestErrors(t *testing.T) {
	pool := testdb.Database(t)
	l := pglock.New(pool)
	release, ok, err := l.Try(ctx, "a")
	if !ok || err != nil {
		t.Fatal(err)
	}
	pglock.Break(l)
	release()
	if _, ok, err := l.Try(ctx, "a"); !ok || err != nil {
		t.Fatal("a broken connection gave the lock back", err)
	}
	pglock.Break(l)
	if _, _, err := l.Try(ctx, "c"); err == nil {
		t.Fatal("a query on a broken connection")
	}
	pool.Patience, pool.Pause = time.Millisecond, time.Millisecond
	pool.Close()
	if _, _, err := pglock.New(pool).Try(ctx, "x"); err == nil {
		t.Fatal("a closed pool")
	}
}
