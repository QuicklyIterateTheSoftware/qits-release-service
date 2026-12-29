package api_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// heldLogs is qits-system's step log in a test that writes lines later.
type heldLogs struct {
	system.System
	mu   sync.Mutex
	page system.LogPage
	err  error
	asks int
}

func (l *heldLogs) LogPage(context.Context, string, string) (system.LogPage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asks++
	return l.page, l.err
}

func (l *heldLogs) set(p system.LogPage, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.page, l.err = p, err
}

// qits-4008: with wait, an empty page of a live step is held until the
// step writes lines or the wait ends; a stored log pages by stored:<n>.
func TestAStepLogIsFollowedAndPaged(t *testing.T) {
	poll := *api.LogWaitPoll
	*api.LogWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { *api.LogWaitPoll = poll })
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := requestID(t, env, body)
	l := &heldLogs{}
	env.Deps.Checkout.System = l
	run := stepRun(t, env, id, "RUNNING", "lease-1")
	path := base + "/ci-rr-1/steps/" + itoa(run) + "/log"

	for _, wait := range []string{"0", "21", "x", "-1"} {
		if code, body = sys.do("GET", path+"?wait="+wait, ""); code != http.StatusBadRequest {
			t.Errorf("wait %s: %d %v", wait, code, body)
		}
	}
	// Nothing new: held until lines come.
	l.set(system.LogPage{Next: "100"}, nil)
	go func() {
		time.Sleep(150 * time.Millisecond)
		l.set(system.LogPage{Text: "two\n", Next: "104"}, nil)
	}()
	start := time.Now()
	if code, body = sys.do("GET", path+"?after=100&wait=5", ""); code != http.StatusOK || body["text"] != "two\n" || body["next"] != "104" || body["cut"] != false {
		t.Fatalf("held: %d %v", code, body)
	}
	if took := time.Since(start); took < 100*time.Millisecond || took > 4*time.Second {
		t.Fatalf("held for %v", took)
	}
	// Still nothing new: the wait ends with the empty page.
	l.set(system.LogPage{Next: "104"}, nil)
	start = time.Now()
	if code, body = sys.do("GET", path+"?after=104&wait=1", ""); code != http.StatusOK || body["text"] != "" || body["source"] != "LEASE" {
		t.Fatalf("not held: %d %v", code, body)
	}
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Fatalf("answered after %v", took)
	}
	// Without wait, at once.
	l.mu.Lock()
	l.asks = 0
	l.mu.Unlock()
	if code, body = sys.do("GET", path+"?after=104", ""); code != http.StatusOK || body["text"] != "" || l.asks != 1 {
		t.Fatalf("at once: %d %v %d", code, body, l.asks)
	}

	// The container went: the log kept when it ended, page by page.
	l.set(system.LogPage{}, system.ErrNoLog)
	line := strings.Repeat("y", 1023) + "\n"
	whole := strings.Repeat(line, 1536) // 1.5 MiB
	if err := store.New(env.Deps.DB).SetStepLog(context.Background(), store.SetStepLogParams{StepRunID: run, Text: whole, StoredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(context.Background(), `update release_step_run set state = 'SUCCEEDED' where id = $1`, run); err != nil {
		t.Fatal(err)
	}
	// Asked with the lease's cursor and a wait: the stored log's first
	// page at once (qits-4003).
	code, body = sys.do("GET", path+"?after=104&wait=5", "")
	first, _ := body["text"].(string)
	if code != http.StatusOK || body["source"] != "STORED" || body["truncated"] != true || body["next"] != "stored:1048576" || len(first) != 1<<20 || body["cut"] != false {
		t.Fatalf("stored: %d %v %v %v %d", code, body["source"], body["truncated"], body["next"], len(first))
	}
	code, body = sys.do("GET", path+"?after=stored:1048576", "")
	rest, _ := body["text"].(string)
	if code != http.StatusOK || body["truncated"] != false || body["next"] != "" || first+rest != whole {
		t.Fatalf("stored rest: %d %v %v %d", code, body["truncated"], body["next"], len(rest))
	}
	for _, after := range []string{"stored:", "stored:-1", "stored:x", "stored:01"} {
		if code, body = sys.do("GET", path+"?after="+after, ""); code != http.StatusBadRequest {
			t.Errorf("after %s: %d %v", after, code, body)
		}
	}
}

// qits-4763: a step's log is withheld for good. Ended, the step
// answers its stored log; running, a 503 that says why and never to ask again
// shortly; ended with none stored, a 410. A wait holds none of them.
func TestAWithheldStepLog(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	l := &heldLogs{}
	env.Deps.Checkout.System = l
	run := stepRun(t, env, requestID(t, env, body), "RUNNING", "lease-1")
	path := base + "/ci-rr-1/steps/" + itoa(run) + "/log"
	refused := func(name string, status int, problem, says string) {
		t.Helper()
		for _, query := range []string{"", "?wait=20", "?after=104&wait=20"} {
			l.mu.Lock()
			l.asks = 0
			l.mu.Unlock()
			code, body := sys.do("GET", path+query, "")
			msg, _ := body["message"].(string)
			if code != status || body["code"] != problem || !strings.Contains(msg, says) || strings.Contains(msg, "ask again") || l.asks != 1 {
				t.Fatalf("%s%s: %d %v, %d reads", name, query, code, body, l.asks)
			}
		}
	}

	// The step daemon withholds the log of a step that took a secret once
	// it restarted (qits-4763, qits-5338).
	l.set(system.LogPage{}, fmt.Errorf("%w: the step daemon of c1: %s", target.ErrLogWithheld, daemonproto.Withheld))
	refused("running", http.StatusServiceUnavailable, "LOG_UNAVAILABLE", "is withheld")

	if _, err := env.Deps.DB.Exec(context.Background(), `update release_step_run set state = 'FAILED' where id = $1`, run); err != nil {
		t.Fatal(err)
	}
	refused("never stored", http.StatusGone, "LOG_GONE", "cannot be read any more")

	if err := store.New(env.Deps.DB).SetStepLog(context.Background(), store.SetStepLogParams{StepRunID: run, Text: "kept\n", StoredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if code, body = sys.do("GET", path+"?after=104&wait=20", ""); code != http.StatusOK || body["source"] != "STORED" || body["text"] != "kept\n" {
		t.Fatalf("ended: %d %v", code, body)
	}

}

// qits-5602: the container of an ended step cannot be asked. Its kept
// log is a 200 and no INFO/WARN; with none kept it is the 503 that says to ask
// again, and an INFO (qits-5517).
func TestAnEndedStepsLogWhileItsContainerIsAway(t *testing.T) {
	env := testkit.Start(t)
	var logs syncBuffer
	env.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mux := http.NewServeMux()
	env.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	env.URL = srv.URL
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	l := &heldLogs{}
	env.Deps.Checkout.System = l
	l.set(system.LogPage{}, daemonhost.ErrNotConnected)
	run := stepRun(t, env, requestID(t, env, body), "SUCCEEDED", "lease-1")
	path := base + "/ci-rr-1/steps/" + itoa(run) + "/log"
	const warning = "a step's log could not be read"

	if code, body = sys.do("GET", path, ""); code != http.StatusServiceUnavailable || body["code"] != "LOG_UNAVAILABLE" ||
		!strings.Contains(body["message"].(string), "ask again shortly") {
		t.Fatalf("none kept: %d %v", code, body)
	}
	if got := logs.take(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, warning) || strings.Contains(got, "level=WARN") {
		t.Fatalf("none kept, logged: %s", got)
	}

	if err := store.New(env.Deps.DB).SetStepLog(context.Background(), store.SetStepLogParams{StepRunID: run, Text: "kept\n", StoredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "?after=104&wait=20"} {
		if code, body = sys.do("GET", path+query, ""); code != http.StatusOK || body["source"] != "STORED" || body["text"] != "kept\n" {
			t.Fatalf("kept%s: %d %v", query, code, body)
		}
	}
	if got := logs.take(); strings.Contains(got, "level=WARN") {
		t.Fatalf("kept, logged: %s", got)
	}
}

// syncBuffer is a log that is read while the service writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take answers what was logged since it was last asked.
func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}
