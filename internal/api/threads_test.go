package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The review threads' routes (qits-3639) end to end: start, list, reply,
// edit, resolve, and approve refused with THREADS_UNRESOLVED in the coded
// refusal's shape.
func TestTheThreadAPIs(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.SetFile("r1", "a.go", "package a\n\nfunc A() {}\n")
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	alice := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-workspace-agent-1", "project": "p1", "context_kind": "workspace"},
		"qits:agent")}
	other := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-workspace-agent-2", "project": "p1", "context_kind": "workspace"},
		"qits:agent")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id, sha := field(body, "request", "id").(string), field(body, "request", "mergedSha").(string)
	if _, err := store.New(env.Deps.DB).UpsertVerdict(context.Background(), store.UpsertVerdictParams{RequestID: id, Sha: sha, State: "GREEN",
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// qits:system is no approver role: the threads are people's and agents'.
	if code, _ := sys.do("GET", base+"/ci-rr-1/threads", ""); code != http.StatusOK {
		t.Fatalf("system: %d", code)
	}
	if code, body = agent.do("POST", base+"/ci-rr-1/threads", `{"body":"Why?","anchor":{"path":"a.go","lineStart":3}}`); code != http.StatusCreated ||
		field(body, "startedBy") != "tok-workspace-agent-1" || field(body, "anchor", "path") != "a.go" || field(body, "anchor", "lineEnd") != 3.0 ||
		field(body, "original", "sha") != sha || field(body, "resolved") != false {
		t.Fatalf("start: %d %v", code, body)
	}
	thread := field(body, "id").(string)
	comment := body["comments"].([]any)[0].(map[string]any)["id"].(string)
	if code, body = agent.do("POST", base+"/ci-rr-1/threads", `{"body":"x","anchor":{"path":"a.go","lineStart":4}}`); code != http.StatusBadRequest {
		t.Fatalf("lines out of the file: %d %v", code, body)
	}
	if code, body = alice.do("GET", base+"/ci-rr-1/threads", ""); code != http.StatusOK || len(body["threads"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body = alice.do("GET", base+"/ci-rr-1/threads", ""); code != http.StatusOK || len(body["threads"].([]any)) != 0 {
		t.Fatalf("list again: %d %v", code, body)
	}
	if code, body = alice.do("GET", base+"/ci-rr-1/threads?includeRead=true", ""); code != http.StatusOK || len(body["threads"].([]any)) != 1 {
		t.Fatalf("list with read: %d %v", code, body)
	}
	if code, _ = alice.do("GET", base+"/ci-rr-1/threads?includeRead=maybe", ""); code != http.StatusBadRequest {
		t.Fatalf("a bad includeRead: %d", code)
	}
	if code, body = alice.do("POST", base+"/ci-rr-1/threads/"+thread+"/comments", `{"body":"Because."}`); code != http.StatusCreated ||
		field(body, "author") != "alice" || field(body, "revision") != 1.0 {
		t.Fatalf("reply: %d %v", code, body)
	}
	if code, _ = alice.do("PATCH", base+"/ci-rr-1/threads/"+thread+"/comments/"+comment, `{"body":"mine now"}`); code != http.StatusForbidden {
		t.Fatalf("an edit by another: %d", code)
	}
	if code, body = agent.do("PATCH", base+"/ci-rr-1/threads/"+thread+"/comments/"+comment, `{"body":"Why, really?"}`); code != http.StatusOK ||
		field(body, "revision") != 2.0 || field(body, "editedAt") == nil {
		t.Fatalf("edit: %d %v", code, body)
	}

	code, body = alice.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":"`+sha+`"}`)
	if code != http.StatusConflict || field(body, "error") != "THREADS_UNRESOLVED" || !strings.Contains(field(body, "message").(string), thread) {
		t.Fatalf("approve: %d %v", code, body)
	}
	if code, body = alice.do("GET", base+"/ci-rr-1/approval-eligibility", ""); code != http.StatusOK ||
		len(field(body, "eligibility", "unresolvedThreads").([]any)) != 1 {
		t.Fatalf("eligibility: %d %v", code, body)
	}
	if code, _ = other.do("PUT", base+"/ci-rr-1/threads/"+thread+"/resolved", `{"resolved":true}`); code != http.StatusForbidden {
		t.Fatalf("resolved by another agent: %d", code)
	}
	if code, _ = agent.do("PUT", base+"/ci-rr-1/threads/"+thread+"/resolved", `{}`); code != http.StatusBadRequest {
		t.Fatalf("no resolved: %d", code)
	}
	if code, body = agent.do("PUT", base+"/ci-rr-1/threads/"+thread+"/resolved", `{"resolved":true}`); code != http.StatusOK ||
		field(body, "resolved") != true || field(body, "resolvedBy") != "tok-workspace-agent-1" {
		t.Fatalf("resolve: %d %v", code, body)
	}
	if code, body = alice.do("GET", base+"/ci-rr-1", ""); code != http.StatusOK || field(body, "request", "state") != "READY" {
		t.Fatalf("after the last resolve: %d %v", code, body)
	}
	if code, _ = alice.do("PUT", base+"/ci-rr-1/threads/no-such/resolved", `{"resolved":true}`); code != http.StatusNotFound {
		t.Fatalf("no thread: %d", code)
	}
}
