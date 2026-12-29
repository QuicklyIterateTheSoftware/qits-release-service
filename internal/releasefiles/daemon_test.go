package releasefiles

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The commands of the standing containers through the real step daemon and its door. The
// stand-in of the other tests once ran a forgotten command again, which the real one never
// does: the second round of the first release on a node hung (qits-5342).

type oneToken struct {
	t   *testing.T
	idp *testkit.Idp
}

func (o oneToken) Commission(context.Context, string, string, map[string]string, []string, time.Duration) (idptokens.Issued, error) {
	id := uuid.NewString()
	return idptokens.Issued{TokenID: id, Subject: id, Token: o.idp.MintWith(o.t, map[string]any{"sub": id})}, nil
}
func (oneToken) Delete(context.Context, string) bool           { return true }
func (oneToken) List(context.Context) ([]idptokens.Live, bool) { return nil, false }

// real is the step daemon's side of the service, with the places of the test's disk.
type real struct {
	*daemontarget.Target
	w *world
	// slow is a path that every command waits for.
	slow    string
	offered atomic.Int32
}

func (r *real) Run(ctx context.Context, id string, e target.Exec) (target.ExecState, error) {
	r.offered.Add(1)
	e.Env = r.w.disk.places(e.Env)
	if r.slow != "" {
		e.Script = "until [ -e " + r.slow + " ]; do sleep 0.02; done\n" + e.Script
	}
	return r.Target.Run(ctx, id, e)
}

type realWorld struct {
	*world
	d     *real
	stops map[string]func()
	state string
	// door is the process that the step daemons reach.
	door atomic.Pointer[daemonhost.Hub]
}

// realUp is a node whose standing containers run real step daemons.
func realUp(t *testing.T) *realWorld {
	t.Helper()
	w := newWorld(t)
	w.at = time.Now().UTC()
	idp := testkit.NewIdp(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := &daemonhost.Hub{DB: w.s.DB, Log: log, Lifetime: t.Context()}
	r := &realWorld{world: w, stops: map[string]func(){}, state: t.TempDir()}
	r.door.Store(hub)
	mux := http.NewServeMux()
	mux.Handle(daemonproto.Path, idp.Validator().Middleware()(http.HandlerFunc(func(rw http.ResponseWriter, q *http.Request) { r.door.Load().ServeHTTP(rw, q) })))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r.d = &real{w: w, Target: &daemontarget.Target{Hub: hub, DB: w.s.DB, Tokens: oneToken{t, idp}, Logger: log,
		URL: "ws" + strings.TrimPrefix(srv.URL, "http") + daemonproto.Path, OfferWait: 5 * time.Second}}
	w.s.Daemon = r.d
	for range 3 {
		w.converge()
		for id := range w.requests {
			if r.stops[id] == nil {
				r.connect(id)
			}
		}
	}
	if err := w.s.Ready(t.Context(), nodeID); err != nil {
		t.Fatalf("the node is not ready: %v", err)
	}
	return r
}

// connect starts the step daemon of a standing container, with what it knew before.
func (r *realWorld) connect(id string) {
	r.t.Helper()
	req := r.requests[id]
	d := stepdaemon.New(req.Environment[daemonproto.EnvURL], req.Secrets[daemonproto.EnvToken])
	d.LeaseID, d.Spec = id, req.Environment[daemonproto.EnvPreparerSpec]
	d.State, d.MirrorDir, d.WorkRoot = filepath.Join(r.state, id), r.t.TempDir(), r.disk.root
	d.ShmRoot, d.MemoryEvents = r.t.TempDir(), filepath.Join(r.t.TempDir(), "memory.events")
	d.Meter, d.Grace = nil, 200*time.Millisecond
	d.Environ = stepdaemon.Scrub(os.Environ())
	d.BackoffBase, d.BackoffCap = 10*time.Millisecond, 100*time.Millisecond
	d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Serve(ctx) }()
	r.stops[id] = func() { cancel(); <-done }
	r.t.Cleanup(r.stops[id])
	r.eventually("the step daemon connects", func() bool { _, there := r.d.DaemonSpec(id); return there })
}

func (r *realWorld) disconnect(id string) {
	r.t.Helper()
	r.stops[id]()
	r.eventually("the step daemon is gone", func() bool { _, there := r.d.DaemonSpec(id); return !there })
}

func (r *realWorld) eventually(what string, is func() bool) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("never: %s", what)
		}
	}
}

// prepared is Prepare as a request asks: again and again while it is not done.
func (r *realWorld) prepared(s *Service, when string) {
	r.t.Helper()
	var err error
	for range 5 {
		if err = s.Prepare(r.t.Context(), ask()); err == nil {
			return
		}
	}
	r.t.Fatalf("%s: %v", when, err)
}

// again is another process of qits-release: it knows what is in the database.
func (r *realWorld) again() *Service {
	return &Service{DB: r.s.DB, Containers: r.s.Containers, Daemon: r.s.Daemon, Nodes: r.s.Nodes, Builder: r.s.Builder, Image: r.s.Image,
		Environment: r.s.Environment, Registry: r.s.Registry, Logger: r.s.Logger, Now: r.s.Now}
}

// starts counts how often the daemons began a command of a kind.
func (r *realWorld) starts(kind string) int {
	r.t.Helper()
	found, err := filepath.Glob(filepath.Join(r.state, "*", kind+"*"))
	if err != nil {
		r.t.Fatal(err)
	}
	return len(found)
}

func TestTheSecondRoundOfARequest(t *testing.T) {
	r := realUp(t)
	key := r.disk.root + "/rel-a-rr-1"
	r.prepared(r.s, "the first round")
	r.disk.wants(true, key+"/git")
	if err := os.RemoveAll(key); err != nil { // so that it shows whether the command ran
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.disk.out+"/project/repo.git/objects", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(r.disk.out + "/project") })
	r.prepared(r.s, "the second round")
	r.disk.wants(true, key+"/git")
	if d, err := r.s.q().GetNodeDirectory(t.Context(), directoryOfAsk()); err != nil || !d.GitObjects {
		t.Errorf("the second look at the objects saw nothing: %+v, %v", d, err)
	}

	r.prepared(r.again(), "after a restart of qits-release")

	keeper, preparer := r.row(Keeper).ContainerID, r.row(PreparerKind).ContainerID
	r.disconnect(keeper)
	r.disconnect(preparer)
	waits(t, r.s.Prepare(t.Context(), ask()), "not connected")
	r.connect(keeper)
	r.connect(preparer)
	r.prepared(r.s, "after a restart of the daemons")

	// The containers were made anew: their daemons know nothing.
	r.disconnect(keeper)
	r.disconnect(preparer)
	if err := os.RemoveAll(r.state); err != nil {
		t.Fatal(err)
	}
	r.connect(keeper)
	r.connect(preparer)
	r.prepared(r.s, "in new containers")
}

// Each kind of command, twice on the same container: the sweep of every hour, and the
// others when they are tried again.
func TestEachCommandRunsAgain(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	for _, c := range []struct{ name, script, says string }{{"files-make-x", makeScript, "made"}, {"files-objects-x", objectsScript, "missing"},
		{"files-move-x", moveScript, "moved"}, {"files-delete-x", deleteScript, "deleted"}, {"files-sweep", sweepScript, ""}} {
		env := directoryEnv(store.ReleaseNodeDirectory{ID: uuid.NewString(), WorkKey: "rel-a-rr-1"})
		for k, v := range map[string]string{"QITS_FILES_OBJECTS": "/nowhere", "QITS_FILES_GO": goCachePath, "QITS_FILES_DAY": "20260101", "QITS_FILES_GO_MINUTES": "1", "QITS_FILES_STORE_MINUTES": "1"} {
			env[k] = v
		}
		for n := 1; n <= 3; n++ {
			out, err := r.s.command(t.Context(), keeper, c.name, c.script, env, 20*time.Second)
			if err != nil || !strings.Contains(out, c.says) || r.starts(c.name) != n {
				t.Errorf("%s, time %d: %q, %v; it began %d times", c.name, n, out, err, r.starts(c.name))
			}
		}
	}
	r.left(0)
}

// left says how many runs somebody still waits for, and that no ended one is kept.
func (r *realWorld) left(want int) {
	r.t.Helper()
	var runs, ended int
	if err := r.s.DB.QueryRow(r.t.Context(), `select (select count(*) from release_node_command), (select count(*) from release_daemon_step where ended_at is not null)`).Scan(&runs, &ended); err != nil {
		r.t.Fatal(err)
	}
	if runs != want || ended != 0 {
		r.t.Errorf("%d runs are waited for, want %d, and %d that ended are kept", runs, want, ended)
	}
}

// Two processes ask at once: they wait for one run, and both hear that it is done.
func TestTwoProcessesJoinOneRun(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	for round := 1; round <= 5; round++ {
		r.d.slow = filepath.Join(t.TempDir(), "go")
		before := r.d.offered.Load()
		ended := make(chan error, 2)
		for _, s := range []*Service{r.s, r.again()} {
			go func() {
				_, err := s.command(t.Context(), keeper, "files-make-x", "echo made", nil, 20*time.Second)
				ended <- err
			}()
		}
		r.eventually("both ask", func() bool { return r.d.offered.Load() >= before+2 })
		if n := r.starts("files-make-x"); n > 2*round-1 {
			t.Errorf("round %d: %d runs began for two who asked at once", round, n)
		}
		if err := os.WriteFile(r.d.slow, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := <-ended; err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
	}
	// Who comes after the other one had read the end runs it again.
	if n := r.starts("files-make-x"); n < 5 || n > 10 {
		t.Errorf("it began %d times", n)
	}
	r.left(0)
}

// A process ends while its command runs. The next one hears how that ended, and it did
// not run twice.
func TestTheNextProcessHearsTheEnd(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	r.d.slow = filepath.Join(t.TempDir(), "go")
	if _, err := r.s.command(t.Context(), keeper, "files-delete-x", "echo deleted", nil, 50*time.Millisecond); !errors.Is(err, errRuns) {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.d.slow, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r.eventually("it ends", func() bool {
		var n int
		_ = r.s.DB.QueryRow(t.Context(), `select count(*) from release_daemon_step where ended_at is not null`).Scan(&n)
		return n == 1
	})
	out, err := r.again().command(t.Context(), keeper, "files-delete-x", "echo deleted", nil, 20*time.Second)
	if err != nil || out != "deleted\n" || r.starts("files-delete-x") != 1 {
		t.Errorf("%q, %v; it began %d times", out, err, r.starts("files-delete-x"))
	}
	r.left(0)
}

// A daemon that restarts under a command loses it: that is a failure, and then it runs.
func TestACommandLostWithItsDaemon(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	r.d.slow = filepath.Join(t.TempDir(), "never")
	if _, err := r.s.command(t.Context(), keeper, "files-sweep", "echo x", nil, 50*time.Millisecond); !errors.Is(err, errRuns) {
		t.Fatal(err)
	}
	r.disconnect(keeper)
	r.connect(keeper)
	r.d.slow = ""
	if _, err := r.s.command(t.Context(), keeper, "files-sweep", "echo x", nil, 20*time.Second); !errors.Is(err, errCommand) {
		t.Errorf("a command that was cut off answered %v", err)
	}
	if out, err := r.s.command(t.Context(), keeper, "files-sweep", "echo x", nil, 20*time.Second); err != nil || out != "x\n" {
		t.Errorf("after that: %q, %v", out, err)
	}
	r.left(0)
}

// A command that never ends is told to stop, and the next one begins.
func TestACommandThatNeverEnds(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	never := func() error {
		_, err := r.s.command(t.Context(), keeper, "files-make-x", "sleep 600", nil, 50*time.Millisecond)
		return err
	}
	if err := never(); !errors.Is(err, errRuns) {
		t.Fatal(err)
	}
	r.pass(commandLongest - time.Second)
	if err := never(); !errors.Is(err, errRuns) {
		t.Fatalf("before its time: %v", err)
	}
	r.pass(time.Second)
	if err := never(); !errors.Is(err, errCommand) || !strings.Contains(err.Error(), "ran longer than 15m0s and was told to stop") {
		t.Fatalf("after its time: %v", err)
	}
	r.eventually("its end is read", func() bool { err := never(); return err != nil && strings.Contains(err.Error(), "ended CANCELLED") })
	if out, err := r.s.command(t.Context(), keeper, "files-make-x", "echo made", nil, 20*time.Second); err != nil || out != "made\n" {
		t.Errorf("the next one: %q, %v", out, err)
	}
	r.left(0)
}

// A deployment of qits-release: the next process serves beside the one before, each with
// a door of its own, and the step daemons change over while a command runs. Both ask for
// it all the time. It runs once, and the one that has the daemon hears its end.
func TestACommandDuringADeployment(t *testing.T) {
	r := realUp(t)
	keeper := r.row(Keeper).ContainerID
	old := r.door.Load()
	hub := &daemonhost.Hub{DB: r.s.DB, Log: old.Log, Lifetime: t.Context()}
	was := r.d.Target
	next := &real{w: r.world, Target: &daemontarget.Target{Hub: hub, DB: was.DB, Tokens: was.Tokens, Logger: was.Logger, URL: was.URL, OfferWait: was.OfferWait}}
	second := r.again()
	second.Daemon = next
	for round := 1; round <= 3; round++ {
		r.d.slow = filepath.Join(t.TempDir(), "go")
		next.slow = r.d.slow
		ask := func(s *Service, within time.Duration) error {
			_, err := s.command(t.Context(), keeper, "files-make-x", "echo made", nil, within)
			return err
		}
		if err := ask(r.s, 50*time.Millisecond); !errors.Is(err, errRuns) {
			t.Fatalf("round %d: the first process: %v", round, err)
		}
		// Without the daemon the second one joins what the store has.
		if err := ask(second, 50*time.Millisecond); !errors.Is(err, errRuns) {
			t.Fatalf("round %d: the second process: %v", round, err)
		}
		r.door.Store(hub)
		old.Drop(keeper)
		r.eventually("the daemon is at the second process", func() bool { _, there := next.DaemonSpec(keeper); return there })
		if err := ask(second, 50*time.Millisecond); !errors.Is(err, errRuns) {
			t.Fatalf("round %d: the second process, with the daemon: %v", round, err)
		}
		if err := os.WriteFile(r.d.slow, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		r.eventually("it ends", func() bool {
			var n int
			_ = r.s.DB.QueryRow(t.Context(), `select count(*) from release_daemon_step where ended_at is not null`).Scan(&n)
			return n == 1
		})
		// The first one cannot read the log any more, and spoils nothing for the second.
		if err := ask(r.s, 5*time.Second); err == nil || errors.Is(err, errCommand) || errors.Is(err, errLogGone) {
			t.Errorf("round %d: the process without the daemon answered %v", round, err)
		}
		if err := ask(second, 20*time.Second); err != nil {
			t.Errorf("round %d: %v", round, err)
		}
		if n := r.starts("files-make-x"); n != round {
			t.Errorf("round %d: it began %d times", round, n)
		}
		r.left(0)
		r.door.Store(old)
		hub.Drop(keeper)
		r.eventually("the daemon is back", func() bool { _, there := r.d.DaemonSpec(keeper); return there })
	}
}
