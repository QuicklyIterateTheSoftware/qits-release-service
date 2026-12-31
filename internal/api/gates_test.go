package api_test

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// logs is qits-system's step log in a test: only LogPage is asked.
type logs struct {
	system.System
	page system.LogPage
	err  error
}

func (l *logs) LogPage(context.Context, string, string) (system.LogPage, error) { return l.page, l.err }

// A step run of request id in state, with a lease when lease is set.
func stepRun(t *testing.T, env *testkit.Env, id, state, lease string) int64 {
	t.Helper()
	ctx, now := context.Background(), time.Now()
	var wt int64
	if err := env.Deps.DB.QueryRow(ctx, `insert into release_worktree (request_id, kind, name, path, branch, state, updated_at)
		values ($1, 'FOLD', 'f-'||$2, '/workspace/f-'||$2, 'b', 'READY', $3) returning id`, id, state, now).Scan(&wt); err != nil {
		t.Fatal(err)
	}
	var leaseID *string
	if lease != "" {
		leaseID = &lease
	}
	var run int64
	if err := env.Deps.DB.QueryRow(ctx, `insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha,
		digest, state, lease_id, created_at, updated_at) values ($1, $2, 1, 1, 'build', 'build', 'repository', 'abc', 'd', $3, $4, $5, $5)
		returning id`, id, wt, state, leaseID, now).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// Approve, decline, eligibility, approvals, upstream overrides, the rerun
// and the step log answer in the Java envelopes.
func TestTheGateAPIs(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.SetFile("r1", ".config/qits/release-requests.yml", "manual-review: true\n")
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id, sha := requestID(t, env, body), field(body, "request", "mergedSha").(string)
	q := store.New(env.Deps.DB)
	if _, err := q.UpsertVerdict(context.Background(), store.UpsertVerdictParams{RequestID: id, Sha: sha, State: "GREEN", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := env.Deps.Requests.Evaluate(context.Background(), id); err != nil {
		t.Fatal(err)
	}

	if code, body = person.do("GET", base+"/ci-rr-1/approval-eligibility", ""); code != http.StatusOK ||
		field(body, "eligibility", "viewer") != "alice" || len(field(body, "eligibility", "eligibleRequirementIds").([]any)) != 1 {
		t.Fatalf("eligibility: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":`); code != http.StatusBadRequest {
		t.Fatalf("a bad body: %d %v", code, body)
	}
	// The kind is SHA or REQUEST (qits-4032); anything else is a 400.
	if code, body = person.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":"`+sha+`","kind":"FOLD"}`); code != http.StatusBadRequest {
		t.Fatalf("an unknown kind: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/decline", `{"mergedSha":"`+sha+`","kind":"REQUEST"}`); code != http.StatusBadRequest {
		t.Fatalf("a REQUEST decline: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":"`+sha+`","note":"ok","kind":"REQUEST"}`); code != http.StatusOK ||
		field(body, "request", "state") != "READY" || field(body, "request", "approvedBy") != "alice" {
		t.Fatalf("approve: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/decline", `{"mergedSha":"`+sha+`"}`); code != http.StatusConflict {
		t.Fatalf("decline of a READY request: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/decline", `{`); code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/approvals", ""); code != http.StatusOK || len(field(body, "approvals").([]any)) != 1 ||
		field(body, "approvals").([]any)[0].(map[string]any)["kind"] != "REQUEST" {
		t.Fatalf("approvals: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/upstream-overrides", `{"upstreamRequestId":"ci-rr-1"}`); code != http.StatusConflict {
		t.Fatalf("override: %d %v", code, body)
	}
	if code, body = person.do("POST", base+"/ci-rr-1/upstream-overrides", `[`); code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9/approvals", ""); code != http.StatusNotFound {
		t.Fatalf("%d %v", code, body)
	}

	// The rerun: QA of a fold not checked out is a 409; PUBLISH and DEPLOY
	// of a request that has not released are 409s; an unknown phase is a
	// 400.
	for phase, want := range map[string]int{"QA": http.StatusConflict, "publish": http.StatusConflict, "DEPLOY": http.StatusConflict, "x": http.StatusBadRequest} {
		if code, body = sys.do("POST", base+"/ci-rr-1/pipeline/"+phase+"/rerun", ""); code != want {
			t.Errorf("rerun %s: %d %v", phase, code, body)
		}
	}
	// The release's reads and the deploy hold.
	if code, body = sys.do("GET", base+"/ci-rr-1/artifacts", ""); code != http.StatusOK || body["detail"] != "Not released yet" {
		t.Errorf("artifacts: %d %v", code, body)
	}
	if code, body = person.do("PUT", base+"/ci-rr-1/deploy-hold", `{"reason":"x"}`); code != http.StatusBadRequest {
		t.Errorf("hold without hold: %d %v", code, body)
	}
	if code, body = person.do("PUT", base+"/ci-rr-1/deploy-hold", `[`); code != http.StatusBadRequest {
		t.Errorf("hold not JSON: %d %v", code, body)
	}
	if code, body = person.do("PUT", base+"/ci-rr-1/deploy-hold", `{"hold":true,"reason":"window"}`); code != http.StatusOK {
		t.Errorf("hold: %d %v", code, body)
	} else if req, _ := body["request"].(map[string]any); req["deployHold"] != true {
		t.Errorf("hold: %v", body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-9/pipeline/QA/rerun", ""); code != http.StatusNotFound {
		t.Fatalf("%d %v", code, body)
	}

	// The step log.
	l := &logs{page: system.LogPage{Text: "x Bearer qits_tok_abc\n", Next: "t1"}}
	env.Deps.Checkout.System = l
	run := stepRun(t, env, id, "RUNNING", "lease-1")
	path := base + "/ci-rr-1/steps/" + itoa(run) + "/log"
	if code, body = sys.do("GET", path, ""); code != http.StatusOK || body["source"] != "LEASE" || body["next"] != "t1" || body["text"] == "x Bearer qits_tok_abc\n" {
		t.Fatalf("log: %d %v", code, body)
	}
	if code, body = sys.do("GET", path+"?after=yesterday", ""); code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, body)
	}
	if code, body = sys.do("GET", path+"?after=-1", ""); code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, body)
	}
	// qits-3990: a command's log pages by byte offset; its next is the
	// after of the next page, to the last, as a lease's instant is.
	l.page = system.LogPage{Text: "two\n", Next: ""}
	for _, after := range []string{"262078", "2026-12-08T10:00:00.5Z"} {
		if code, body = sys.do("GET", path+"?after="+after, ""); code != http.StatusOK || body["text"] != "two\n" || body["next"] != "" {
			t.Fatalf("after %s: %d %v", after, code, body)
		}
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/steps/x/log", ""); code != http.StatusNotFound {
		t.Fatalf("%d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/steps/99999/log", ""); code != http.StatusNotFound {
		t.Fatalf("%d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9/steps/1/log", ""); code != http.StatusNotFound {
		t.Fatalf("%d %v", code, body)
	}
	l.err = errors.New("503")
	if code, body = sys.do("GET", path+"?after=2026-12-08T10:00:00Z", ""); code != http.StatusServiceUnavailable || body["code"] != "LOG_UNAVAILABLE" {
		t.Fatalf("%d %v", code, body)
	}
	queued := stepRun(t, env, id, "QUEUED", "")
	if code, body = sys.do("GET", base+"/ci-rr-1/steps/"+itoa(queued)+"/log", ""); code != http.StatusOK || body["text"] != "" {
		t.Fatalf("a queued step: %d %v", code, body)
	}
}

// A queued request has nothing to run again.
func TestRerunAQueuedRequest(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.SetFile("r1", ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	env.Githost.Push("r1", "ticket/qits-1")
	env.Githost.Push("r1", "ticket/qits-2")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code, body := sys.do("POST", base, `{"branch":"ticket/qits-2"}`); code != http.StatusOK || field(body, "request", "state") != "QUEUED" {
		t.Fatalf("%d %v", code, body)
	}
	if code, body := sys.do("POST", base+"/ci-rr-2/pipeline/QA/rerun", ""); code != http.StatusConflict {
		t.Fatalf("%d %v", code, body)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Pre-approval on a 0-requirement fold, SHA -> REQUEST upgrade, and DELETE .../approve
// revocation with audit fields on GET .../approvals (qits-6100).
func TestPreApproveUpgradeAndRevokeAPI(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
	otherAgent := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-agent-1", "context_kind": "workspace", "project": "p1", "git_refs": []string{"refs/heads/*"}}, "qits:agent")}

	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	sha := field(body, "request", "mergedSha").(string)
	if field(body, "request", "approvedKind") != nil {
		t.Fatalf("expected nil approvedKind before approval, got %v", field(body, "request", "approvedKind"))
	}

	// Revoke with no active approval -> 409.
	if code, body = person.do("DELETE", base+"/ci-rr-1/approve", ""); code != http.StatusConflict {
		t.Fatalf("revoke without approval: %d %v", code, body)
	}

	// Pre-approve SHA on 0-requirement fold -> 200, approvedKind=SHA, approvalState=NOT_REQUIRED.
	if code, body = person.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":"`+sha+`","kind":"SHA","note":"pre"}`); code != http.StatusOK ||
		field(body, "request", "approvedKind") != "SHA" || field(body, "request", "approvalState") != "NOT_REQUIRED" ||
		field(body, "request", "approvedBy") != "alice" {
		t.Fatalf("pre-approve SHA: %d %v", code, body)
	}

	// Upgrade SHA -> REQUEST -> 200, approvedKind=REQUEST.
	if code, body = person.do("POST", base+"/ci-rr-1/approve", `{"mergedSha":"`+sha+`","kind":"REQUEST"}`); code != http.StatusOK ||
		field(body, "request", "approvedKind") != "REQUEST" {
		t.Fatalf("upgrade REQUEST: %d %v", code, body)
	}

	// Non-admin agent cannot revoke alice's approvals -> 403.
	if code, body = otherAgent.do("DELETE", base+"/ci-rr-1/approve", ""); code != http.StatusForbidden {
		t.Fatalf("agent revoke person's approval: %d %v", code, body)
	}

	// Person revokes -> 200, approvedKind=nil, approvedBy=nil.
	if code, body = person.do("DELETE", base+"/ci-rr-1/approve", ""); code != http.StatusOK ||
		field(body, "request", "approvedKind") != nil || field(body, "request", "approvedBy") != nil {
		t.Fatalf("revoke: %d %v", code, body)
	}

	// GET .../approvals retains history with revokedAt and revokedBy populated.
	if code, body = sys.do("GET", base+"/ci-rr-1/approvals", ""); code != http.StatusOK {
		t.Fatalf("approvals: %d %v", code, body)
	}
	list := field(body, "approvals").([]any)
	if len(list) != 2 {
		t.Fatalf("want 2 history rows, got %d: %v", len(list), list)
	}
	for _, raw := range list {
		row := raw.(map[string]any)
		if row["revokedAt"] == nil || row["revokedBy"] != "alice" || row["revokedByAgentId"] != nil {
			t.Fatalf("expected revoked audit fields, got %v", row)
		}
	}

	// Unknown request -> 404.
	if code, body = person.do("DELETE", base+"/ci-rr-9/approve", ""); code != http.StatusNotFound {
		t.Fatalf("revoke unknown: %d %v", code, body)
	}
}
