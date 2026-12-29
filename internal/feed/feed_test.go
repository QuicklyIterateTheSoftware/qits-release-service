package feed_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/feed"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type frame struct {
	Kind string         `json:"kind"`
	ID   string         `json:"id"`
	Row  map[string]any `json:"row"`
	Gone bool           `json:"gone"`
	IDs  []string       `json:"ids"`
}

type world struct {
	*testing.T
	env    *testkit.Env
	bearer string
}

func start(t *testing.T) *world {
	env := testkit.Start(t)
	return &world{t, env, env.Idp.Mint(t, "qits:agent")}
}

// open opens the first request of a new repository: its id and qualified id.
func (w *world) open(project, repo string) (id, qualified string) {
	w.Helper()
	w.env.Githost.AddRepository(testkit.Repo{ID: repo, ProjectID: "id-" + project, ProjectSlug: project, Name: "qits-" + repo, ShortSlug: repo})
	w.env.Githost.Push(repo, "ticket/qits-1")
	var got struct {
		Request struct{ QualifiedID string }
	}
	w.call("POST", "/release/api/repositories/"+repo+"/release-requests", `{"branch":"refs/heads/ticket/qits-1"}`, &got)
	// No answer has the id (qits-4928).
	if err := w.env.Deps.DB.QueryRow(context.Background(), `select id from release_request where qualified_id = $1`, got.Request.QualifiedID).Scan(&id); err != nil {
		w.Fatal(err)
	}
	return id, got.Request.QualifiedID
}

func (w *world) call(method, path, body string, into any) {
	w.Helper()
	r, _ := http.NewRequest(method, w.env.URL+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+w.env.Idp.Mint(w, "qits:system"))
	r.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		w.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		w.Fatalf("%s %s: %d", method, path, res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		w.Fatal(err)
	}
}

func (w *world) exec(sql string, args ...any) {
	w.Helper()
	if _, err := w.env.Deps.DB.Exec(context.Background(), sql, args...); err != nil {
		w.Fatalf("%v\n%s", err, sql)
	}
}

// written writes behind the service's back and says that something was.
func (w *world) written(sql string, args ...any) {
	w.Helper()
	w.exec(sql, args...)
	w.env.Deps.Live.Changed()
}

func (w *world) dial(query, bearer string) *http.Response {
	w.Helper()
	ctx, stop := context.WithCancel(context.Background())
	w.Cleanup(stop)
	r, _ := http.NewRequestWithContext(ctx, "GET", w.env.URL+"/release/api/live"+query, nil)
	r.Header.Set("Authorization", "Bearer "+bearer)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		w.Fatal(err)
	}
	w.Cleanup(func() { _ = res.Body.Close() })
	return res
}

type stream struct {
	*world
	frames chan frame
	state  []frame // the present rows
}

func (w *world) follow(query string) *stream {
	w.Helper()
	res := w.dial(query, w.bearer)
	if ct := res.Header.Get("Content-Type"); res.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/event-stream") {
		w.Fatalf("%s: %d %s", query, res.StatusCode, ct)
	}
	s := &stream{world: w, frames: make(chan frame, 1000)}
	go func() {
		defer close(s.frames)
		lines := bufio.NewScanner(res.Body)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok {
				var f frame
				if json.Unmarshal([]byte(data), &f) == nil {
					s.frames <- f
				}
			}
		}
	}()
	for {
		f := s.next(10 * time.Second)
		if f.Kind == "ready" {
			return s
		}
		s.state = append(s.state, f)
	}
}

func (s *stream) next(within time.Duration) frame {
	s.Helper()
	select {
	case f, ok := <-s.frames:
		if !ok {
			s.Fatal("the stream ended")
		}
		return f
	case <-time.After(within):
		s.Fatal("no frame")
	}
	panic("unreachable")
}

// want reads frames until one is what is asked for.
func (s *stream) want(what string, ok func(frame) bool) frame {
	s.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case f, open := <-s.frames:
			if !open {
				s.Fatalf("the stream ended before %s", what)
			}
			if ok(f) {
				return f
			}
		case <-deadline:
			s.Fatalf("no frame for %s", what)
		}
	}
}

func (s *stream) quiet(d time.Duration) {
	s.Helper()
	select {
	case f, ok := <-s.frames:
		s.Fatalf("a frame nobody asked for: %+v %v", f, ok)
	case <-time.After(d):
	}
}

var at = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

func (w *world) worktree(n int, request string) {
	w.Helper()
	w.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
		values ($1, $2, 'FOLD', 'f', '/workspace/fold', 'f', 'sha', 1, 1, 'BUILD', $3)`, n, request, at)
}

const insertStep = `insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, attempt, created_at, updated_at)
	values ($1::bigint, $2, $3, 1, $1::bigint::int, 'build', 'test', 'archetype', 'sha', 'd', $4, 1, $5, $5)`

// Each kind of change is a frame, and its row is the one the read doors
// answer.
func TestARequestsChanges(t *testing.T) {
	w := start(t)
	id, qid := w.open("qits", "a")
	w.worktree(901, id)
	s := w.follow("?request=" + qid)
	has := func(kind, id string) func(frame) bool {
		return func(f frame) bool { return f.Kind == kind && f.ID == id && !f.Gone }
	}
	if !slices.ContainsFunc(s.state, has("request", qid)) || !slices.ContainsFunc(s.state, has("worktree", "901")) || len(s.state) != 2 {
		t.Fatalf("the present rows: %+v", s.state)
	}
	w.written(insertStep, 11, id, 901, "QUEUED", at)
	s.want("a new step", has("step", "11"))
	w.written(`update release_step_run set state = 'RUNNING', started_at = $1, granted_at = $1 where id = 11`, at)
	s.want("the step runs", func(f frame) bool { return has("step", "11")(f) && f.Row["state"] == "RUNNING" })
	// No time is stored with a count.
	w.written(`update release_step_run set tests = '{"run": 3, "attempt": 1}' where id = 11`)
	s.want("the step's tests", func(f frame) bool { return has("step", "11")(f) && f.Row["tests"] != nil })
	w.written(`update release_worktree set state = 'READY' where id = 901`)
	s.want("the worktree", func(f frame) bool { return has("worktree", "901")(f) && f.Row["state"] == "READY" })
	w.written(`insert into release_volume (request_id, work_key, state, volume_name, attempts, due_at, created_at, updated_at)
		values ($1, 'rel-a-rr-1', 'HELD', 'v', 0, $2, $2, $2)`, id, at)
	s.want("the volume", has("volume", "rel-a-rr-1"))
	w.written(`insert into release_automation (id, request_id, sha, kind, state, trigger, created_at, updated_at)
		select 'au1', id, merged_sha, 'dependency-bump', 'RUNNING', 'FOLD', $2, $2 from release_request where id = $1`, id, at)
	s.want("the automation", has("automation", "dependency-bump"))
	w.written(`insert into release_gate (request_id, sha, kind, state, detail, updated_at)
		select id, merged_sha, $3, 'PENDING', 'Building.', $2 from release_request where id = $1
		on conflict (request_id, sha, kind) do update set state = 'PENDING', detail = 'Building.'`, id, at, requests.KindBuild)
	s.want("the request's gate", func(f frame) bool {
		return f.Kind == "request" && strings.Contains(fmt.Sprint(f.Row["qualityGates"]), "Building.")
	})
	// A write of the service itself needs nobody to say so.
	w.call("PUT", "/release/api/repositories/a/release-requests/"+id+"/deploy-hold", `{"hold":true,"reason":"not today"}`, &struct{}{})
	s.want("the deploy hold", func(f frame) bool { return f.Kind == "request" && f.Row["deployHold"] == true })

	// The rows are the doors' own.
	var door struct {
		Request  map[string]any
		Checkout struct {
			Volume           map[string]any
			Worktrees, Steps []map[string]any
		}
	}
	var automations struct{ Automations []map[string]any }
	w.call("GET", "/release/api/repositories/a/release-requests/"+id, "", &door)
	w.call("GET", "/release/api/repositories/a/release-requests/"+id+"/automations", "", &automations)
	state := map[string]map[string]any{}
	for _, f := range w.follow("?request=" + qid).state {
		state[f.Kind] = f.Row
	}
	// Counted while the request is open.
	delete(door.Request, "timing")
	delete(state["request"], "timing")
	for kind, want := range map[string]map[string]any{"request": door.Request, "volume": door.Checkout.Volume, "worktree": door.Checkout.Worktrees[0],
		"step": door.Checkout.Steps[0], "automation": automations.Automations[0]} {
		if !reflect.DeepEqual(state[kind], want) {
			t.Errorf("the %s is\n%v\nand its door answers\n%v", kind, state[kind], want)
		}
	}

	// A new fold has no such automation.
	w.written(`update release_request set merged_sha = 'another' where id = $1`, id)
	s.want("the end of the old fold's automation", func(f frame) bool { return f.Kind == "automation" && f.ID == "dependency-bump" && f.Gone })
}

// What another instance wrote is told as well: nothing here says that it did.
func TestTheOtherInstancesChanges(t *testing.T) {
	w := start(t)
	id, qid := w.open("qits", "a")
	one, all := w.follow("?request="+qid), w.follow("?project=qits")
	w.exec(`update release_request set detail = 'the other one' where id = $1`, id)
	one.want("the request", func(f frame) bool { return f.Kind == "request" && f.Row["detail"] == "the other one" })
	all.want("its id", func(f frame) bool { return f.Kind == "requests" && slices.Equal(f.IDs, []string{qid}) })
}

// A project's stream names the requests that changed and those whose place
// moved, once, and nothing of another project; a request's stream has nothing
// of another request.
func TestAProjectsChanges(t *testing.T) {
	w := start(t)
	a, qa := w.open("qits", "a")
	b, qb := w.open("qits", "b")
	c, _ := w.open("other", "c")
	for i, id := range []string{a, b, c} {
		w.worktree(901+i, id)
	}
	w.exec(insertStep, 11, a, 901, "LEASED", at)
	w.exec(insertStep, 12, b, 902, "LEASED", at.Add(time.Second))
	w.exec(insertStep, 13, c, 903, "LEASED", at)
	w.exec(`update release_request set attempt_started_at = case id when $1 then $2::timestamptz else $2::timestamptz + interval '1 second' end`, a, at)
	s, page := w.follow("?project=qits"), w.follow("?request="+qb)
	if len(s.state) != 0 {
		t.Fatalf("%+v", s.state)
	}
	// The other project's request, which no stream here follows.
	w.written(`update release_step_run set state = 'RUNNING', granted_at = $1 where id = 13`, at)
	s.quiet(1500 * time.Millisecond)
	page.quiet(10 * time.Millisecond)
	// a's step runs: b is next now.
	w.written(`update release_step_run set state = 'RUNNING', granted_at = $1 where id = 11`, at)
	if f := s.next(5 * time.Second); f.Kind != "requests" || !slices.Equal(f.IDs, []string{qa, qb}) {
		t.Fatalf("%+v, want %s and %s, which moved", f, qa, qb)
	}
	if f := page.next(5 * time.Second); f.Kind != "request" || f.ID != qb || fmt.Sprint(f.Row["queue"].(map[string]any)["position"]) != "1" {
		t.Fatalf("%+v", f)
	}
	w.written(`update release_request set state = 'WITHDRAWN', updated_at = now() where id = $1`, a)
	s.want("the end of a request", func(f frame) bool { return slices.Contains(f.IDs, qa) })
	// Nothing changed: nothing is told, however often a look comes.
	w.env.Deps.Live.Changed()
	s.quiet(1500 * time.Millisecond)
}

// One stream follows several projects, or all, as one queue (qits-5892): a
// request whose place moved because of another project's is named, though its own
// project's stream has nothing to tell.
func TestTheChangesOfSeveralProjects(t *testing.T) {
	w := start(t)
	a, qa := w.open("qits", "a")
	b, qb := w.open("nodes", "b")
	c, qc := w.open("public", "c")
	for i, id := range []string{a, b, c} {
		w.worktree(901+i, id)
		w.exec(insertStep, 11+i, id, 901+i, "LEASED", at)
		w.exec(`update release_request set attempt_started_at = $2 where id = $1`, id, at.Add(time.Duration(i)*time.Second))
	}
	none, two, own := w.follow(""), w.follow("?project=nodes&project=qits&project=nodes"), w.follow("?project=nodes")
	if len(none.state)+len(two.state) != 0 {
		t.Fatalf("%+v %+v", none.state, two.state)
	}
	// a runs: b is the next one now, and c the one after it.
	w.written(`update release_step_run set state = 'RUNNING', granted_at = $1 where id = 11`, at)
	if f := none.next(5 * time.Second); f.Kind != "requests" || !slices.Equal(f.IDs, []string{qa, qb, qc}) {
		t.Fatalf("all projects: %+v", f)
	}
	if f := two.next(5 * time.Second); f.Kind != "requests" || !slices.Equal(f.IDs, []string{qa, qb}) {
		t.Fatalf("two projects: %+v", f)
	}
	own.quiet(1500 * time.Millisecond)
	// What is told of neither chosen project stays out.
	w.written(`update release_request set detail = 'x' where id = $1`, c)
	if f := none.next(5 * time.Second); !slices.Equal(f.IDs, []string{qc}) {
		t.Fatalf("all projects: %+v", f)
	}
	two.quiet(1500 * time.Millisecond)
	own.quiet(10 * time.Millisecond)
	// A project that has its first request now is followed too.
	_, qd := w.open("fresh", "d")
	none.want("a new project's request", func(f frame) bool { return slices.Contains(f.IDs, qd) })
	two.quiet(10 * time.Millisecond)
}

// A reader that was away has everything after it dials again.
func TestAReconnectLosesNothing(t *testing.T) {
	w := start(t)
	id, qid := w.open("qits", "a")
	w.worktree(901, id)
	w.exec(insertStep, 11, id, 901, "RUNNING", at)
	until := w.env.Idp.MintWith(t, map[string]any{"exp": time.Now().Add(2 * time.Second).Unix()}, "qits:agent")
	bearer := w.bearer
	w.bearer = until
	first := w.follow("?request=" + qid)
	w.bearer = bearer
	for range first.frames { // it ends with its token
	}
	w.exec(`update release_step_run set state = 'SUCCEEDED', exit_code = 0 where id = 11`)
	w.exec(insertStep, 12, id, 901, "RUNNING", at)
	states := map[string]any{}
	for _, f := range w.follow("?request=" + qid).state {
		if f.Kind == "step" {
			states[f.ID] = f.Row["state"]
		}
	}
	if !reflect.DeepEqual(states, map[string]any{"11": "SUCCEEDED", "12": "RUNNING"}) {
		t.Fatalf("%v", states)
	}
}

// The stream asks for what the read doors ask for.
func TestWhoMayFollowWhat(t *testing.T) {
	w := start(t)
	_, qid := w.open("qits", "a")
	for _, c := range []struct {
		query, bearer string
		want          int
	}{
		{"?request=" + qid, "none", http.StatusUnauthorized},
		{"?request=" + qid, w.env.Idp.Mint(t, "qits:desk"), http.StatusForbidden},
		{"?project=qits", w.env.Idp.Mint(t, "qits:ci-run"), http.StatusForbidden},
		{"", w.bearer, http.StatusOK},
		{"", w.env.Idp.Mint(t, "qits:ci-run"), http.StatusForbidden},
		{"?request=", w.bearer, http.StatusBadRequest},
		{"?project=", w.bearer, http.StatusBadRequest},
		{"?project=qits&project=", w.bearer, http.StatusBadRequest},
		{"?project=qits&project=nobody", w.bearer, http.StatusNotFound},
		{"?project=&request=" + qid, w.bearer, http.StatusOK},
		{"?project=qits&request=" + qid, w.bearer, http.StatusBadRequest},
		{"?request=a-rr-99", w.bearer, http.StatusNotFound},
		{"?request=-", w.bearer, http.StatusNotFound},
		{"?project=nobody", w.bearer, http.StatusNotFound},
	} {
		if res := w.dial(c.query, c.bearer); res.StatusCode != c.want {
			t.Errorf("%q: %d, want %d", c.query, res.StatusCode, c.want)
		}
	}
}

// Open pages hold up no shutdown, and a new one is refused.
func TestAShutdownEndsTheStreams(t *testing.T) {
	w := start(t)
	_, qid := w.open("qits", "a")
	one, all := w.follow("?request="+qid), w.follow("?project=qits")
	began := time.Now()
	w.env.StopStreams()
	for _, s := range []*stream{one, all} {
		for range s.frames {
		}
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("the streams ended after %s", took)
	}
	if res := w.dial("?request="+qid, w.bearer); res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a stream of a service that stops: %d", res.StatusCode)
	}
}

type counter struct{ n atomic.Int64 }

func (c *counter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *counter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// What the streams cost in statements: nothing while nobody follows, whatever
// is written; two for a look that finds nothing new, however many writes
// asked for it; and the rows of a followed request once for each look.
func TestWhatALookCosts(t *testing.T) {
	w := start(t)
	id, qid := w.open("qits", "a")
	w.worktree(901, id)
	w.exec(insertStep, 11, id, 901, "RUNNING", at)
	cfg := w.env.Deps.DB.Config().Copy()
	n := &counter{}
	cfg.ConnConfig.Tracer = n
	pool, err := db.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	f := feed.New(ctx, pool, &requests.Service{DB: pool, Log: w.env.Deps.Log}, &checkout.Service{DB: pool, Log: w.env.Deps.Log}, w.env.Deps.Log)
	go f.Run(ctx)
	w.env.Deps.Live = f
	server := w.serve(f, id)
	burst := func() int64 {
		before := n.n.Load()
		for range 1000 {
			f.Changed()
		}
		time.Sleep(1300 * time.Millisecond) // two looks at most: one at once, one for the writes meanwhile
		return n.n.Load() - before
	}
	n.n.Store(0)
	if got := burst(); got != 0 {
		t.Errorf("nobody follows, and 1000 writes cost %d statements", got)
	}
	w.env.URL = server
	s := w.follow("?request=" + qid)
	t.Logf("the present rows of a request: %d statements", n.n.Load())
	if got := burst(); got > 6 {
		t.Errorf("1000 writes that changed nothing cost %d statements", got)
	}
	before := n.n.Load()
	w.exec(`update release_step_run set detail = 'x' where id = 11`)
	f.Changed()
	s.want("the step", func(f frame) bool { return f.Kind == "step" })
	if got := n.n.Load() - before; got > 45 {
		t.Errorf("a change of a followed request costs %d statements", got)
	} else {
		t.Logf("a change of a followed request: %d statements", got)
	}
}
