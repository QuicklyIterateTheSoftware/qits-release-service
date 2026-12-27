package api_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The places of some requests (qits-5566) are the queue and the placement
// the project's list answers for them, in every state of a request and with
// steps that wait, run and do not exist.
func TestPlacesAreTheLists(t *testing.T) {
	env := testkit.Start(t)
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	ctx, at := context.Background(), time.Now().UTC().Add(-time.Minute)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	var names []string
	for i, state := range requests.AllStates {
		repo := fmt.Sprintf("r%d", i)
		env.Githost.AddRepository(testkit.Repo{ID: repo, ProjectID: "p1", ProjectSlug: "qits", Name: "qits-x" + repo, ShortSlug: repo})
		env.Githost.Push(repo, "ticket/qits-1")
		code, body := sys.do("POST", "/release/api/repositories/"+repo+"/release-requests", `{"branch":"refs/heads/ticket/qits-1"}`)
		if code != http.StatusOK {
			t.Fatalf("open: %d %v", code, body)
		}
		id, sha := field(body, "request", "id"), field(body, "request", "mergedSha")
		names = append(names, field(body, "request", "qualifiedId").(string))
		exec(`update release_request set state = $2, detail = 'why it is so' where id = $1`, id, state)
		if state == requests.Queued {
			exec(`update release_request set queued_behind = (select id from release_request where repo_id = 'r1') where id = $1`, id)
		}
		if state == requests.Rejected {
			exec(`insert into release_build_verdict (request_id, sha, state, reason, detail, created_at, updated_at) values ($1, $2, 'RED', 'STEP_FAILED', 'go test failed', $3, $3)`, id, sha, at)
		}
		exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
			values ($1, $2, 'FOLD', 'f', '/workspace/fold', 'f', 'sha', 1, 1, 'BUILD', $3)`, 900+i, id, at)
	}
	compare := func(when string) {
		t.Helper()
		code, list := sys.do("GET", "/release/api/projects/p1/release-requests?state=all", "")
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", when, code, list)
		}
		want := map[any]map[string]any{}
		for _, r := range list["requests"].([]any) {
			r := r.(map[string]any)
			want[r["qualifiedId"]] = map[string]any{"qualifiedId": r["qualifiedId"], "queue": r["queue"], "placement": r["placement"]}
		}
		code, got := sys.do("GET", "/release/api/projects/qits/release-requests/places?requests="+strings.Join(names, ",")+",r0-rr-99,x", "")
		places, _ := got["requests"].([]any)
		if code != http.StatusOK || len(places) != len(names) {
			t.Fatalf("%s: %d, %d of %d places %v", when, code, len(places), len(names), got)
		}
		for i, p := range places {
			if !reflect.DeepEqual(p, any(want[names[i]])) {
				t.Errorf("%s, %s:\n%v\nthe list has\n%v", when, requests.AllStates[i], p, want[names[i]])
			}
		}
	}
	compare("no step")
	exec(`insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, attempt, created_at, updated_at)
		select request_id, id, 1, 0, 'build', 'test', 'archetype', 'sha', 'd', 'QUEUED', 1, updated_at, updated_at from release_worktree`)
	compare("a step that waits")
	exec(`update release_step_run set state = 'LEASED'`)
	compare("a step that waits for its lease")
	exec(`update release_step_run set state = 'RUNNING', started_at = $1, granted_at = $1`, at)
	compare("a step that runs")

	const places = "/release/api/projects/qits/release-requests/places"
	for _, q := range []string{"", "?requests=", "?requests=,", "?requests=" + strings.Repeat("x,", 201)} {
		if code, body := sys.do("GET", places+q, ""); code != http.StatusBadRequest {
			t.Errorf("%.20s: %d %v", q, code, body)
		}
	}
	// Another project's request is not named, and an unknown project is 404.
	env.Githost.AddRepository(testkit.Repo{ID: "o1", ProjectID: "p2", ProjectSlug: "other", Name: "other-x", ShortSlug: "o1"})
	env.Githost.Push("o1", "ticket/other-1")
	if code, body := sys.do("POST", "/release/api/repositories/o1/release-requests", `{"branch":"refs/heads/ticket/other-1"}`); code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	if code, body := sys.do("GET", places+"?requests=o1-rr-1", ""); code != http.StatusOK || len(body["requests"].([]any)) != 0 {
		t.Errorf("another project's request: %d %v", code, body)
	}
	if code, body := sys.do("GET", "/release/api/projects/nobody/release-requests/places?requests=o1-rr-1", ""); code != http.StatusNotFound {
		t.Errorf("an unknown project: %d %v", code, body)
	}
}
