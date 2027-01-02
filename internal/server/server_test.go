package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func get(t *testing.T, url, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// The API is behind the guard; health and the OpenAPI document are open.
func TestServer(t *testing.T) {
	idp := testkit.NewIdp(t)
	d := &app.Deps{Auth: idp.Validator(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var probes health.Registry
	ready := errors.New("database down")
	probes.AddReadiness("database", func(context.Context) error { return ready })
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)
	base := srv.URL + "/release"

	status, body := get(t, base+"/q/health/started", "")
	var h health.Response
	if status != 200 || json.Unmarshal([]byte(body), &h) != nil || h.Status != health.Up {
		t.Errorf("started: %d %s", status, body)
	}
	if status, body := get(t, base+"/q/health/ready", ""); status != http.StatusServiceUnavailable || !strings.Contains(body, "database") {
		t.Errorf("ready with the database down: %d %s", status, body)
	}
	ready = nil
	if status, _ := get(t, base+"/q/health/ready", ""); status != 200 {
		t.Errorf("ready: %d", status)
	}
	if status, body := get(t, base+"/q/openapi", ""); status != 200 || !strings.Contains(body, "/release/api") {
		t.Errorf("openapi: %d %.80s", status, body)
	}

	list := base + "/api/repositories/r1/release-requests"
	if status, _ := get(t, list, ""); status != http.StatusUnauthorized {
		t.Errorf("no bearer: %d", status)
	}
	if status, _ := get(t, list, idp.Mint(t, "qits:nobody")); status != http.StatusForbidden {
		t.Errorf("wrong role: %d", status)
	}
	if status, _ := get(t, srv.URL+"/release/nothing", ""); status != http.StatusNotFound {
		t.Errorf("an unknown path: %d", status)
	}
}

// recorder is a Mux that keeps the patterns registered on it.
type recorder struct{ patterns []string }

func (r *recorder) Handle(p string, _ http.Handler) { r.patterns = append(r.patterns, p) }
func (r *recorder) HandleFunc(p string, _ func(http.ResponseWriter, *http.Request)) {
	r.patterns = append(r.patterns, p)
}

// Register puts every operation, and the /release/q tree, on the
// mux it is given: what the OpenAPI check reads.
func TestRegister(t *testing.T) {
	idp := testkit.NewIdp(t)
	var rec recorder
	server.Register(&rec, &app.Deps{Auth: idp.Validator()}, &health.Registry{})
	// Health, the step daemon's door, the operations with roles, and the two
	// step-nonce doors (putStepReport, getReleaseCommitFiles), which have none.
	want := 4 + len(api.Routes)
	if len(rec.patterns) != want || rec.patterns[0] != "/release/q/" {
		t.Errorf("%d patterns, want %d: %v", len(rec.patterns), want, rec.patterns[:3])
	}
}

func TestMain(m *testing.M) { testkit.Main(m) }

// The served routes answer.
func TestServerServes(t *testing.T) {
	env := testkit.Start(t)
	admin := env.Idp.Mint(t, "qits:admin")
	status, body := get(t, env.URL+"/release/api/projects/00000000-0000-4000-8000-000000000001/release-requests", admin)
	if status != http.StatusOK {
		t.Errorf("a served route: %d %s", status, body)
	}
	if status, body := get(t, env.URL+"/release/api/branch-deliveries?branch=x", admin); status != http.StatusOK {
		t.Errorf("branch-deliveries route: %d %s", status, body)
	}
}

// No write reaches a request of another project for a caller bound to its
// own: an agent's token and the delivery desk's, each of project p2, on a
// request of p1 (or, for a project route, on p1 itself). Every implemented
// write route is walked. The one way in is an agent's own branch
// (qits-5047), and it opens the routes listed here and no other.
func TestNoWriteReachesAnotherProject(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	env.Githost.Push("r1", "ticket/qits-2")
	a, err := env.Deps.Requests.Open(context.Background(), "r1", "ticket/qits-1", "", requests.Caller{Principal: "t", Roles: []string{"qits:system"}})
	if err != nil {
		t.Fatal(err)
	}
	refs := []string{"refs/heads/ticket/*"}
	const guest = "agent with a branch on the request"
	guestMay := map[string]bool{}
	for _, tail := range []string{"", "/{requestId}/sources", "/{requestId}/withdraw", "/{requestId}/pipeline/{phase}/rerun",
		"/{requestId}/steps/{stepRunId}/rerun", "/{requestId}/automations/{kind}/runs"} {
		guestMay["POST /release/api/repositories/{repoId}/release-requests"+tail] = true
	}
	callers := map[string]string{
		"agent":                   env.Idp.MintWith(t, map[string]any{"project": "p2", "context_kind": "workspace", "git_refs": []string{"refs/heads/ticket/names-1"}}, "qits:agent"),
		guest:                     env.Idp.MintWith(t, map[string]any{"project": "p2", "context_kind": "workspace", "git_refs": refs}, "qits:agent"),
		"agent without a project": env.Idp.MintWith(t, map[string]any{"context_kind": "workspace", "git_refs": []string{"refs/heads/ticket/names-1"}}, "qits:agent"),
		"desk": env.Idp.MintWith(t, map[string]any{"project": "p2", "context_kind": "desk-delivery", "git_refs": refs},
			"qits:agent", "qits:desk", "qits:desk-admin"),
	}
	body := `{"branch":"ticket/qits-2","mergedSha":"` + *a.Request.MergedSha + `","upstreamRequestId":"` + a.Request.ID +
		`","reason":"r","priority":"HIGH","note":"n","toRequestId":"new","foldSha":"` + *a.Request.MergedSha + `","hold":true}`
	n := 0
	writes := map[string]bool{}
	for _, r := range api.Routes {
		pattern, method, path := r.Pattern(), r.Method, r.Path
		if method == http.MethodGet || strings.Contains(path, "/signing-keys/") {
			continue
		}
		n++
		writes[pattern] = true
		// Each phase of the rerun is its own write: QA, PUBLISH, DEPLOY.
		for _, phase := range []string{"QA", "PUBLISH", "DEPLOY"} {
			path := strings.NewReplacer("{repoId}", "r1", "{requestId}", a.Request.ID, "{projectId}", "p1", "{phase}", phase, "{kind}", "entity-diagram").Replace(path)
			if phase != "QA" && !strings.Contains(pattern, "{phase}") {
				continue
			}
			for who, bearer := range callers {
				if who == guest && guestMay[pattern] {
					continue
				}
				req, _ := http.NewRequest(method, env.URL+path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+bearer)
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusForbidden {
					t.Errorf("%s (%s) as the %s of p2: %d %s", pattern, phase, who, res.StatusCode, b)
				}
			}
		}
	}
	// qits-3378 adds two: regenerate a kind, waive the automations;
	// qits-3379 the deploy hold (and the PUBLISH and DEPLOY reruns above);
	// qits-3639 four: start a thread, reply, edit, resolve; qits-3953 two:
	// a step's cancel and rerun; qits-3964 one: relocate; qits-3721 two on
	// the project's parity (p1, the request's project): file a ticket,
	// ignore an entry; qits-5760 two: a node's image builder on and off.
	// qits-5342 one: the list of nodes at nodes-control; qits-6100 one:
	// revoke approval.
	for pattern := range guestMay {
		if !writes[pattern] {
			t.Errorf("%s is no write route", pattern)
		}
	}
	if n != 25 {
		t.Errorf("%d write routes, want 25", n)
	}
}

// An agent's token without a project claim, through the real checks of a
// bearer: it acts on the request that carries a branch of its items, and any
// other token without the claim is refused (qits-5427).
func TestAnAgentWithoutAProjectOverHTTP(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.Push("n1", "ticket/qits-1")
	const id, other = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8", "01a2aa21-3f3e-7a48-bf37-e1b4e16ad0f8"
	token := func(change map[string]any) string {
		claims := map[string]any{"sub": "tok-1", "context_kind": "workspace", "agent": id, "agent_id": id,
			"git_refs": []string{"refs/heads/ticket/qits-1", "refs/heads/ticket/qits-1-*"}}
		for k, v := range change {
			claims[k] = v
		}
		return env.Idp.MintWith(t, claims, "qits:agent")
	}
	call := func(method, path, body, bearer string) (int, string) {
		req, _ := http.NewRequest(method, env.URL+"/release/api/repositories/n1/release-requests"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	refused := map[string]string{
		"another item":              token(map[string]any{"git_refs": []string{"refs/heads/ticket/qits-10"}}),
		"every branch":              token(map[string]any{"git_refs": []string{"refs/heads/*"}}),
		"a kind not in the list":    token(map[string]any{"context_kind": "agent-container"}),
		"no kind":                   token(map[string]any{"context_kind": nil}),
		"a claim that is no string": token(map[string]any{"project": []string{"p2"}}),
		"two agents":                token(map[string]any{"agent": other}),
	}
	for who, bearer := range refused {
		if code, b := call("POST", "", `{"branch":"ticket/qits-1"}`, bearer); code != http.StatusForbidden {
			t.Errorf("open, %s: %d %s", who, code, b)
		}
	}
	own := token(map[string]any{"agent": strings.ToUpper(id), "project": " "})
	if code, b := call("POST", "", `{"branch":"ticket/qits-1"}`, own); code/100 != 2 {
		t.Fatalf("open: %d %s", code, b)
	}
	const hold = `{"hold":true,"reason":"r"}`
	for who, bearer := range refused {
		if code, b := call("PUT", "/svc-rr-1/deploy-hold", hold, bearer); code != http.StatusForbidden {
			t.Errorf("hold, %s: %d %s", who, code, b)
		}
		if code, b := call("GET", "/svc-rr-1/approval-eligibility", "", bearer); code != http.StatusOK || !strings.Contains(b, `"heldRoles":[]`) {
			t.Errorf("eligibility, %s: %d %s", who, code, b)
		}
	}
	if code, b := call("PUT", "/svc-rr-1/deploy-hold", hold, own); code != http.StatusOK {
		t.Fatalf("hold: %d %s", code, b)
	}
	if code, b := call("GET", "/svc-rr-1/approval-eligibility", "", own); code != http.StatusOK || !strings.Contains(b, `"heldRoles":["agent"]`) {
		t.Fatalf("eligibility: %d %s", code, b)
	}
	if code, b := call("POST", "/svc-rr-1/withdraw", `{"reason":"r"}`, own); code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", code, b)
	}
}

// The delivery desk of the project with the slug qits writes in every project
// (qits-5058); while that project cannot be told, and for every other caller
// of it, nothing opens. The desk without a project claim is the same desk, and
// needs no such project (qits-5426).
func TestThePlatformsDeskWritesInEveryProject(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	open := func(repo string) string {
		env.Githost.Push(repo, "ticket/x-1")
		a, err := env.Deps.Requests.Open(context.Background(), repo, "ticket/x-1", "", requests.Caller{Principal: "t", Roles: []string{"qits:system"}})
		if err != nil {
			t.Fatal(err)
		}
		return a.Request.ID
	}
	token := func(project, kind string, roles ...string) string {
		return env.Idp.MintWith(t, map[string]any{"project": project, "context_kind": kind}, roles...)
	}
	desk := token("p1", "desk-delivery", "qits:agent", "qits:desk", "qits:desk-admin")
	withdraw := func(id, bearer string) int {
		req, _ := http.NewRequest(http.MethodPost, env.URL+"/release/api/repositories/n1/release-requests/"+id+"/withdraw", strings.NewReader(`{"reason":"r"}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	id := open("n1")
	if got := withdraw(id, desk); got != http.StatusForbidden {
		t.Fatalf("a desk of a platform project nobody can tell: %d", got)
	}
	unbound := func(claims map[string]any, roles ...string) string { return env.Idp.MintWith(t, claims, roles...) }
	claimless := unbound(map[string]any{"context_kind": "desk-delivery"}, "qits:agent", "qits:desk")
	if got := withdraw(id, claimless); got != http.StatusOK {
		t.Fatalf("the desk without a claim, before the platform's project is known: %d", got)
	}
	id = open("n1")
	open("r1")
	for who, bearer := range map[string]string{
		"an agent of qits":       token("p1", "workspace", "qits:agent"),
		"a desk session of qits": token("p1", "desk-session", "qits:agent"),
		"another project's desk": token("p3", "desk-delivery", "qits:agent", "qits:desk", "qits:desk-admin"),
		"a desk whose claim is a list": unbound(map[string]any{"project": []string{"p1"}, "context_kind": "desk-delivery"},
			"qits:agent", "qits:desk", "qits:desk-admin"),
		"a desk session without a claim": unbound(map[string]any{"context_kind": "desk-session"}, "qits:agent", "qits:desk"),
		"a desk without a claim or kind": unbound(nil, "qits:agent", "qits:desk"),
		"a desk-admin without a claim":   unbound(map[string]any{"context_kind": "desk-delivery"}, "qits:agent", "qits:desk-admin"),
		"an agent without a claim":       unbound(map[string]any{"context_kind": "workspace"}, "qits:agent"),
	} {
		if got := withdraw(id, bearer); got != http.StatusForbidden {
			t.Errorf("%s: %d", who, got)
		}
	}
	if got := withdraw(id, desk); got != http.StatusOK {
		t.Errorf("the platform's desk: %d", got)
	}
	if got := withdraw(open("n1"), claimless); got != http.StatusOK {
		t.Errorf("the platform's desk without a claim: %d", got)
	}
}
