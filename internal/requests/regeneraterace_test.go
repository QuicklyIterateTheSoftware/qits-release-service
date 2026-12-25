package requests_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Regenerate while a fold lands (qits-5298).

// atQuery runs f once, before the named query of a call made with its ctx
// is sent.
type atQuery struct {
	name string
	once sync.Once
	f    func()
}

type tracedKey struct{}

func (a *atQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if ctx.Value(tracedKey{}) != nil && strings.HasPrefix(q.SQL, "-- name: "+a.name+" ") {
		a.once.Do(a.f)
	}
	return ctx
}

func (a *atQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// regeneratesAt asks for the tapes again and runs during right before that
// call's named query.
func (f *sameFold) regeneratesAt(query string, during func()) error {
	f.t.Helper()
	cfg := f.s.DB.Config()
	ran := false
	cfg.ConnConfig.Tracer = &atQuery{name: query, f: func() { ran = true; during() }}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(pool.Close)
	f.s.DB = pool
	_, err = f.s.Regenerate(context.WithValue(ctx, tracedKey{}, true), repo, f.v.ID, "cli-tapes", system)
	if !ran {
		f.t.Fatalf("Regenerate never came to %s", query)
	}
	return err
}

// A fold lands and is decided right before Regenerate writes: the ask holds
// at the new fold all the same. The fold either ends first or waits for the
// lock Regenerate holds; which one is read from the database, not guessed.
func TestARegenerateAskedWhileAFoldLandsIsNotLost(t *testing.T) {
	f := deferring(t)
	f.fake.PushFiles(repo, "ticket/qits-4", "src/a.go")
	probe := f.s.DB
	done := make(chan error, 1)
	err := f.regeneratesAt("RequestAutomationAgain", func() {
		go func() {
			_, err := f.s.Join(ctx, repo, f.v.ID, "ticket/qits-4", "", system)
			if err == nil {
				err = f.a.Pass(ctx)
			}
			done <- err
		}()
		for {
			select {
			case err := <-done:
				done <- err
				return
			case <-time.After(5 * time.Millisecond):
			}
			var waits bool
			if err := probe.QueryRow(ctx, `select exists (select 1 from pg_locks l join pg_stat_activity a using (pid)
				where not l.granted and a.query like '%repository_counter%' and a.pid in (select pid from pg_locks
				where relation = to_regclass('repository_counter')))`).Scan(&waits); err != nil {
				t.Error(err)
				return
			}
			if waits {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	old := *f.v.MergedSha
	if f.v = get(t, f.s, f.v.ID); f.v.State != requests.Folded || *f.v.MergedSha == old {
		t.Fatalf("the request is %s at %s", f.v.State, text(f.v.MergedSha))
	}
	f.settled()
	f.tapes(auto.Running, 1)
}

// A fold that landed before Regenerate holds the lock is the one it asks
// at; one not decided yet is answered so, and nothing is written.
func TestARegenerateReadsTheFoldUnderTheLock(t *testing.T) {
	for name, decided := range map[string]bool{"decided": true, "not decided yet": false} {
		t.Run(name, func(t *testing.T) {
			f := deferring(t)
			err := f.regeneratesAt("LockRepository", func() {
				f.joins("ticket/qits-4", nil)
				if decided {
					f.pass()
				}
			})
			if !decided {
				refusal(t, err, http.StatusConflict, "not decided yet")
				f.pass()
				f.tapes(auto.Deferred, 0)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.tapes(auto.Running, 1)
		})
	}
}

// Asked for once a request came back to an older fold, before that fold is
// decided again, the ask holds there.
func TestARegenerateAskedAsAnOlderFoldLandsAgainHolds(t *testing.T) {
	f := deferring(t)
	first := f.v
	f.joins("ticket/qits-4", nil)
	f.pass()
	if _, err := f.s.Move(ctx, repo, f.v.ID, "ticket/qits-4", "later", system); err != nil {
		t.Fatal(err)
	}
	f.v = first
	f.landed()
	f.regenerate()
	f.pass()
	f.tapes(auto.Running, 1)
}
