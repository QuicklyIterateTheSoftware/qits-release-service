package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A request's move on command (qits-3964), through the served API: one
// whose volume no node holds yet does not move, nor to a node qits-system
// does not know, nor where no other node has room.
// noRooms is a qits-system that does not answer.
type noRooms struct{ system.System }

func (noRooms) Room(context.Context, bool) ([]system.Room, error) {
	return nil, system.Unreachable("room")
}

func TestRelocateAPI(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := requestID(t, env, body)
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
	env.Deps.Checkout.System = noRooms{}
	if code, body = sys.do("POST", path, ""); code != http.StatusServiceUnavailable || body["code"] != "NODES_UNAVAILABLE" {
		t.Fatalf("while qits-system does not answer: %d %v", code, body)
	}
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")}
	if code, body = agent.do("POST", path, ""); code != http.StatusForbidden {
		t.Fatalf("another project's agent: %d %v", code, body)
	}
}

// A move past a node's bound (qits-4022): force with a node named is a
// person's or an admin agent's (qits-5558). An agent and the delivery desk of the request's project
// are refused it with the reason; without force they ask as before, and an
// admin is let through with force.
func TestOnlyAnAdminForcesAMoveToANodeByName(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := requestID(t, env, body)
	if _, err := env.Deps.DB.Exec(context.Background(), `insert into release_volume (request_id, work_key, state, target_id, volume_name, due_at, created_at, updated_at)
		values ($1, 'rel-ci-rr-1', 'HELD', 't-1', 'v', $2, $2, $2)
		on conflict (request_id) do update set state = 'HELD', target_id = 't-1', volume_name = 'v'`, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	path := base + "/ci-rr-1/relocate"
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-workspace-agent-1", "project": "p1", "context_kind": "workspace"}, "qits:agent")}
	desk := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "desk-p1", "project": "p1", "context_kind": "desk-delivery"}, "qits:agent", "qits:desk")}
	claimless := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "desk-p1", "context_kind": "desk-delivery"}, "qits:agent", "qits:desk")}
	person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
	for name, c := range map[string]client{"an agent": agent, "the desk": desk, "the desk without a claim": claimless, "a service": sys} {
		code, body := c.do("POST", path, `{"target":"laptop","force":true}`)
		if msg, _ := body["message"].(string); code != http.StatusForbidden || !strings.Contains(msg, "only a person's own sign-in or an admin agent may ask") {
			t.Fatalf("%s forces a move by name: %d %v", name, code, body)
		}
		// Without force it is asked as before: here no node has that name.
		if code, body = c.do("POST", path, `{"target":"laptop"}`); code != http.StatusBadRequest || body["code"] != "NO_SUCH_NODE" {
			t.Fatalf("%s moves by name without force: %d %v", name, code, body)
		}
	}
	for name, c := range map[string]client{"a person": person, "an admin agent": adminAgent(t, env, "p1"), "another project's admin agent": adminAgent(t, env, "p2")} {
		if code, body = c.do("POST", path, `{"target":"laptop","force":true}`); code != http.StatusBadRequest || body["code"] != "NO_SUCH_NODE" {
			t.Fatalf("%s forces a move by name: %d %v", name, code, body)
		}
	}
}
