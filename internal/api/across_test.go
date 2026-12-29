package api_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The doors without a project in the path (qits-5892) answer what those with one
// answer, over the projects named or over all, to the same callers.
func TestTheDoorsOfSeveralProjects(t *testing.T) {
	env := testkit.Start(t)
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	at := time.Now().UTC().Add(-time.Minute)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	// Both repositories have the same name.
	for i, p := range []string{"qits", "nodes"} {
		repo := "r" + p
		env.Githost.AddRepository(testkit.Repo{ID: repo, ProjectID: "id-" + p, ProjectSlug: p, Name: "control", ShortSlug: "s" + p})
		env.Githost.Push(repo, "ticket/qits-1")
		code, body := sys.do("POST", "/release/api/repositories/"+repo+"/release-requests", `{"branch":"refs/heads/ticket/qits-1"}`)
		if code != http.StatusOK {
			t.Fatalf("open: %d %v", code, body)
		}
		id := requestID(t, env, body)
		exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
			values ($1, $2, 'FOLD', 'f', '/workspace/fold', 'f', 'sha', 1, 1, 'BUILD', $3)`, 900+i, id, at)
		exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, attempt, created_at, updated_at)
			values ($1, $2, $3, 1, 0, 'build', 'test', 'archetype', 'sha', 'd', 'LEASED', 1, $4, $4)`, 11+i, id, 900+i, at)
		exec(`insert into release_test_failure (project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id, step, attempt, sha, name, lines, failed_at, passed_at, flaky)
			values ($1, $2, $3, 'control', $4, $5, $6, 'build', 1, 'sha', 'TestX', '[]', $7, $7, true)`, "id-"+p, p, repo, id, "s"+p+"-rr-1", 11+i, at.Add(time.Duration(i)*time.Second))
	}
	get := func(path string) map[string]any {
		t.Helper()
		code, body := sys.do("GET", "/release/api"+path, "")
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", path, code, body)
		}
		return body
	}
	// The projects of a list's rows, and their positions in the queue.
	rows := func(path, list string) (slugs, positions string) {
		t.Helper()
		for _, r := range get(path)[list].([]any) {
			r := r.(map[string]any)
			slugs += fmt.Sprint(r["projectSlug"], " ")
			if q, ok := r["queue"].(map[string]any); ok {
				positions += fmt.Sprint(q["position"], " ")
			}
		}
		return slugs, positions
	}
	for _, d := range []struct{ path, list, all, numbers string }{
		{"/release-requests", "requests", "qits nodes ", "1 2 "},
		{"/steps", "steps", "qits nodes ", "1 2 "},
		{"/flaky-tests", "tests", "nodes qits ", ""},
	} {
		for query, want := range map[string]string{"": d.all, "?project=nodes&project=qits": d.all, "?project=id-nodes&project=qits&project=nodes": d.all,
			"?project=nodes": "nodes ", "?project=qits": "qits "} {
			slugs, numbers := rows(d.path+query, d.list)
			if slugs != want || want == d.all && numbers != d.numbers {
				t.Errorf("%s%s: %s, at %s", d.path, query, slugs, numbers)
			}
		}
		for _, p := range []string{"qits", "nodes"} {
			if one, own := get(d.path+"?project="+p), get("/projects/"+p+d.path); !reflect.DeepEqual(one, own) {
				t.Errorf("%s of %s alone:\n%v\nits own:\n%v", d.path, p, one, own)
			}
		}
	}
	// The place in the list of both, of one, and of a project that has no part in it.
	if _, numbers := rows("/release-requests/places?requests=snodes-rr-1", "requests"); numbers != "2 " {
		t.Errorf("the place among all: %s", numbers)
	}
	if _, numbers := rows("/release-requests/places?requests=snodes-rr-1,sqits-rr-1&project=nodes", "requests"); numbers != "1 " {
		t.Errorf("the place in nodes alone: %s", numbers)
	}
	for _, p := range []string{"qits", "nodes"} {
		id := "s" + p + "-rr-1"
		if one, own := get("/release-requests/"+id), get("/projects/"+p+"/release-requests/"+id); !reflect.DeepEqual(one, own) {
			t.Errorf("%s: %v, want %v", id, one, own)
		}
		step := map[string]string{"qits": "11", "nodes": "12"}[p]
		if one, own := get("/steps/"+step), get("/projects/"+p+"/steps/"+step); !reflect.DeepEqual(one, own) {
			t.Errorf("step %s: %v, want %v", step, one, own)
		}
	}
	lists := []string{"/release-requests?", "/steps?", "/flaky-tests?", "/release-requests/places?requests=sqits-rr-1&"}
	for _, path := range lists {
		for query, want := range map[string]int{"project=nobody": 404, "project=qits&project=nobody": 404, "project=": 400, "project=qits&project=%20": 400} {
			if code, body := sys.do("GET", "/release/api"+path+query, ""); code != want {
				t.Errorf("%s%s: %d %v, want %d", path, query, code, body, want)
			}
		}
	}
	for path, want := range map[string]int{"/release-requests/sqits-rr-9": 404, "/release-requests/open": 404, "/release-requests/-": 404, "/steps/99": 404, "/steps/x": 404,
		"/release-requests/places": 400, "/release-requests?state=x": 400, "/steps?state=x": 400} {
		if code, body := sys.do("GET", "/release/api"+path, ""); code != want {
			t.Errorf("%s: %d %v, want %d", path, code, body, want)
		}
	}
	// The callers are those of the doors with a project in the path.
	for _, role := range known {
		who := client{t, env, env.Idp.Mint(t, role)}
		for path, twin := range map[string]string{
			"/release-requests": "/projects/qits/release-requests", "/steps": "/projects/qits/steps", "/flaky-tests": "/projects/qits/flaky-tests",
			"/release-requests/places?requests=sqits-rr-1": "/projects/qits/release-requests/places?requests=sqits-rr-1",
			"/release-requests/sqits-rr-1":                 "/projects/qits/release-requests/sqits-rr-1", "/steps/11": "/projects/qits/steps/11"} {
			code, _ := who.do("GET", "/release/api"+path, "")
			if want, _ := who.do("GET", "/release/api"+twin, ""); code != want {
				t.Errorf("%s at %s: %d, want %d", role, path, code, want)
			}
		}
	}
}
