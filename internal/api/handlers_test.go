package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const base = "/release/api/repositories/r1/release-requests"

type client struct {
	t      *testing.T
	env    *testkit.Env
	bearer string
}

func (c client) do(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, c.env.URL+path, reader)
	req.Header.Set("Authorization", "Bearer "+c.bearer)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func field(m map[string]any, path ...string) any {
	var v any = m
	for _, p := range path {
		obj, _ := v.(map[string]any)
		v = obj[p]
	}
	return v
}

// The APIs answer in the Java envelopes, and read the caller off its bearer.
func TestTheAPIs(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	env.Githost.Push("r1", "ticket/qits-2")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}

	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1","priority":"HIGH"}`)
	if code != http.StatusOK || field(body, "request", "qualifiedId") != "ci-rr-1" || field(body, "placement", "outcome") != "CREATED" ||
		field(body, "request", "state") != "FOLDED" || field(body, "request", "priority") != "HIGH" {
		t.Fatalf("open: %d %v", code, body)
	}
	if p, _ := field(body, "request", "participants").([]any); len(p) != 1 || p[0] != "alice" {
		t.Fatalf("participants: %v", p)
	}

	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p1", "git_refs": []string{"refs/heads/ticket/qits-1"}}, "qits:agent")}
	if code, body = agent.do("POST", base+"/ci-rr-1/sources", `{"branch":"ticket/qits-2"}`); code != http.StatusForbidden {
		t.Fatalf("an agent's foreign branch: %d %v", code, body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-1/sources", `{"branch":"ticket/qits-2"}`); code != http.StatusOK || field(body, "placement", "outcome") != "JOINED" {
		t.Fatalf("join: %d %v", code, body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-1/sources/priority", `{"branch":"ticket/qits-2","priority":"LOW"}`); code != http.StatusOK || field(body, "request", "id") == nil {
		t.Fatalf("priority: %d %v", code, body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-1/sources/move", `{"branch":"ticket/qits-2","reason":"later"}`); code != http.StatusOK ||
		field(body, "from", "qualifiedId") != "ci-rr-1" || field(body, "to", "qualifiedId") != "ci-rr-2" {
		t.Fatalf("move: %d %v", code, body)
	}
	if code, body = sys.do("GET", base, ""); code != http.StatusOK || len(field(body, "requests").([]any)) != 2 {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"?state=bogus", ""); code != http.StatusBadRequest || body["message"] == nil {
		t.Fatalf("a bad state: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/CI-RR-2", ""); code != http.StatusOK || field(body, "request", "state") != "QUEUED" {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body = sys.do("GET", "/release/api/projects/qits/release-requests/ci-rr-1", ""); code != http.StatusOK || field(body, "request", "qualifiedId") != "ci-rr-1" {
		t.Fatalf("project get: %d %v", code, body)
	}
	if code, body = sys.do("GET", "/release/api/projects/p1/release-requests?state=all", ""); code != http.StatusOK || len(field(body, "requests").([]any)) != 2 {
		t.Fatalf("project list: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/commits", ""); code != http.StatusOK || len(field(body, "commits").([]any)) != 2 {
		t.Fatalf("commits: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes", ""); code != http.StatusOK || field(body, "total") != 1.0 || field(body, "base") == nil {
		t.Fatalf("changes: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes/diff?path=ticket-qits-1.txt", ""); code != http.StatusOK || field(body, "path") != "ticket-qits-1.txt" {
		t.Fatalf("diff: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes/diff", ""); code != http.StatusBadRequest {
		t.Fatalf("a diff without a path: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes/submodule?path=c/s", ""); code != http.StatusOK || field(body, "path") != "c/s" || field(body, "detail") == nil {
		t.Fatalf("submodule: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes/submodule/diff?path=c/s&file=f", ""); code != http.StatusOK || field(body, "path") != "f" {
		t.Fatalf("submodule diff: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-1/changes/submodule/diff?path=c/s", ""); code != http.StatusBadRequest {
		t.Fatalf("a submodule diff without a file: %d %v", code, body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-1/withdraw", ""); code != http.StatusOK || field(body, "request", "detail") != "Withdrawn by alice" {
		t.Fatalf("withdraw: %d %v", code, body)
	}
	if code, body = sys.do("POST", base, `{"branch":`); code != http.StatusBadRequest {
		t.Fatalf("a bad body: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9", ""); code != http.StatusNotFound || !strings.Contains(body["message"].(string), "ci-rr-9") {
		t.Fatalf("an unknown request: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-2/checkout", ""); code != http.StatusOK || body["volume"] != nil || len(body["worktrees"].([]any)) != 0 {
		t.Fatalf("a checkout not begun: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9/checkout", ""); code != http.StatusNotFound {
		t.Fatalf("the checkout of an unknown request: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9/steps", ""); code != http.StatusNotFound {
		t.Fatalf("the steps of an unknown request: %d %v", code, body)
	}
	ctx, q := context.Background(), store.New(env.Deps.DB)
	if _, err := q.EnsureVolumes(ctx, requests.OpenStates); err != nil {
		t.Fatal(err)
	}
	r2, err := q.GetRequestByQualifiedID(ctx, store.GetRequestByQualifiedIDParams{RepoID: "r1", QualifiedID: "ci-rr-2"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: r2.ID, Kind: "FOLD", Name: r2.FoldBranch, Path: "/workspace/fold", Branch: r2.FoldBranch, UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	run, err := q.InsertStepRun(ctx, store.InsertStepRunParams{RequestID: r2.ID, WorktreeID: w.ID, Generation: 1, Phase: "checkout", Step: "checkout",
		Owner: "platform", Sha: strings.Repeat("a", 40), Digest: "d", State: "QUEUED", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	// GET on the request shows its whole standing checkout: a step's lease
	// is not placed yet, so its memory and target are null.
	if code, body = sys.do("GET", base+"/ci-rr-2", ""); code != http.StatusOK || field(body, "request", "qualifiedId") != "ci-rr-2" ||
		field(body, "checkout", "volume", "workKey") != "rel-ci-rr-2" || len(field(body, "checkout", "worktrees").([]any)) != 1 ||
		len(field(body, "checkout", "steps").([]any)) != 1 {
		t.Fatalf("a request with its checkout: %d %v", code, body)
	}
	if step := field(body, "checkout", "steps").([]any)[0].(map[string]any); step["memoryMb"] != nil || step["targetId"] != nil || step["state"] != "QUEUED" {
		t.Fatalf("a step not placed yet: %v", step)
	}
	mb, target := int32(6000), "t-1"
	if err := q.SetStepMemory(ctx, store.SetStepMemoryParams{ID: run.ID, MemoryMb: &mb}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetStepTarget(ctx, store.SetStepTargetParams{ID: run.ID, TargetID: &target}); err != nil {
		t.Fatal(err)
	}
	if code, body = sys.do("GET", "/release/api/projects/p1/release-requests/ci-rr-2", ""); code != http.StatusOK {
		t.Fatalf("a project's request with its checkout: %d %v", code, body)
	}
	if step := field(body, "checkout", "steps").([]any)[0].(map[string]any); step["memoryMb"] != 6000.0 || step["targetId"] != "t-1" {
		t.Fatalf("a placed step: %v", step)
	}
	if code, body = sys.do("GET", "/release/api/projects/p1/release-requests/ci-rr-9", ""); code != http.StatusNotFound {
		t.Fatalf("a project's unknown request: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-2/checkout", ""); code != http.StatusOK || field(body, "volume", "workKey") != "rel-ci-rr-2" ||
		field(body, "volume", "state") != "COMMISSIONING" || len(body["worktrees"].([]any)) != 1 {
		t.Fatalf("checkout: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-2/steps", ""); code != http.StatusOK || len(body["steps"].([]any)) != 1 {
		t.Fatalf("steps: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-2/pipelines", ""); code != http.StatusOK || len(body["pipelines"].([]any)) != 0 {
		t.Fatalf("pipelines: %d %v", code, body)
	}
	if code, body = sys.do("GET", base+"/ci-rr-9/pipelines", ""); code != http.StatusNotFound {
		t.Fatalf("the pipelines of an unknown request: %d %v", code, body)
	}
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "no-slug"})
	if code, body = sys.do("POST", "/release/api/repositories/r2/release-requests", `{"branch":"ticket/qits-1"}`); code != http.StatusConflict || body["code"] != "NO_SHORT_SLUG" {
		t.Fatalf("no short slug: %d %v", code, body)
	}
}

// A githost that cannot be read is a 503, not a 500.
func TestAnUnreadableGithostIs503(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Requests.Githost.(*githost.Client).BaseURL = "http://127.0.0.1:9"
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	if code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`); code != http.StatusServiceUnavailable || body["code"] != "GITHOST_UNAVAILABLE" {
		t.Fatalf("%d %v", code, body)
	}
}

// The shadow run's reads: the pairs, newest first, filtered and limited,
// and their sum.
func TestTheShadowAPIs(t *testing.T) {
	env := testkit.Start(t)
	q := store.New(env.Deps.DB)
	for i, id := range []string{"j1", "j2"} {
		if err := q.InsertShadowPair(context.Background(), store.InsertShadowPairParams{
			JavaRequestID: id, RepoID: "r" + id[1:], ProjectID: "qits",
			JavaOpenedAt: time.Date(2026, 12, 8, 10, i, 0, 0, time.UTC), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	agent := client{t, env, env.Idp.Mint(t, "qits:agent")}
	code, body := agent.do("GET", "/release/api/shadow/requests", "")
	pairs, _ := body["pairs"].([]any)
	if code != http.StatusOK || len(pairs) != 2 || field(pairs[0].(map[string]any), "java", "id") != "j2" {
		t.Fatalf("%d %v", code, body)
	}
	first := pairs[0].(map[string]any)
	if _, ok := first["same"]; !ok || first["same"] != nil || field(first, "release", "id") != nil || first["openedAt"] != "2026-12-08T10:01:00Z" {
		t.Fatalf("%v", first)
	}
	for _, query := range []string{"?repoId=r1", "?limit=1", "?limit=5000&repoId=r1"} {
		if code, body = agent.do("GET", "/release/api/shadow/requests"+query, ""); code != http.StatusOK || len(body["pairs"].([]any)) != 1 {
			t.Fatalf("%s: %d %v", query, code, body)
		}
	}
	for _, query := range []string{"?limit=0", "?limit=x", "?limit=-1"} {
		if code, body = agent.do("GET", "/release/api/shadow/requests"+query, ""); code != http.StatusBadRequest || !strings.Contains(body["message"].(string), "limit") {
			t.Fatalf("%s: %d %v", query, code, body)
		}
	}
	code, body = agent.do("GET", "/release/api/shadow/summary", "")
	if code != http.StatusOK || body["pairs"] != float64(2) || body["bothVerdicts"] != float64(0) || field(body, "java", "medianSecondsToVerdict") != nil {
		t.Fatalf("%d %v", code, body)
	}
	if _, ok := body["releaseFirst"]; !ok {
		t.Fatalf("%v", body)
	}
}

// Archived repositories are refused with 409 REPOSITORY_ARCHIVED on open,
// dependency bump, join and move; non-archived repositories behave unchanged.
func TestArchivedRepositoryAPI(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Requests.Domain = "wohlben.eu"
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.AddRepository(testkit.Repo{ID: "r-arch", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-old-service", ShortSlug: "old", Archived: true})
	env.Githost.Push("r1", "ticket/qits-1")
	env.Githost.Push("r1", "ticket/qits-2")
	env.Githost.Push("r1", "ticket/qits-3")
	env.Githost.Push("r-arch", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}

	assertArchived := func(code int, body map[string]any, name string) {
		t.Helper()
		msg, _ := body["message"].(string)
		if code != http.StatusConflict || body["code"] != requests.RepositoryArchived || !strings.Contains(msg, name) {
			t.Fatalf("got %d %v, want 409 %s naming %q", code, body, requests.RepositoryArchived, name)
		}
	}

	code, body := sys.do("POST", "/release/api/repositories/r-arch/release-requests", `{"branch":"ticket/qits-1"}`)
	assertArchived(code, body, "qits-old-service")

	bumpBody := `{"branch":"main","changes":[{"ecosystem":"go","manifestPath":"go.mod","name":"qits.wohlben.eu/x","from":"v0.20261204.1","to":"v0.20261204.2"}]}`
	code, body = sys.do("POST", "/release/api/repositories/r-arch/release-requests", bumpBody)
	assertArchived(code, body, "qits-old-service")

	// Open and join work on a non-archived repository.
	if code, body = sys.do("POST", base, `{"branch":"ticket/qits-1"}`); code != http.StatusOK || field(body, "placement", "outcome") != "CREATED" {
		t.Fatalf("open active: %d %v", code, body)
	}
	if code, body = sys.do("POST", base+"/ci-rr-1/sources", `{"branch":"ticket/qits-2"}`); code != http.StatusOK || field(body, "placement", "outcome") != "JOINED" {
		t.Fatalf("join active: %d %v", code, body)
	}

	// Archive r1 and verify join, open, bump, and move are refused.
	env.Githost.SetArchived("r1", true)
	code, body = sys.do("POST", base+"/ci-rr-1/sources", `{"branch":"ticket/qits-3"}`)
	assertArchived(code, body, "qits-ci-service")
	code, body = sys.do("POST", base, `{"branch":"ticket/qits-3"}`)
	assertArchived(code, body, "qits-ci-service")
	code, body = sys.do("POST", base, bumpBody)
	assertArchived(code, body, "qits-ci-service")
	code, body = sys.do("POST", base+"/ci-rr-1/sources/move", `{"branch":"ticket/qits-2","reason":"later"}`)
	assertArchived(code, body, "qits-ci-service")
}
