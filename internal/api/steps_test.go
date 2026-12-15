package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The project's steps and one step's cancel and rerun (qits-3953), through
// the served API.
func TestStepAPIs(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := field(body, "request", "id").(string)
	ctx := context.Background()
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	// The fold builds; the source's pipeline ended; one step of an older
	// move of the source.
	exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
		values (901, $1, 'FOLD', 'rel/ci-rr-1/fold', '/workspace/fold', 'rel/ci-rr-1/fold', 'sha', 1, 1, 'BUILD', $2),
		       (902, $1, 'SOURCE', 'ticket/qits-1', '/workspace/src/t', 'ticket/qits-1', 'sha', 2, 2, 'READY', $2)`, id, at)
	step := func(sid, worktree, generation, position int, name, state string) {
		exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state,
			attempt, created_at, updated_at) values ($1, $2, $3, $4, $5, 'build', $6, 'archetype', 'sha', 'd', $7, 1, $8, $8)`,
			sid, id, worktree, generation, position, name, state, at)
	}
	step(1, 901, 1, 0, "test", "QUEUED")
	step(2, 902, 2, 0, "checkout", "SUCCEEDED")
	step(3, 902, 1, 0, "checkout", "SUCCEEDED")

	for _, q := range []string{"?state=BUSY", "?limit=0", "?limit=many"} {
		if code, body := sys.do("GET", "/release/api/projects/p1/steps"+q, ""); code != http.StatusBadRequest {
			t.Errorf("%s: %d %v", q, code, body)
		}
	}
	code, body = sys.do("GET", "/release/api/projects/qits/steps?repository=qits-ci-service", "")
	steps, _ := body["steps"].([]any)
	if code != http.StatusOK || len(steps) != 3 || field(steps[0].(map[string]any), "queue", "group") != "WAITING" {
		t.Fatalf("the project's steps: %d %v", code, body)
	}
	if code, body = sys.do("GET", "/release/api/projects/p1/steps/1", ""); code != http.StatusOK || field(body, "step", "requestQualifiedId") != "ci-rr-1" {
		t.Fatalf("one step: %d %v", code, body)
	}
	for _, missing := range []string{"/release/api/projects/p1/steps/999", "/release/api/projects/p1/steps/x", "/release/api/projects/other/steps/1"} {
		if code, body := sys.do("GET", missing, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d %v", missing, code, body)
		}
	}

	// Cancel the fold's waiting step: it fails, with who and why.
	path := fmt.Sprintf("%s/%s/steps/%%d/", base, "ci-rr-1")
	code, body = sys.do("POST", fmt.Sprintf(path, 1)+"cancel", `{"reason":"it blocks a hotfix"}`)
	if code != http.StatusOK || field(body, "step", "state") != "FAILED" || field(body, "step", "failure") != "CANCELLED" ||
		field(body, "step", "detail") != "Cancelled by alice: it blocks a hotfix." {
		t.Fatalf("cancel: %d %v", code, body)
	}
	code, body = sys.do("POST", fmt.Sprintf(path, 1)+"cancel", "")
	if msg, _ := body["message"].(string); code != http.StatusConflict || body["code"] != "STEP_NOT_CANCELLABLE" ||
		msg != "Step 1 of ci-rr-1 is not cancelled: it ended already (FAILED)." {
		t.Fatalf("cancel again: %d %v", code, body)
	}
	if code, body = sys.do("POST", fmt.Sprintf(path, 999)+"cancel", ""); code != http.StatusNotFound {
		t.Fatalf("cancel of no step: %d %v", code, body)
	}

	// Rerun: an older move is refused; the source's ended pipeline runs again.
	code, body = sys.do("POST", fmt.Sprintf(path, 3)+"rerun", "")
	if msg, _ := body["message"].(string); code != http.StatusConflict || !strings.Contains(msg, "older move") {
		t.Fatalf("rerun of an older move: %d %v", code, body)
	}
	code, body = sys.do("POST", fmt.Sprintf(path, 2)+"rerun", "")
	if code != http.StatusOK || body["scope"] != "SOURCE" {
		t.Fatalf("rerun of a source's step: %d %v", code, body)
	}
	var generation int
	if err := env.Deps.DB.QueryRow(ctx, `select generation from release_worktree where id = 902`).Scan(&generation); err != nil || generation != 3 {
		t.Fatalf("the source's worktree moved to %d: %v", generation, err)
	}
	// Moved, it runs: a second rerun is refused.
	code, body = sys.do("POST", fmt.Sprintf(path, 2)+"rerun", "")
	if code != http.StatusConflict {
		t.Fatalf("rerun of an older move after the rerun: %d %v", code, body)
	}

	// A caller of another project is refused before anything is read.
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")}
	if code, body = agent.do("POST", fmt.Sprintf(path, 2)+"cancel", ""); code != http.StatusForbidden {
		t.Fatalf("another project's agent: %d %v", code, body)
	}
}
