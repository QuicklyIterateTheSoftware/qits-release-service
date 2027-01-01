package api_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/system"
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
	id := requestID(t, env, body)
	ctx := context.Background()
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	// The fold builds; a source's pipeline, from before qits-5504, ended; one
	// step of an older move of the source.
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
	// The request by its qualified id in any case, for the step that waits and
	// for those that ended, as on every other route.
	code, body = sys.do("GET", "/release/api/projects/qits/steps?request=CI-RR-1", "")
	if steps, _ := body["steps"].([]any); code != http.StatusOK || len(steps) != 3 {
		t.Fatalf("the request's steps: %d %v", code, body)
	}
	if code, body = sys.do("GET", "/release/api/projects/p1/steps/1", ""); code != http.StatusOK || field(body, "step", "requestQualifiedId") != "ci-rr-1" {
		t.Fatalf("one step: %d %v", code, body)
	}
	// - is any project, for a step that waits and for one that ended.
	for _, n := range []string{"1", "2"} {
		if code, body = sys.do("GET", "/release/api/projects/-/steps/"+n, ""); code != http.StatusOK || field(body, "step", "requestQualifiedId") != "ci-rr-1" ||
			field(body, "step", "projectSlug") != "qits" {
			t.Fatalf("step %s of any project: %d %v", n, code, body)
		}
	}
	for _, missing := range []string{"/release/api/projects/p1/steps/999", "/release/api/projects/p1/steps/x", "/release/api/projects/other/steps/1",
		"/release/api/projects/-/steps", "/release/api/projects/-/release-requests", "/release/api/projects/-/release-requests/ci-rr-1"} {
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

	// Rerun: an older move is refused, and so is a source's step: a request has
	// no worktree for a branch any more (qits-5504).
	code, body = sys.do("POST", fmt.Sprintf(path, 3)+"rerun", "")
	if msg, _ := body["message"].(string); code != http.StatusConflict || !strings.Contains(msg, "older move") {
		t.Fatalf("rerun of an older move: %d %v", code, body)
	}
	code, body = sys.do("POST", fmt.Sprintf(path, 2)+"rerun", "")
	if msg, _ := body["message"].(string); code != http.StatusConflict || body["code"] != "STEP_NOT_RERUNNABLE" ||
		!strings.Contains(msg, "it ran in a worktree of the branch ticket/qits-1") {
		t.Fatalf("rerun of a source's step: %d %v", code, body)
	}
	var generation int
	if err := env.Deps.DB.QueryRow(ctx, `select generation from release_worktree where id = 902`).Scan(&generation); err != nil || generation != 2 {
		t.Fatalf("the source's worktree moved to %d: %v", generation, err)
	}

	// A caller of another project is refused before anything is read.
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")}
	// The step alone names its request; the project's name and rights still count.
	const alone = "/release/api/repositories/-/release-requests/-/steps/"
	if code, body = sys.do("POST", alone+"1/cancel", ""); code != http.StatusConflict {
		t.Fatalf("cancel by the step alone: %d %v", code, body)
	}
	for _, unknown := range []string{"999/cancel", "x/cancel", "1/cancel?project=00000000-0000-4000-8000-0000000000ff"} {
		if code, body = sys.do("POST", alone+unknown, ""); code != http.StatusNotFound || body["code"] != "NO_SUCH_STEP_RUN" {
			t.Fatalf("%s: %d %v", unknown, code, body)
		}
	}
	if code, body = agent.do("POST", alone+"2/cancel", ""); code != http.StatusForbidden {
		t.Fatalf("an agent of another project, by the step alone: %d %v", code, body)
	}
	if code, body = agent.do("POST", fmt.Sprintf(path, 2)+"cancel", ""); code != http.StatusForbidden {
		t.Fatalf("another project's agent: %d %v", code, body)
	}
}

type preparersFunc func() ([]system.Preparer, error)

func (f preparersFunc) Preparers(context.Context) ([]system.Preparer, error) { return f() }

// The release preparers (qits-4253): the step reads' roles, 503 while
// qits-system cannot be read, and an empty list only when there is none.
func TestPreparersAPI(t *testing.T) {
	env := testkit.Start(t)
	var logs syncBuffer
	env.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mux := http.NewServeMux()
	env.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	env.URL = srv.URL
	const path = "/release/api/preparers"
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")}
	read := func(got []system.Preparer, err error) (int, map[string]any) {
		env.Deps.Requests.Queue = &queue.Reader{DB: env.Deps.DB, Preparers: preparersFunc(func() ([]system.Preparer, error) { return got, err })}
		return agent.do("GET", path, "")
	}
	if code, body := read(nil, errors.New("qits-system: 503")); code != http.StatusServiceUnavailable || body["code"] != "PREPARERS_UNAVAILABLE" {
		t.Errorf("qits-system is down: %d %v", code, body)
	}
	if got := logs.take(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "the release preparers could not be read") || strings.Contains(got, "level=WARN") {
		t.Errorf("qits-system down log: %s", got)
	}
	code, body := read(nil, nil)
	if list, ok := body["preparers"].([]any); code != http.StatusOK || !ok || len(list) != 0 {
		t.Errorf("no preparer: %d %v", code, body)
	}
	code, body = read([]system.Preparer{{LeaseID: "l1", TargetID: "t1", State: system.Running}}, nil)
	list, _ := body["preparers"].([]any)
	if code != http.StatusOK || len(list) != 1 {
		t.Fatalf("one preparer: %d %v", code, body)
	}
	p := list[0].(map[string]any)
	if commands, ok := p["commands"].([]any); !ok || len(commands) != 0 || p["lastCommand"] != nil || p["targetName"] != nil || p["leaseId"] != "l1" {
		t.Errorf("an idle preparer %v", p)
	}
	desk := client{t, env, env.Idp.MintWith(t, nil, "qits:desk")}
	if code, body := desk.do("GET", path, ""); code != http.StatusForbidden {
		t.Errorf("the desk: %d %v", code, body)
	}
}

type nodesFunc func() ([]system.Node, error)

func (f nodesFunc) Nodes(context.Context) ([]system.Node, error) { return f() }

// The nodes for releases (qits-5764): a service reads them with qits:system, and 503
// says that they cannot be read, never an empty list.
func TestReleaseNodesAPI(t *testing.T) {
	env := testkit.Start(t)
	const path = "/release/api/nodes"
	service := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "dev-qits-maintenance"}, "qits:system")}
	nodes := nodehometest.New()
	nodes.Node("t1", "laptop", 20000)
	read := func(got []system.Node, err error) (int, map[string]any) {
		listed := map[string]bool{}
		for _, n := range got {
			listed[n.ID] = true
		}
		env.Deps.Requests.Queue = &queue.Reader{DB: env.Deps.DB, Nodes: nodesFunc(func() ([]system.Node, error) { return got, err }),
			Containers: &room.Containers{API: nodes, Service: func(context.Context) (string, error) { return nodehometest.Service, nil },
				Placed: func(context.Context) (room.Placed, error) {
					return room.Placed{Listed: listed, HeldMB: map[string][]int{"t1": {4000}}}, nil
				}}}
		return service.do("GET", path, "")
	}
	if code, body := read(nil, errors.New("503")); code != http.StatusServiceUnavailable || body["code"] != "NODES_UNAVAILABLE" {
		t.Errorf("the nodes cannot be read: %d %v", code, body)
	}
	code, body := read(nil, nil)
	if list, ok := body["nodes"].([]any); code != http.StatusOK || !ok || len(list) != 0 {
		t.Errorf("no node: %d %v", code, body)
	}
	code, body = read([]system.Node{{ID: "t1", Name: "laptop"}}, nil)
	list, _ := body["nodes"].([]any)
	if code != http.StatusOK || len(list) != 1 || body["typicalMb"] != 4000.0 || body["beginMb"] != 2048.0 {
		t.Fatalf("one node: %d %v", code, body)
	}
	if n := list[0].(map[string]any); n["node"] != "laptop" || n["takesRequests"] != true || n["fits"] != 2.0 || n["freeMb"] != 20000.0 || n["running"] != 1.0 || n["atMost"] != 6.0 || n["reason"] != nil {
		t.Errorf("the node %v", n)
	}
	if code, body := (client{t, env, env.Idp.MintWith(t, nil, "qits:desk")}).do("GET", path, ""); code != http.StatusForbidden {
		t.Errorf("the desk: %d %v", code, body)
	}
}

// Per-repository historical build memory (qits-6127): readable by qits:system,
// refused to qits:desk, and returns 503 when it cannot be read.
func TestRepositoryBuildMemoryAPI(t *testing.T) {
	env := testkit.Start(t)
	const path = "/release/api/build-memory"
	service := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "dev-qits-maintenance"}, "qits:system")}

	code, body := service.do("GET", path, "")
	if list, ok := body["repositories"].([]any); code != http.StatusOK || !ok || len(list) != 0 || body["typicalMb"] != 4000.0 {
		t.Fatalf("empty build memory: %d %v", code, body)
	}

	if code, body := (client{t, env, env.Idp.MintWith(t, nil, "qits:desk")}).do("GET", path, ""); code != http.StatusForbidden {
		t.Errorf("the desk: %d %v", code, body)
	}

	// Nil DB simulates an unreadable store -> 503 BUILD_MEMORY_UNAVAILABLE.
	env.Deps.Requests.Queue = &queue.Reader{}
	if code, body := service.do("GET", path, ""); code != http.StatusServiceUnavailable || body["code"] != "BUILD_MEMORY_UNAVAILABLE" {
		t.Errorf("unavailable: %d %v", code, body)
	}
}

// A 404 that says the release request or the step run is not there has a code beside its message
// (qits-4385); a 404 of anything else does not have those codes.
func TestAMissingRequestOrStepRunIsNamedByItsCode(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := requestID(t, env, body)
	const project = "/release/api/projects/p1"
	for _, tc := range []struct{ method, path, code, message string }{
		{"GET", project + "/release-requests/ci-rr-99", "NO_SUCH_RELEASE_REQUEST", "No release request ci-rr-99 in project p1."},
		{"GET", base + "/ci-rr-99", "NO_SUCH_RELEASE_REQUEST", "No release request ci-rr-99 in repository r1."},
		{"POST", base + "/ci-rr-99/withdraw", "NO_SUCH_RELEASE_REQUEST", "No release request ci-rr-99 in repository r1."},
		{"GET", project + "/steps/99", "NO_SUCH_STEP_RUN", "No step run 99 here."},
		{"GET", "/release/api/projects/-/steps/99", "NO_SUCH_STEP_RUN", "No step run 99 here."},
		{"GET", project + "/steps/none", "NO_SUCH_STEP_RUN", "No step run none here."},
		{"POST", base + "/" + id + "/steps/99/cancel", "NO_SUCH_STEP_RUN", "No step run 99 here."},
		{"POST", base + "/" + id + "/steps/99/rerun", "NO_SUCH_STEP_RUN", "No step run 99 here."},
		{"GET", base + "/" + id + "/steps/99/log", "NO_SUCH_STEP_RUN", "No step run 99 in ci-rr-1."},
		{"GET", base + "/" + id + "/steps/none/log", "NO_SUCH_STEP_RUN", "No step run none in ci-rr-1."},
	} {
		code, body := sys.do(tc.method, tc.path, "")
		if code != http.StatusNotFound || len(body) != 2 || body["code"] != tc.code || body["message"] != tc.message {
			t.Errorf("%s %s = %d %v, want 404 %s %q", tc.method, tc.path, code, body, tc.code, tc.message)
		}
	}
	if code, body := sys.do("GET", "/release/api/nothing", ""); code != http.StatusNotFound || body["code"] != nil {
		t.Errorf("a path that is no route = %d %v, want no code", code, body)
	}
}

// A stored state the API document lacks is answered as it is stored
// (qits-5217): after a rollback to this version a newer one's state must not
// make a 500 of the request, or of the whole list of steps it is in.
func TestAStateTheDocumentLacksIsHandedOn(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"refs/heads/ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id := requestID(t, env, body)
	for _, sql := range []string{
		`update release_request set state = 'NAPPING' where id = $1`,
		`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
			values (901, $1, 'FOLD', 'rel/ci-rr-1/fold', '/workspace/fold', 'rel/ci-rr-1/fold', 'sha', 1, 1, 'BUILD', now())`,
		`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state,
			attempt, created_at, updated_at) values (1, $1, 901, 1, 0, 'build', 'test', 'archetype', 'sha', 'd', 'QUEUED', 1, now(), now())`,
	} {
		if _, err := env.Deps.DB.Exec(context.Background(), sql, id); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}

	for _, path := range []string{base + "/" + id, "/release/api/projects/p1/release-requests/ci-rr-1"} {
		if code, body := sys.do("GET", path, ""); code != http.StatusOK || field(body, "request", "state") != "NAPPING" {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}
	code, body = sys.do("GET", "/release/api/projects/p1/steps", "")
	steps, _ := body["steps"].([]any)
	if code != http.StatusOK || len(steps) != 1 || steps[0].(map[string]any)["requestState"] != "NAPPING" {
		t.Errorf("the project's steps: %d %v", code, body)
	}
	for _, list := range []string{base, "/release/api/projects/p1/release-requests"} {
		if code, body := sys.do("GET", list+"?state=all", ""); code != http.StatusOK {
			t.Errorf("%s: %d %v", list, code, body)
		}
	}
}
