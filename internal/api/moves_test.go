package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A request's move on command (qits-3964), through the served API: one
// whose volume no node holds yet does not move, nor to a node qits-system
// does not know, nor where no other node has room.
func TestRelocateAPI(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := field(body, "request", "id").(string)
	path := base + "/ci-rr-1/relocate"
	code, body = sys.do("POST", path, "")
	if msg, _ := body["message"].(string); code != http.StatusConflict || body["code"] != "REQUEST_NOT_MOVABLE" || !strings.Contains(msg, "it holds no volume yet") {
		t.Fatalf("a request no node holds: %d %v", code, body)
	}
	if code, body = sys.do("POST", path, `{"target":`); code != http.StatusBadRequest {
		t.Fatalf("a body that is no JSON: %d %v", code, body)
	}
	if _, err := env.Deps.DB.Exec(context.Background(), `insert into release_volume (request_id, work_key, state, target_id, volume_name, due_at, created_at, updated_at)
		values ($1, 'rel-ci-rr-1', 'HELD', 't-1', 'v', $2, $2, $2)
		on conflict (request_id) do update set state = 'HELD', target_id = 't-1', volume_name = 'v'`, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, body = sys.do("POST", path, `{"target":"laptop"}`); code != http.StatusBadRequest || body["code"] != "NO_SUCH_NODE" {
		t.Fatalf("a node qits-system does not know: %d %v", code, body)
	}
	if code, body = sys.do("POST", path, `{"force":true}`); code != http.StatusConflict || body["code"] != "NO_ROOM" {
		t.Fatalf("no room elsewhere: %d %v", code, body)
	}
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")}
	if code, body = agent.do("POST", path, ""); code != http.StatusForbidden {
		t.Fatalf("another project's agent: %d %v", code, body)
	}
}
