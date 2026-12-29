package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// schema makes a fresh schema on the package's Postgres and returns a
// database URL that uses it. Each statement in setup runs in it first.
func schema(t *testing.T, setup ...string) string {
	t.Helper()
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+name+" cascade")
		admin.Close()
	})
	if _, err := admin.Exec(ctx, "create schema "+name); err != nil {
		t.Fatal(err)
	}
	for _, s := range setup {
		if _, err := admin.Exec(ctx, "set search_path = "+name+"; "+s); err != nil {
			t.Fatal(err)
		}
	}
	return dsn + "&currentSchema=" + name
}

// otlp is a telemetry endpoint that counts what it receives per path.
type otlp struct {
	mu    sync.Mutex
	paths map[string]int
}

func (o *otlp) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	o.mu.Lock()
	o.paths[r.URL.Path]++
	o.mu.Unlock()
}

func (o *otlp) got(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.paths[path]
}

// environment sets everything run reads for a working service.
func environment(t *testing.T) (*testkit.Idp, *otlp) {
	t.Helper()
	mainDB, esDB := schema(t), schema(t) // before QITS_DOMAIN goes: pgtest may read it
	idp := testkit.NewIdp(t)
	sink := &otlp{paths: map[string]int{}}
	telemetry := httptest.NewServer(sink)
	t.Cleanup(telemetry.Close)
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     "example.test",
		"QITS_TELEMETRY_ENDPOINT":         telemetry.URL,
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     "dev-qits-release",
		"QITS_RESOURCE_IDP_CLIENT_SECRET": "secret",
		"QITS_RESOURCE_DB_URL":            mainDB,
		"QITS_RESOURCE_EVENTSTREAM_URL":   esDB,
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_EVENTSTREAM_ENABLED":        "false",
		"QITS_RELEASE_GITHOST_URL":        "http://127.0.0.1:9",
		"QITS_SYSTEM_URL":                 "http://127.0.0.1:9",
		"QITS_RELEASE_PROJECTS_URL":       "http://127.0.0.1:9",
	} {
		t.Setenv(k, v)
	}
	return idp, sink
}

// serve runs the service until the test ends and returns its address.
func serve(t *testing.T) (string, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(a, _ net.Addr) { addr <- a }) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Minute):
			t.Fatal("run did not stop")
			return nil
		}
	}
	select {
	case a := <-addr:
		return "http://" + a.String(), stop
	case err := <-done:
		cancel()
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		cancel()
		t.Fatal("run did not start")
	}
	return "", nil
}

func call(t *testing.T, method, url, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// The whole service starts from its environment, migrates both databases,
// checks callers, serves and stops cleanly, flushing its telemetry on the
// way out.
func TestRunServesAndStops(t *testing.T) {
	idp, sink := environment(t)
	url, stop := serve(t)
	for _, probe := range []string{"live", "ready", "started"} {
		if code, body := call(t, "GET", url+"/release/q/health/"+probe, ""); code != http.StatusOK {
			t.Fatalf("%s: %d %s", probe, code, body)
		}
	}
	if code, body := call(t, "GET", url+"/release/q/openapi", ""); code != http.StatusOK || !strings.Contains(body, "createReleaseRequest") {
		t.Fatalf("openapi: %d", code)
	}
	if code, _ := call(t, "GET", url+"/release/api/branch-deliveries", ""); code != http.StatusUnauthorized {
		t.Fatalf("an anonymous list: %d", code)
	}
	if code, _ := call(t, "GET", url+"/release/api/branch-deliveries", idp.Mint(t, "qits:ci-run")); code != http.StatusForbidden {
		t.Fatalf("a list with the wrong role: %d", code)
	}
	code, body := call(t, "GET", url+"/release/api/branch-deliveries?branch=ticket/qits-1", idp.Mint(t, auth.RoleSystem))
	if code != http.StatusOK || !strings.Contains(body, `"deliveries":[]`) {
		t.Fatalf("a list: %d %s", code, body)
	}
	code, body = call(t, "GET", url+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", idp.Mint(t, auth.RoleSystem))
	if code != http.StatusOK || !strings.Contains(body, `"requests":[]`) {
		t.Fatalf("the requests of a repository: %d %s", code, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if sink.got("/v1/logs") == 0 {
		t.Fatalf("no logs exported: %v", sink.paths)
	}
	if _, err := http.Get(url + "/release/q/health/live"); err == nil {
		t.Fatal("still serving after the stop")
	}
}

// Without a telemetry endpoint the service runs, exporting nothing.
func TestRunWithoutTelemetry(t *testing.T) {
	environment(t)
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "")
	url, stop := serve(t)
	if code, _ := call(t, "GET", url+"/release/q/health/live", ""); code != http.StatusOK {
		t.Fatalf("live: %d", code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// The service follows its leases on qits-system's live stream (qits-5566), and
// an open stream holds up no stop.
func TestRunFollowsTheLeases(t *testing.T) {
	environment(t)
	dialled := make(chan struct{}, 1)
	atSystem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/system/api/live" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		select {
		case dialled <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(atSystem.Close)
	t.Setenv("QITS_SYSTEM_URL", atSystem.URL)
	_, stop := serve(t)
	select {
	case <-dialled:
	case <-time.After(20 * time.Second):
		t.Error("the live stream was not asked for")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// The whole service with releases at nodes-control (qits-5342). With an empty list it asks
// nodes-control nothing. A list with a node is taken, and the next process begins with that
// node: it looks for the standing containers of the node, and reads the live stream.
func TestRunWithNodesOfNodesControl(t *testing.T) {
	idp, _ := environment(t)
	var mu sync.Mutex
	asked := map[string]int{}
	atNodes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/nodes/api/containers/") {
			path = "/nodes/api/containers/"
		}
		mu.Lock()
		asked[r.Method+" "+path]++
		mu.Unlock()
		if path != "/nodes/api/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"id":"0a1b2c3d-0000-4000-8000-000000000001","target":"laptop","joinedAt":"2026-12-29T12:00:00Z"}]`)
	}))
	t.Cleanup(atNodes.Close)
	t.Setenv("QITS_RELEASE_NODES_URL", atNodes.URL)
	calls := func(what string) int {
		mu.Lock()
		defer mu.Unlock()
		return asked[what]
	}
	put := func(url, body string) {
		t.Helper()
		req, _ := http.NewRequest("PUT", url+"/release/api/placement-nodes", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+idp.Mint(t, "qits:admin"))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if raw, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", body, res.StatusCode, raw)
		}
	}

	url, stop := serve(t)
	time.Sleep(time.Second) // each loop looks once at the start
	mu.Lock()
	if len(asked) != 0 {
		t.Errorf("with an empty list nodes-control was asked %v", asked)
	}
	mu.Unlock()
	put(url, `{"nodes": ["laptop"]}`)
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	url, stop = serve(t)
	for _, what := range []string{"GET /nodes/api/containers/", "GET /nodes/api/live"} {
		for deadline := time.Now().Add(20 * time.Second); calls(what) == 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("never asked: %s", what)
			}
		}
	}
	put(url, `{"nodes": []}`)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// A migration's phases are logged as it raises them, and its failure names the
// statement Postgres was in, also one a function ran (qrels-rr-245).
func TestAFailedMigrationNamesItsStatement(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(strings.Replace(schema(t), "currentSchema", "search_path", 1))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	cfg.ConnConfig.OnNotice = logPhases(log)
	pool, err := db.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	err = migrate(t.Context(), log, "qits_release", pool, fstest.MapFS{"V0001__slow.sql": {Data: []byte(`
set local statement_timeout = '200ms';
do $$ begin raise notice 'the slow phase'; end $$;
do $$ begin perform pg_sleep(20); end $$;`)}})
	if err == nil {
		t.Fatal("the slow migration passed")
	}
	for _, want := range []string{`msg="migration phase" phase="the slow phase"`, `msg="migration failed"`, "pg_sleep(20)"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("no %s in\n%s", want, out.String())
		}
	}
}

// Each thing run needs and cannot have stops it at start with an error
// that names it. There is no setting that lets it start without them.
func TestRunRefusesToStart(t *testing.T) {
	cases := []struct {
		name  string
		unset string
		set   func(t *testing.T) map[string]string
		want  string
	}{
		{name: "no database", unset: "QITS_RESOURCE_DB_URL", want: "QITS_RESOURCE_DB_URL"},
		{name: "no eventstream database", unset: "QITS_RESOURCE_EVENTSTREAM_URL", want: "QITS_RESOURCE_EVENTSTREAM_URL"},
		{name: "no idp client", unset: "QITS_RESOURCE_IDP_CLIENT_ID", want: "QITS_RESOURCE_IDP_CLIENT_ID"},
		{name: "no idp secret", unset: "QITS_RESOURCE_IDP_CLIENT_SECRET", want: "QITS_RESOURCE_IDP_CLIENT_SECRET"},
		{name: "no idp address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_IDP_URL": "", "QITS_DOMAIN": ""}
		}, want: auth.ErrNotConfigured.Error()},
		{name: "no domain", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_DOMAIN": ""}
		}, want: "QITS_DOMAIN"},
		{name: "a Go module prefix of a public host", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_GO_MODULE_PREFIX": "github.com"}
		}, want: "QITS_GO_MODULE_PREFIX"},
		{name: "a qits-system address that is no origin", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_SYSTEM_URL": "https://system.example.test/path"}
		}, want: "qits-system's address"},
		{name: "a database address that is no address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": "postgres://%zz"}
		}, want: "does not parse"},
		{name: "an eventstream database address that is no address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": "postgres://%zz"}
		}, want: "does not parse"},
		{name: "a bad retry deadline", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RELEASE_DB_RETRY_DEADLINE": "soon"}
		}, want: "QITS_RELEASE_DB_RETRY_DEADLINE"},
		{name: "no githost address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RELEASE_GITHOST_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_RELEASE_GITHOST_URL"},
		{name: "a database that will not migrate", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table schema_migrations (x int)")}
		}, want: "read history"},
		{name: "no qits-events address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_EVENTSTREAM_ENABLED": "", "QITS_EVENTS_URL": "", "QITS_DOMAIN": ""}
		}, want: "no qits-events address"},
		{name: "an eventstream database that is not there", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": otherDatabase(t, pgtest.DSN(t), "no_such_db")}
		}, want: "no_such_db"},
		{name: "an eventstream database that will not migrate", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": schema(t, "create table outbox_event (x int)")}
		}, want: "outbox_event"},
		{name: "an address that cannot be listened on", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_HTTP_ADDR": "127.0.0.1:not-a-port"}
		}, want: "not-a-port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			environment(t)
			if c.unset != "" {
				t.Setenv(c.unset, "")
			}
			if c.set != nil {
				for k, v := range c.set(t) {
					t.Setenv(k, v)
				}
			}
			var called atomic.Bool
			err := run(context.Background(), func(_, _ net.Addr) { called.Store(true) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if called.Load() {
				t.Fatal("it listened")
			}
		})
	}
}

// A start failure is exit code 1; a clean stop on SIGTERM is 0.
func TestStartExitCodes(t *testing.T) {
	environment(t)
	t.Setenv("QITS_RESOURCE_DB_URL", "")
	if code := start(nil); code != 1 {
		t.Fatalf("a refused start: %d", code)
	}
	environment(t)
	listening := make(chan string, 1)
	done := make(chan int, 1)
	go func() { done <- start(func(plain, _ net.Addr) { listening <- plain.String() }) }()
	var addr string
	select {
	case addr = <-listening:
	case code := <-done:
		t.Fatalf("stopped early: %d", code)
	case <-time.After(time.Minute):
		t.Fatal("never served")
	}
	res, err := http.Get("http://" + addr + "/release/q/health/live")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the health path answered %d, want 200", res.StatusCode)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("stop: %d", code)
		}
	case <-time.After(time.Minute):
		t.Fatal("SIGTERM did not stop it")
	}
}

// The binary's one command runs the lockfile origin check, and only when
// it is named.
func TestTheOriginsCommand(t *testing.T) {
	fold := t.TempDir() + "/fold"
	if err := os.MkdirAll(fold, 0o755); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_DOMAIN": "example.org"}
	getenv := func(k string) string { return vars[k] }
	if _, ok := command(nil, getenv); ok {
		t.Fatal("no command named")
	}
	if _, ok := command([]string{"serve"}, getenv); ok {
		t.Fatal("another word is no command")
	}
	if code, ok := command([]string{"check-lockfile-origins"}, getenv); !ok || code != 0 {
		t.Fatalf("an empty worktree: %d %v", code, ok)
	}
	if code, ok := command([]string{"check-lockfile-origins", "/etc"}, getenv); !ok || code != 2 {
		t.Fatalf("an argument: %d %v", code, ok)
	}
	// Every builtin the plan runs in a container is a command of the binary.
	for _, b := range []string{dsl.BuiltinLockfileOrigins, dsl.BuiltinConsistency, dsl.BuiltinPactParity, dsl.BuiltinReports} {
		name, ok := dsl.ToolCommand(b)
		if _, has := tools[name]; !ok || !has {
			t.Fatalf("%s: the binary has no command %q", b, name)
		}
	}
	// The deployed pacts' script asks for this answer (deployed-pacts.sh).
	if code, ok := command([]string{"fetch-deployed-pacts", "probe"}, getenv); !ok || code != 2 {
		t.Fatalf("fetch-deployed-pacts: %d %v", code, ok)
	}
	// The automations' commit and push run as commands too (qits-3378).
	for _, name := range []string{"automation-publish", "automation-stage"} {
		if code, ok := command([]string{name}, getenv); !ok || code != 2 {
			t.Fatalf("%s with no worktree: %d %v", name, code, ok)
		}
	}
	if code, ok := command([]string{"check-application-consistency"}, getenv); !ok || code != 2 {
		t.Fatalf("no repository named: %d %v", code, ok)
	}
}

// otherDatabase is dsn naming the database name instead. It swaps the URL's
// path rather than a "/postgres" substring, so it holds whatever database
// pgtest hands out.
func otherDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}
