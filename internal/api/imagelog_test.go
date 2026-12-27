package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// qits-5234: the log of a publish artifacts step that waits for an image is
// the image build's, held by wait like a step's own, and its cursor is the
// request's own.
func TestTheLogOfAnImageBuildIsReadAtTheWaitingStep(t *testing.T) {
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
	run := stepRun(t, env, id, "QUEUED", "")
	ctx := context.Background()
	if _, err := env.Deps.DB.Exec(ctx, `update release_step_run set phase = 'publish', step = 'publish artifacts', owner = 'platform' where id = $1`, run); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := env.Deps.DB.QueryRow(ctx, `select w.name from release_worktree w join release_step_run s on s.worktree_id = w.id where s.id = $1`, run).Scan(&name); err != nil {
		t.Fatal(err)
	}
	path := base + "/ci-rr-1/steps/" + itoa(run) + "/log"
	command := "imgr-00000000000000aa-6000"

	// No image builds yet: as before.
	if code, body = sys.do("GET", path, ""); code != http.StatusOK || body["text"] != "" || body["next"] != "" {
		t.Fatalf("no build: %d %v", code, body)
	}
	if err := store.New(env.Deps.DB).UpsertImageBuildLease(ctx, store.UpsertImageBuildLeaseParams{
		OwnerRef: "img-00000000000000aa", RequestID: id, Version: name, Generation: 1, Name: "qits/x", LeaseID: &command}); err != nil {
		t.Fatal(err)
	}
	l.set(system.LogPage{Text: "#1 one\n", Next: "7"}, nil)
	code, body = sys.do("GET", path, "")
	text, _ := body["text"].(string)
	if code != http.StatusOK || !strings.HasPrefix(text, "--- build of the image qits/x ") || !strings.HasSuffix(text, "\n#1 one\n") ||
		body["next"] != "image:"+command+":7" || body["source"] != "LEASE" || body["truncated"] != false {
		t.Fatalf("start: %d %v", code, body)
	}
	// Nothing new is held, then answered.
	l.set(system.LogPage{Next: "7"}, nil)
	go func() {
		time.Sleep(150 * time.Millisecond)
		l.set(system.LogPage{Text: "#2 two\n", Next: "14"}, nil)
	}()
	start := time.Now()
	if code, body = sys.do("GET", path+"?after=image:"+command+":7&wait=5", ""); code != http.StatusOK || body["text"] != "#2 two\n" || body["next"] != "image:"+command+":14" {
		t.Fatalf("held: %d %v", code, body)
	}
	if took := time.Since(start); took < 100*time.Millisecond || took > 4*time.Second {
		t.Fatalf("held for %v", took)
	}
	// qits-system away, and a log withheld: never an error.
	for code, err := range map[string]error{"TARGET_UNAVAILABLE": system.Refusal("read", http.StatusConflict, "TARGET_UNAVAILABLE"),
		"withheld": fmt.Errorf("%w: the step daemon of c1", target.ErrLogWithheld)} {
		l.set(system.LogPage{}, err)
		for _, query := range []string{"", "?after=image:" + command + ":7"} {
			status, body := sys.do("GET", path+query, "")
			if text, _ := body["text"].(string); status != http.StatusOK || body["source"] != "LEASE" ||
				code == "withheld" && !strings.Contains(text, "is withheld") {
				t.Fatalf("%s %s: %d %v", code, query, status, body)
			}
		}
	}

	// Another request's command, and what is no cursor.
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-other-service", ShortSlug: "other"})
	env.Githost.Push("r2", "ticket/qits-2")
	if code, body = sys.do("POST", strings.Replace(base, "r1", "r2", 1), `{"branch":"ticket/qits-2"}`); code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	foreign := "imgr-00000000000000bb-6000"
	if err := store.New(env.Deps.DB).UpsertImageBuildLease(ctx, store.UpsertImageBuildLeaseParams{
		OwnerRef: "img-00000000000000bb", RequestID: field(body, "request", "id").(string), Version: name, Generation: 1, Name: "qits/y", LeaseID: &foreign}); err != nil {
		t.Fatal(err)
	}
	l.set(system.LogPage{Text: "of another\n", Next: "11"}, nil)
	l.mu.Lock()
	l.asks = 0
	l.mu.Unlock()
	for _, after := range []string{"image:" + foreign + ":0", "image:" + foreign + ":0&wait=5", "image:" + command, "image:" + command + ":x", "image::1"} {
		if code, body = sys.do("GET", path+"?after="+after, ""); code != http.StatusBadRequest {
			t.Errorf("after %s: %d %v", after, code, body)
		}
	}
	if l.asks != 0 {
		t.Fatalf("a refused cursor read a log %d times", l.asks)
	}
}
