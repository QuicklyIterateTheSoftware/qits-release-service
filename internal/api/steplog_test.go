package api_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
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
	id := field(body, "request", "id").(string)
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
