package daemontarget_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const tools = "registry.qits.example.test/qits/build-images/release-tools@sha256:" +
	"0000000000000000000000000000000000000000000000000000000000000000"

// tokens is qits-idp's tokens API: each token is a JWT of its own subject
// and no role, so the door's guard admits it.
type tokens struct {
	t       *testing.T
	idp     *testkit.Idp
	mu      sync.Mutex
	n       int
	live    map[string]idptokens.Live
	minted  map[string]string // token id → owner ref
	deleted []string
}

func (f *tokens) Commission(_ context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if kind != daemontarget.Kind || claims != nil || gitRefs == nil || len(gitRefs) != 0 || expiresIn != 0 {
		f.t.Errorf("a commission of %s %v %v %v", kind, claims, gitRefs, expiresIn)
	}
	f.n++
	id, sub := fmt.Sprintf("tok-%d", f.n), fmt.Sprintf("daemon-%d", f.n)
	f.live[id] = idptokens.Live{TokenID: id, ContextKind: kind, ContextID: contextID, CreatedAt: time.Now()}
	f.minted[id] = contextID
	return idptokens.Issued{TokenID: id, Subject: sub, Token: f.idp.MintWith(f.t, map[string]any{"sub": sub})}, nil
}

func (f *tokens) Delete(_ context.Context, id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
	f.deleted = append(f.deleted, id)
	return true
}

func (f *tokens) List(context.Context) ([]idptokens.Live, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]idptokens.Live{}, mapsValues(f.live)...), true
}

func mapsValues(m map[string]idptokens.Live) []idptokens.Live {
	var out []idptokens.Live
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func (f *tokens) mints() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// inner is the fake target with the preparers' env of systemtarget.
type inner struct {
	*targettest.Fake
	mu  sync.Mutex
	env map[string]string
}

func (i *inner) SetPreparerEnv(env map[string]string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	merged := map[string]string{}
	maps.Copy(merged, i.env)
	maps.Copy(merged, env)
	i.env = merged
	i.Fake.PreparerEnv = merged
}

type env struct {
	t      *testing.T
	pool   *db.Pool
	idp    *testkit.Idp
	tokens *tokens
	fake   *targettest.Fake
	inner  *inner
	hub    *daemonhost.Hub
	dt     *daemontarget.Target
	url    string
	// mirror is where a real step daemon reads what the node mirror does.
	mirror string
	// asked says whether the daemon holds a step of which it is asked for one
	// byte of the log (daemonhost settleRefused), and whether it answers; nil:
	// it holds none. Set before the daemon dials.
	asked func(key string) (held, answer bool)
}

func setup(t *testing.T) *env {
	t.Helper()
	pool := testkit.Database(t)
	idp := testkit.NewIdp(t)
	vol := t.TempDir()
	f := &targettest.Fake{Volume: func(key string) string { return filepath.Join(vol, key) },
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, Tmp: t.TempDir()}
	t.Cleanup(f.Stop)
	in := &inner{Fake: f}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := &daemonhost.Hub{DB: pool, Preparers: f.Preparers, Log: log, Lifetime: t.Context()}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, idp.Validator().Middleware()(hub))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tk := &tokens{t: t, idp: idp, live: map[string]idptokens.Live{}, minted: map[string]string{}}
	e := &env{t: t, pool: pool, idp: idp, tokens: tk, fake: f, inner: in, hub: hub, mirror: t.TempDir(),
		url: "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path}
	e.dt = &daemontarget.Target{Inner: in, Hub: hub, DB: pool, Tokens: tk, Logger: log,
		ToolsImage: "qits/build-images/release-tools:latest", URL: e.url, OfferWait: 2 * time.Second}
	return e
}

func (e *env) start(owner string) target.Container {
	e.t.Helper()
	c, err := e.dt.Start(e.t.Context(), target.Spec{OwnerRef: owner, WorkKey: "rel-" + owner, Image: tools,
		Env: map[string]string{"REG": "r"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) token(owner string) store.ReleaseDaemonToken {
	e.t.Helper()
	r, err := store.Open(e.pool).GetDaemonToken(e.t.Context(), owner)
	if err != nil {
		e.t.Fatal(owner, err)
	}
	return r
}

// daemon is a step daemon as the wire sees it.
type daemon struct {
	t      *testing.T
	c      *websocket.Conn
	frames chan any
	closed chan error
}

func (e *env) dial(bearer string, hello daemonproto.Hello) (*daemon, *http.Response, error) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, e.url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + bearer}}})
	if err != nil {
		return nil, resp, err
	}
	c.SetReadLimit(16 << 20)
	d := &daemon{t: e.t, c: c, frames: make(chan any, 64), closed: make(chan error, 1)}
	go func() {
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				d.closed <- err
				close(d.frames)
				return
			}
			f, err := daemonproto.Decode(b)
			if err != nil {
				continue
			}
			if r, ok := f.(*daemonproto.ReadLog); ok && r.Max == 1 {
				held, answer := false, true
				if e.asked != nil {
					held, answer = e.asked(r.Key)
				}
				if answer {
					b, _ := daemonproto.Encode(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: r.RequestID, Key: r.Key, Missing: !held})
					_ = c.Write(context.Background(), websocket.MessageText, b)
				}
				continue
			}
			d.frames <- f
		}
	}()
	e.t.Cleanup(func() { _ = c.CloseNow() })
	hello.Type = daemonproto.TypeHello
	if hello.Steps == nil {
		hello.Steps = []daemonproto.Step{}
	}
	d.send(hello)
	return d, resp, nil
}

// connect dials as the container's daemon and waits for the Hello's Ack.
func (e *env) connect(c target.Container, owner string, steps ...daemonproto.Step) *daemon {
	e.t.Helper()
	d, _, err := e.dial(e.token(owner).Token, daemonproto.Hello{LeaseID: c.ID, Steps: steps})
	if err != nil {
		e.t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		e.t.Fatalf("no hello ack: %+v", a)
	}
	e.registered(d, c.ID)
	return d
}

// registered waits until the hub holds d's connection for lease.
func (e *env) registered(d *daemon, lease string) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !e.hub.Connected(lease) {
		if time.Now().After(deadline) {
			e.t.Fatal("the connection is never registered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (d *daemon) send(v any) {
	d.t.Helper()
	b, _ := daemonproto.Encode(v)
	if err := d.c.Write(d.t.Context(), websocket.MessageText, b); err != nil {
		d.t.Fatal(err)
	}
}

func (d *daemon) next() any {
	d.t.Helper()
	select {
	case f, ok := <-d.frames:
		if !ok {
			d.t.Fatalf("the door closed the connection: %v", <-d.closed)
		}
		return f
	case <-time.After(5 * time.Second):
		d.t.Fatal("no frame")
	}
	return nil
}

// quiet says no frame comes for a while.
func (d *daemon) quiet() {
	d.t.Helper()
	select {
	case f := <-d.frames:
		d.t.Fatalf("a frame: %#v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

func (d *daemon) run() *daemonproto.Run {
	d.t.Helper()
	r, ok := d.next().(*daemonproto.Run)
	if !ok {
		d.t.Fatal("no run")
	}
	return r
}

func (d *daemon) ack(of, key string) {
	d.t.Helper()
	f := d.next()
	a, ok := f.(*daemonproto.Ack)
	if !ok || a.Of != of || len(a.Keys) != 1 || a.Keys[0] != key {
		d.t.Fatalf("no ack of %s %s: %#v", of, key, f)
	}
}

type ran struct {
	s   target.ExecState
	err error
}

// runAsync runs e in the background.
func (e *env) runAsync(cid string, x target.Exec) chan ran {
	ch := make(chan ran, 1)
	go func() {
		s, err := e.dt.Run(context.Background(), cid, x)
		ch <- ran{s, err}
	}()
	return ch
}

func (e *env) rows(lease string) []store.ReleaseDaemonStep {
	e.t.Helper()
	r, err := store.Open(e.pool).ListDaemonSteps(e.t.Context(), lease)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) waitRow(lease, key, state string) store.ReleaseDaemonStep {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, r := range e.rows(lease) {
			if r.Key == key && r.State == state {
				return r
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s/%s never %s: %+v", lease, key, state, e.rows(lease))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The daemon is the only way a step runs (qits-5338): a container of
// another image is never asked for, a step in a container whose daemon is
// not connected waits for it, and a step with no row of the daemon's is
// none.
func TestNoStepRunsWithoutTheDaemon(t *testing.T) {
	e := setup(t)
	_, err := e.dt.Start(t.Context(), target.Spec{OwnerRef: "b", WorkKey: "rel-b", Image: "registry.qits.example.test/qits/build-images/maven:latest"})
	if err == nil || !strings.Contains(err.Error(), "not the tools image") || len(e.fake.Specs()) != 0 || e.tokens.mints() != 0 {
		t.Fatal(err, e.fake.Specs(), e.tokens.mints())
	}
	c := e.start("a")
	_, err = e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	if !errors.Is(err, target.ErrNotReady) || !strings.Contains(err.Error(), "the step daemon of "+c.ID+" is not connected; step-1-1 waits for it") {
		t.Fatal(err)
	}
	if len(e.fake.Ran()) != 0 || len(e.rows(c.ID)) != 0 {
		t.Fatal(e.fake.Ran(), e.rows(c.ID))
	}
	if _, err := e.dt.State(t.Context(), c.ID, "step-1-1"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.dt.Log(t.Context(), c.ID, "step-1-1", ""); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	// Without a hub at all, the same.
	e.dt.Hub = nil
	if _, err := e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-1-1", Script: "true"}); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
}

// failing is an idp that mints nothing.
type failing struct{ *tokens }

func (failing) Commission(context.Context, string, string, map[string]string, []string, time.Duration) (idptokens.Issued, error) {
	return idptokens.Issued{}, errors.New("qits-idp is down")
}

// No preparer is asked for without the daemon in its spec: while the
// preparers' token cannot be had, the preparers wait (target.ErrNotReady),
// and the spec is put once the token is there.
func TestThePreparersWaitForTheirToken(t *testing.T) {
	e := setup(t)
	now := time.Now()
	e.dt.Now = func() time.Time { return now }
	e.dt.Tokens = failing{e.tokens}
	if _, err := e.dt.Preparer(t.Context(), "target-1"); !errors.Is(err, target.ErrNotReady) || !strings.Contains(err.Error(), "qits-idp is down") {
		t.Fatal(err)
	}
	if _, err := e.dt.Preparers(t.Context()); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	if err := e.dt.SyncPreparer(t.Context(), false); err != nil && !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	if list, _ := e.fake.Preparers(t.Context()); len(list) != 0 || e.inner.env != nil {
		t.Fatal(list, e.inner.env)
	}
	e.dt.Tokens = e.tokens
	now = now.Add(31 * time.Second)
	c, err := e.dt.Preparer(t.Context(), "target-1")
	if err != nil || c.ID == "" || e.inner.env["QITS_RELEASE_STEP"] != daemontarget.StepCommand {
		t.Fatal(c, err, e.inner.env)
	}
}

// A container of the tools image, by any registry and digest, and the
// preparers carry the daemon, exec'd as their first process; one token per
// owner ref, reused; another image is not started.
func TestTheDaemonIsInTheSpec(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	again := e.start("a")
	if again.ID != c.ID || e.tokens.mints() != 1 {
		t.Fatal(again.ID, c.ID, e.tokens.mints())
	}
	spec := e.fake.Specs()[0]
	tok := e.token("a")
	if spec.Env["REG"] != "r" || spec.Env["QITS_RELEASE_STEP"] != "exec /usr/local/bin/qits-release-service step-daemon" ||
		spec.Env[daemonproto.EnvURL] != e.url || spec.Env[daemonproto.EnvToken] != tok.Token || tok.LeaseID == nil || *tok.LeaseID != c.ID {
		t.Fatalf("%v %+v", spec.Env, tok)
	}
	if _, err := e.dt.Start(t.Context(), target.Spec{OwnerRef: "b", WorkKey: "rel-b", Image: "registry.qits.example.test/qits/build-images/maven:latest"}); err == nil ||
		len(e.fake.Specs()) != 1 || e.tokens.mints() != 1 {
		t.Fatalf("another image: %v %d", err, e.tokens.mints())
	}
	for range 2 {
		if _, err := e.dt.Preparer(t.Context(), "target-1"); err != nil {
			t.Fatal(err)
		}
	}
	p := e.token(daemonhost.PreparerOwnerRef)
	if e.inner.env[daemonproto.EnvToken] != p.Token || e.inner.env["QITS_RELEASE_STEP"] == "" || e.tokens.mints() != 2 {
		t.Fatalf("%v %d", e.inner.env, e.tokens.mints())
	}
	// A restart reuses the preparers' token.
	fresh := &daemontarget.Target{Inner: &inner{Fake: e.fake}, Hub: e.hub, DB: e.pool, Tokens: e.tokens,
		ToolsImage: e.dt.ToolsImage, URL: e.url}
	if _, err := fresh.Preparers(t.Context()); err != nil || e.tokens.mints() != 2 {
		t.Fatal(err, e.tokens.mints())
	}
}

// A step through the daemon: offered, started, read, ended; asked again
// it is answered from its row and never offered again.
func TestAStepRunsThroughTheDaemon(t *testing.T) {
	e := setup(t)
	var endsMu sync.Mutex
	var ends []string
	e.hub.OnEnded = func(lease, key string) {
		endsMu.Lock()
		defer endsMu.Unlock()
		ends = append(ends, lease+"/"+key)
	}
	c := e.start("a")
	d := e.connect(c, "a")
	x := target.Exec{ID: "step-1-1", Script: "echo hi", Env: map[string]string{"A": "b"}, Workdir: "/work/rel-a", WorkKey: "rel-a", SecretFiles: true}
	ch := e.runAsync(c.ID, x)
	r := d.run()
	if r.Key != x.ID || r.Script != "echo hi" || r.Env["A"] != "b" || r.Workdir != "/work/rel-a" || r.WorkKey != "" || !r.SecretFiles {
		t.Fatalf("%+v", r)
	}
	now := time.Now()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: x.ID, StartedAt: now})
	d.ack(daemonproto.TypeStarted, x.ID)
	got := <-ch
	if got.err != nil || got.s.State != target.ExecRunning || got.s.StartedAt == nil {
		t.Fatal(got)
	}
	if s, err := e.dt.State(t.Context(), c.ID, x.ID); err != nil || s.State != target.ExecRunning {
		t.Fatal(s, err)
	}
	if s, err := e.dt.Run(t.Context(), c.ID, x); err != nil || s.State != target.ExecRunning {
		t.Fatal(s, err)
	}
	d.quiet()
	if len(e.fake.Ran()) != 0 {
		t.Fatal("the inner target ran it", e.fake.Ran())
	}

	// The log, by byte offsets.
	type page struct {
		p   target.LogPage
		err error
	}
	read := func(after string) chan page {
		out := make(chan page, 1)
		go func() {
			p, err := e.dt.Log(context.Background(), c.ID, x.ID, after)
			out <- page{p, err}
		}()
		return out
	}
	lc := read("")
	rl, ok := d.next().(*daemonproto.ReadLog)
	if !ok || rl.Key != x.ID || rl.Offset != 0 {
		t.Fatalf("%+v", rl)
	}
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Offset: 0, Text: "hi ***\n",
		Next: 3, Size: daemonproto.PageBytes + 10})
	if p := <-lc; p.err != nil || p.p.Text != "hi ***\n" || p.p.Next != "3" || p.p.End != "3" {
		t.Fatal(p)
	}
	lc = read("3")
	rl = d.next().(*daemonproto.ReadLog)
	if rl.Offset != 3 {
		t.Fatal(rl.Offset)
	}
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Offset: 3, Text: "***\n", Next: 20, Size: 20})
	if p := <-lc; p.err != nil || p.p.Next != "" || p.p.End != "20" {
		t.Fatal(p)
	}
	// The daemon holds the log's end back (qits-5628): no next page, so a reader
	// that takes page after page ends here.
	lc = read("20")
	rl = d.next().(*daemonproto.ReadLog)
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Offset: 20, Next: 20, Size: 25})
	if p := <-lc; p.err != nil || p.p.Text != "" || p.p.Next != "" || p.p.End != "20" {
		t.Fatal(p)
	}
	if _, err := e.dt.Log(t.Context(), c.ID, x.ID, "x"); !errors.Is(err, target.ErrBadCursor) {
		t.Fatal(err)
	}
	lc = read("0")
	rl = d.next().(*daemonproto.ReadLog)
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Missing: true})
	if p := <-lc; !errors.Is(p.err, target.ErrNotFound) {
		t.Fatal(p)
	}
	lc = read("0")
	rl = d.next().(*daemonproto.ReadLog)
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Error: "the disk is gone"})
	if p := <-lc; p.err == nil || errors.Is(p.err, target.ErrNotFound) || errors.Is(p.err, target.ErrLogWithheld) {
		t.Fatal(p)
	}
	// A daemon that restarted withholds the log of a step started with a
	// secret, for good: target.ErrLogWithheld (qits-4763).
	lc = read("0")
	rl = d.next().(*daemonproto.ReadLog)
	d.send(daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: rl.RequestID, Key: x.ID, Error: daemonproto.Withheld})
	if p := <-lc; !errors.Is(p.err, target.ErrLogWithheld) || errors.Is(p.err, target.ErrNotFound) {
		t.Fatal(p)
	}

	code := 3
	d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: x.ID, State: daemonproto.StateExited, ExitCode: &code, EndedAt: &now}})
	d.ack(daemonproto.TypeExited, x.ID)
	// Sticky: the same frame again changes nothing.
	other := 9
	d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: x.ID, State: daemonproto.StateExited, ExitCode: &other}})
	d.ack(daemonproto.TypeExited, x.ID)
	s, err := e.dt.State(t.Context(), c.ID, x.ID)
	if err != nil || s.State != target.ExecExited || s.ExitCode == nil || *s.ExitCode != 3 {
		t.Fatal(s, err)
	}
	// The end wakes the checkout once (Hub.OnEnded).
	endsMu.Lock()
	if len(ends) != 1 || ends[0] != c.ID+"/"+x.ID {
		t.Fatal(ends)
	}
	endsMu.Unlock()
	if s, err := e.dt.Run(t.Context(), c.ID, x); err != nil || s.State != target.ExecExited {
		t.Fatal(s, err)
	}
	d.quiet()
}

// The samples a daemon sends are stored by the half minute, and the rest when
// its connection ends.
func TestTheUsageADaemonSendsIsStored(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
		values ('rq', 'r', 'p', 'a', 1, 'a-rr-1', 'f', 'main', 'FOLDED', now(), now())`)
	exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
		values ('rq', 'a', $1, 'i', 1, 'LIVE', now(), now())`, c.ID)
	d := e.connect(c, "a")
	points := func(want int) {
		t.Helper()
		var n int
		for range 100 {
			_ = e.pool.QueryRow(t.Context(), "select jsonb_array_length(points) from release_usage where lease_id = $1", c.ID).Scan(&n)
			if n == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%d points, want %d", n, want)
	}
	send := func(from, to int) {
		for i := from; i < to; i++ {
			d.send(daemonproto.Usage{Type: daemonproto.TypeUsage, Samples: []daemonproto.UsageSample{{At: time.Unix(int64(1000+5*i), 0), Cores: 2}}})
		}
	}
	send(0, usage.Batch)
	points(usage.Batch)
	send(usage.Batch, usage.Batch+2)
	_ = d.c.CloseNow()
	points(usage.Batch + 2)
}

// A busy daemon is target.ErrBusy, another refusal target.ErrNotReady, both
// with no row; no answer in time is ErrNotReady with the row kept OFFERED,
// which State reads as never started.
func TestRefusalsAndTimeouts(t *testing.T) {
	e := setup(t)
	e.dt.OfferWait = 300 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	ch := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	e.dt.OfferWait = 2 * time.Second
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: "step-1-1", Busy: true, Reason: "4 run"})
	d.ack(daemonproto.TypeRefused, "step-1-1")
	if got := <-ch; !errors.Is(got.err, target.ErrBusy) {
		t.Fatal(got)
	}
	ch = e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: "step-1-1", Reason: "a relative workdir"})
	d.ack(daemonproto.TypeRefused, "step-1-1")
	if got := <-ch; !errors.Is(got.err, target.ErrNotReady) || !strings.Contains(got.err.Error(), "relative") {
		t.Fatal(got)
	}
	eventually(t, "the refused step's row goes", func() bool { return len(e.rows(c.ID)) == 0 })
	e.dt.OfferWait = 200 * time.Millisecond
	if _, err := e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-2-1", Script: "true", Workdir: "/tmp"}); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	if rows := e.rows(c.ID); len(rows) != 1 || rows[0].State != daemonhost.Offered {
		t.Fatal(rows)
	}
	if _, err := e.dt.State(t.Context(), c.ID, "step-2-1"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	// Run again: offered again under the same key.
	ch = e.runAsync(c.ID, target.Exec{ID: "step-2-1", Script: "true", Workdir: "/tmp"})
	if r := d.run(); r.Key != "step-2-1" {
		t.Fatal(r.Key)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-2-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-2-1")
	if got := <-ch; got.err != nil || got.s.State != target.ExecRunning {
		t.Fatal(got)
	}
}

// Cancel sends Cancel; while the daemon is away it is sent on its Hello.
func TestCancelIsSentAgainAfterAReconnect(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := e.connect(c, "a")
	ch := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "sleep 60", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	<-ch
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	if x, ok := d.next().(*daemonproto.Cancel); !ok || x.Key != "step-1-1" {
		t.Fatalf("%+v", x)
	}
	_ = d.c.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for e.hub.Connected(c.ID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := e.dt.Cancel(t.Context(), c.ID, "step-1-1"); err != nil {
		t.Fatal(err)
	}
	d = e.connect(c, "a", daemonproto.Step{Key: "step-1-1", State: daemonproto.StateRunning})
	if n := d.cancels("step-1-1"); n != 1 {
		t.Fatalf("%d cancels after the reconnect", n)
	}
	d.send(daemonproto.Exited{Type: daemonproto.TypeExited, Step: daemonproto.Step{Key: "step-1-1", State: daemonproto.StateCancelled}})
	d.ack(daemonproto.TypeExited, "step-1-1")
	if s, err := e.dt.State(t.Context(), c.ID, "step-1-1"); err != nil || s.State != target.ExecCancelled {
		t.Fatal(s, err)
	}
}

// A Hello reconciles: a running step it lacks is LOST, the row of an offered one
// it lacks goes, and the checkout offers it again; so after a restart.
func TestAHelloReconciles(t *testing.T) {
	e := setup(t)
	e.dt.OfferWait = 200 * time.Millisecond
	c := e.start("a")
	d := e.connect(c, "a")
	ch := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	<-ch
	if _, err := e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-2-1", Script: "true", Workdir: "/tmp"}); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	d.run()
	_ = d.c.Close(websocket.StatusNormalClosure, "")
	d = e.connect(c, "a")
	e.waitRow(c.ID, "step-1-1", daemonhost.Lost)
	if rows := e.rows(c.ID); len(rows) != 1 {
		t.Fatal(rows)
	}
	if _, err := e.dt.Run(t.Context(), c.ID, target.Exec{ID: "step-2-1", Script: "true", Workdir: "/tmp"}); !errors.Is(err, target.ErrNotReady) {
		t.Fatal(err)
	}
	if r := d.run(); r.Key != "step-2-1" {
		t.Fatal(r.Key)
	}
	if s, err := e.dt.State(t.Context(), c.ID, "step-1-1"); err != nil || s.State != target.ExecLost {
		t.Fatal(s, err)
	}
	_ = d.c.Close(websocket.StatusNormalClosure, "")

	// A restart of qits-release: the offer is lost with the process.
	e.hub = &daemonhost.Hub{DB: e.pool, Preparers: e.fake.Preparers, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, e.idp.Validator().Middleware()(e.hub))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.url = "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path
	d = e.connect(c, "a")
	d.quiet()
	for _, r := range e.rows(c.ID) {
		if r.Key == "step-2-1" {
			t.Fatal("the lost offer stays", r)
		}
	}
}

// An inner target that cannot be asked for the shared builder: the build goes
// to the daemon without an address, never the caller's.
func TestABuildWhereNobodyCanBeAskedForTheSharedBuilder(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := e.connect(c, "a")
	ch := e.runAsync(c.ID, build())
	r := d.run()
	if _, set := r.Env[target.EnvSharedBuildHost]; set || r.Env[target.EnvSharedBuild] != "img" {
		t.Fatalf("%v", r.Env)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: r.Key, StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, r.Key)
	if got := <-ch; got.err != nil || got.s.State != target.ExecRunning || len(e.fake.Ran()) != 0 {
		t.Fatal(got, e.fake.Ran())
	}
}

// End deletes the container's token at idp, its rows and its connection;
// the sweep does it for a container that went without an End, and deletes
// an old release-daemon token no row holds.
func TestEndAndSweep(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := e.connect(c, "a")
	ch := e.runAsync(c.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/tmp"})
	d.run()
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	<-ch
	tok := e.token("a")
	if err := e.dt.End(t.Context(), c.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(e.pool).GetDaemonToken(t.Context(), "a"); err == nil || len(e.rows(c.ID)) != 0 || e.tokens.deleted[0] != tok.TokenID {
		t.Fatal(err, e.rows(c.ID), e.tokens.deleted)
	}
	select {
	case <-d.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection stays")
	}

	b := e.start("b")
	tb := e.token("b")
	e.fake.Lose(b.ID)
	// An orphan at idp: minted, and no row holds it.
	e.tokens.mu.Lock()
	e.tokens.live["stray"] = idptokens.Live{TokenID: "stray", ContextKind: daemontarget.Kind, ContextID: "x", CreatedAt: time.Now().Add(-time.Hour)}
	e.tokens.live["young"] = idptokens.Live{TokenID: "young", ContextKind: daemontarget.Kind, ContextID: "y", CreatedAt: time.Now()}
	e.tokens.live["ci"] = idptokens.Live{TokenID: "ci", ContextKind: "ci-run", ContextID: "z", CreatedAt: time.Now().Add(-time.Hour)}
	e.tokens.mu.Unlock()
	if err := e.dt.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(e.pool).GetDaemonToken(t.Context(), "b"); err == nil {
		t.Fatal("the token of a lost container stays")
	}
	e.tokens.mu.Lock()
	defer e.tokens.mu.Unlock()
	_, young := e.tokens.live["young"]
	_, ci := e.tokens.live["ci"]
	_, stray := e.tokens.live["stray"]
	_, bLive := e.tokens.live[tb.TokenID]
	if stray || bLive || !young || !ci {
		t.Fatal(e.tokens.live)
	}
}

// A preparer step refused for its request's volume waits with the daemon's
// words and leaves no row, so the next Run offers the same key (qits-5443).
func TestAStepRefusedForItsVolumeIsOfferedAgain(t *testing.T) {
	e := setup(t)
	if _, err := e.dt.Preparer(t.Context(), "target-1"); err != nil {
		t.Fatal(err)
	}
	list, err := e.fake.Preparers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := list[0]
	d, _, err := e.dial(e.token(daemonhost.PreparerOwnerRef).Token, daemonproto.Hello{LeaseID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	e.registered(d, p.ID)
	x := target.Exec{ID: "step-1-1", Script: "true", Workdir: "/work/rel-a", WorkKey: "rel-a"}
	words := fmt.Sprintf(daemonproto.VolumeNotHeld, "rel-a")
	ch := e.runAsync(p.ID, x)
	d.run()
	d.send(daemonproto.Refused{Type: daemonproto.TypeRefused, Key: "step-1-1", Reason: words})
	d.ack(daemonproto.TypeRefused, "step-1-1")
	if got := <-ch; !errors.Is(got.err, target.ErrNotReady) || !strings.Contains(got.err.Error(), words) {
		t.Fatal(got)
	}
	eventually(t, "the refused step's row goes", func() bool { return len(e.rows(p.ID)) == 0 })
	ch = e.runAsync(p.ID, x)
	if r := d.run(); r.Key != "step-1-1" || r.WorkKey != "rel-a" {
		t.Fatal(r)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	if got := <-ch; got.err != nil || got.s.State != target.ExecRunning {
		t.Fatal(got)
	}
}

// The door: no daemon token's subject is 403; a container's token speaks
// for its own lease only; a preparer's names a live preparer.
func TestTheDoorRefuses(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	_, resp, err := e.dial(e.idp.MintWith(t, map[string]any{"sub": "stranger"}, "qits:agent"), daemonproto.Hello{})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatal(err, resp)
	}
	refused := func(d *daemon, want string) {
		t.Helper()
		select {
		case err := <-d.closed:
			var ce websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != websocket.StatusPolicyViolation || !strings.Contains(ce.Reason, want) {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("not refused")
		}
	}
	d, _, err := e.dial(e.token("a").Token, daemonproto.Hello{LeaseID: "ctr-99"})
	if err != nil {
		t.Fatal(err)
	}
	refused(d, "not ctr-99")
	if _, err := e.dt.Preparer(t.Context(), "target-1"); err != nil {
		t.Fatal(err)
	}
	prep := e.token(daemonhost.PreparerOwnerRef).Token
	d, _, err = e.dial(prep, daemonproto.Hello{LeaseID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	refused(d, "no live standing preparer")
	// The preparer's own lease is admitted, and its steps carry the work key.
	list, _ := e.fake.Preparers(t.Context())
	p := list[0]
	d, _, err = e.dial(prep, daemonproto.Hello{LeaseID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	e.registered(d, p.ID)
	ch := e.runAsync(p.ID, target.Exec{ID: "step-1-1", Script: "true", Workdir: "/work/rel-a", WorkKey: "rel-a"})
	if r := d.run(); r.WorkKey != "rel-a" {
		t.Fatal(r.WorkKey)
	}
	d.send(daemonproto.Started{Type: daemonproto.TypeStarted, Key: "step-1-1", StartedAt: time.Now()})
	d.ack(daemonproto.TypeStarted, "step-1-1")
	if got := <-ch; got.err != nil {
		t.Fatal(got)
	}
}

// The daemon of a preparer at nodes-control is let in while qits-system does not answer for the
// others (qits-5960); one that nobody can name now comes again later.
func TestAPreparersDaemonWithoutQitsSystem(t *testing.T) {
	e := setup(t)
	if _, err := e.dt.Preparer(t.Context(), "target-1"); err != nil {
		t.Fatal(err)
	}
	list, _ := e.fake.Preparers(t.Context())
	e.hub.Preparers = func(ctx context.Context) ([]target.Container, error) {
		got, _ := e.fake.Preparers(ctx)
		return got, &system.Partial{Err: errors.New("qits-system is down")}
	}
	token := e.token(daemonhost.PreparerOwnerRef).Token
	d, _, err := e.dial(token, daemonproto.Hello{LeaseID: list[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.next().(*daemonproto.Ack); !ok || !a.Hello {
		t.Fatal(a)
	}
	d, _, err = e.dial(token, daemonproto.Hello{LeaseID: "ctr-99"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-d.closed:
		if code := websocket.CloseStatus(err); code != websocket.StatusTryAgainLater {
			t.Errorf("an unknown one: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("an unknown one is let in")
	}
}

// A step whose row is forgotten between the daemon taking it and offer reading the row
// answers target.ErrNotFound, just like State (qits-5977).
func TestOfferReportsNotFoundWhenRowForgotten(t *testing.T) {
	e := setup(t)
	c := e.start("a")
	d := e.connect(c, "a")
	e.hub.OnEnded = func(lease, key string) {
		e.dt.ForgetCommand(t.Context(), lease, key)
	}
	ch := e.runAsync(c.ID, target.Exec{ID: "files-make-1", Script: "echo made", Workdir: "/"})
	r := d.run()
	if r.Key != "files-make-1" {
		t.Fatalf("offered %q, want files-make-1", r.Key)
	}
	now, code := time.Now(), 0
	d.send(daemonproto.Exited{
		Type: daemonproto.TypeExited,
		Step: daemonproto.Step{Key: "files-make-1", State: daemonproto.StateExited, StartedAt: &now, EndedAt: &now, ExitCode: &code},
	})
	if f, ok := d.next().(*daemonproto.Forget); !ok || f.Key != "files-make-1" {
		t.Fatalf("no forget of files-make-1: %#v", f)
	}
	d.ack(daemonproto.TypeExited, "files-make-1")
	got := <-ch
	if !errors.Is(got.err, target.ErrNotFound) || errors.Is(got.err, target.ErrNotReady) {
		t.Fatalf("Run answered %v, want target.ErrNotFound", got.err)
	}
	if !strings.Contains(got.err.Error(), "its row is gone") {
		t.Fatalf("Run answered %v, want 'its row is gone'", got.err)
	}
}
