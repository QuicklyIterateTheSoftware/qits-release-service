package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// cancelledPool is a database whose every call is cancelled beneath its
// caller. hangUp runs first.
func cancelledPool(t *testing.T, hangUp func()) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error { hangUp(); return context.Canceled }
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

// serveHangingUp sends one request to h and returns the answer and the log.
// The database call beneath is cancelled; the caller has left by then when
// leaves is set, else it waits.
func serveHangingUp(t *testing.T, leaves bool, method, path, bearer, body string, build func(*db.Pool, *slog.Logger) http.Handler) (*httptest.ResponseRecorder, string) {
	t.Helper()
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	hangUp := leave
	if !leaves {
		hangUp = func() {}
	}
	var logs bytes.Buffer
	h := build(cancelledPool(t, hangUp), slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if leaves != (ctx.Err() != nil) {
		t.Fatalf("%s %s never reached the database: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec, logs.String()
}

// A request its own caller cancelled is no ERROR; a call beneath that is
// cancelled while the caller waits is one (qits-4800).
func TestOnlyACallerWhoLeftIsNoError(t *testing.T) {
	idp := testkit.NewIdp(t)
	admin := idp.Mint(t, "qits:admin")
	build := func(pool *db.Pool, log *slog.Logger) http.Handler {
		return server.New(&app.Deps{DB: pool, Auth: idp.Validator(), Log: log, Requests: &requests.Service{DB: pool, Log: log}},
			&health.Registry{}, api.Tables...)
	}
	for _, c := range []struct{ method, path, bearer, body, msg string }{
		{"GET", base, admin, "", "a release request API failed"},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			for _, leaves := range []bool{true, false} {
				want, never := "level=ERROR msg=\""+c.msg, "level=DEBUG msg=\""+c.msg
				if leaves {
					want, never = never, "level=ERROR"
				}
				rec, logs := serveHangingUp(t, leaves, c.method, c.path, c.bearer, c.body, build)
				if rec.Code != http.StatusInternalServerError || !strings.Contains(logs, want) || strings.Contains(logs, never) {
					t.Errorf("caller leaves=%t: %d, want 500 and %q, never %q: %s", leaves, rec.Code, want, never, logs)
				}
			}
		})
	}
}
