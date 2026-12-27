package api_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// twoSources is ci-rr-1 of repository r1, folded from two branches, its
// fold's build ended (so a QA rerun is taken) and one of its automations
// FAILED (so a QA rerun asks it again).
func twoSources(t *testing.T) (env *testkit.Env, sys client, id string) {
	t.Helper()
	env = testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	env.Githost.Push("r1", "ticket/qits-2")
	sys = client{t, env, env.Idp.Mint(t, "qits:system")}
	var body map[string]any
	for _, branch := range []string{"ticket/qits-1", "ticket/qits-2"} {
		var code int
		if code, body = sys.do("POST", base, `{"branch":"`+branch+`"}`); code != http.StatusOK {
			t.Fatalf("%s: %d %v", branch, code, body)
		}
	}
	env.Deps.Requests.FoldOwed(context.Background())
	if _, body = sys.do("GET", base+"/ci-rr-1", ""); field(body, "request", "state") != requests.Folded {
		t.Fatalf("the request did not fold: %v", body)
	}
	id = field(body, "request", "id").(string)
	exec(t, env, `insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
		select 901, id, 'FOLD', fold_branch, '/workspace/fold', fold_branch, merged_sha, 1, 1, 'READY', '2026-12-15T12:00:00Z'
		from release_request where id = $1`, id)
	exec(t, env, `insert into release_automation (id, request_id, sha, kind, state, trigger, created_at, updated_at)
		select 'a1', id, merged_sha, 'cli-tapes', 'FAILED', 'FOLD', '2026-12-15T12:00:00Z', '2026-12-15T12:00:00Z'
		from release_request where id = $1`, id)
	return env, sys, id
}

func exec(t *testing.T, env *testkit.Env, sql string, args ...any) {
	t.Helper()
	if _, err := env.Deps.DB.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// rowsOf is all a rerun may write of the request, as text: its own row (the
// release time's start and end among it), its worktrees, automations and
// step runs, and its recorded reruns.
func rowsOf(t *testing.T, env *testkit.Env, id string) string {
	t.Helper()
	out := ""
	for _, table := range []string{"release_request where id", "release_worktree where request_id", "release_automation where request_id",
		"release_step_run where request_id", "release_rerun where request_id"} {
		var rows string
		if err := env.Deps.DB.QueryRow(context.Background(),
			`select coalesce(string_agg(x::text, E'\n' order by x::text), '') from (select * from `+table+` = $1) x`, id).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		out += table + ":\n" + rows + "\n"
	}
	return out
}

func reruns(t *testing.T, env *testkit.Env, id string) (n int) {
	t.Helper()
	if err := env.Deps.DB.QueryRow(context.Background(), `select count(*) from release_rerun where request_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A QA rerun of a request whose sources do not fold is a 409 that says why
// and what to repair, and changes nothing (qits-5232); once the sources
// fold again it is taken.
func TestAQARerunIsRefusedWhileTheSourcesDoNotFold(t *testing.T) {
	const branch = "ticket/qits-2"
	for _, c := range []struct {
		state, message string
		breaks, mends  func(*testkit.Githost)
	}{
		{requests.SourceMissing, "Release request ci-rr-1 is SOURCE_MISSING: its sources do not fold, so nothing of it can be run again. " +
			"The sources could not be folded: ticket/qits-2 is not in the githost. A push of it folds again. " +
			"Push the missing branch again, or take it out of the request.",
			func(g *testkit.Githost) { g.Delete("r1", branch) }, func(g *testkit.Githost) { g.Push("r1", branch) }},
		{requests.Conflicted, "Release request ci-rr-1 is CONFLICTED: its sources do not fold, so nothing of it can be run again. " +
			"The sources do not fold: ticket/qits-2 conflicts with the sources before it in README.md. " +
			"Solve the conflict and push the branch.",
			func(g *testkit.Githost) { g.Conflict("r1", branch, true) }, func(g *testkit.Githost) { g.Conflict("r1", branch, false) }},
	} {
		t.Run(c.state, func(t *testing.T) {
			env, sys, id := twoSources(t)
			ctx := context.Background()
			folds := func(want string) {
				t.Helper()
				if err := env.Deps.Requests.BranchMoved(ctx, "r1", branch); err != nil {
					t.Fatal(err)
				}
				env.Deps.Requests.FoldOwed(ctx)
				if _, body := sys.do("GET", base+"/ci-rr-1", ""); field(body, "request", "state") != want {
					t.Fatalf("the request is not %s: %v", want, body)
				}
			}
			c.breaks(env.Githost)
			folds(c.state)
			before := rowsOf(t, env, id)
			for _, phase := range []string{"QA", "qa"} {
				code, body := sys.do("POST", base+"/ci-rr-1/pipeline/"+phase+"/rerun", "")
				if code != http.StatusConflict || body["message"] != c.message {
					t.Errorf("%s: %d %v", phase, code, body)
				}
			}
			// The other phases refuse by their own rule: nothing released.
			for _, phase := range []string{"PUBLISH", "DEPLOY"} {
				if code, body := sys.do("POST", base+"/ci-rr-1/pipeline/"+phase+"/rerun", ""); code != http.StatusConflict {
					t.Errorf("%s: %d %v", phase, code, body)
				}
			}
			if after := rowsOf(t, env, id); after != before {
				t.Errorf("a refused rerun changed\n%s\nto\n%s", before, after)
			}

			c.mends(env.Githost)
			folds(requests.Folded)
			exec(t, env, `update release_worktree set wanted_sha = (select merged_sha from release_request where id = $1) where id = 901`, id)
			if code, body := sys.do("POST", base+"/ci-rr-1/pipeline/QA/rerun", ""); code != http.StatusOK || reruns(t, env, id) != 1 {
				t.Errorf("after the repair: %d %v", code, body)
			}
		})
	}
}

// Every other open state takes a QA rerun, as before qits-5232, but a queued
// request; one that has ended refuses it and changes nothing (qits-5237).
func TestAQARerunInTheOtherStates(t *testing.T) {
	env, sys, id := twoSources(t)
	want := 0
	for _, state := range requests.AllStates {
		if slices.Contains([]string{requests.Queued, requests.SourceMissing, requests.Conflicted}, state) {
			continue
		}
		exec(t, env, `update release_request set state = $2, detail = 'x' where id = $1`, id, state)
		exec(t, env, `update release_worktree set state = 'READY' where id = 901`)
		if !slices.Contains(requests.ListedOpenStates, state) {
			before := rowsOf(t, env, id)
			code, body := sys.do("POST", base+"/ci-rr-1/pipeline/QA/rerun", "")
			if code != http.StatusConflict || body["message"] != "Release request ci-rr-1 is "+state+": it has ended, so its QA phase cannot be run again." || rowsOf(t, env, id) != before {
				t.Errorf("%s: %d %v", state, code, body)
			}
			continue
		}
		want++
		code, body := sys.do("POST", base+"/ci-rr-1/pipeline/QA/rerun", "")
		if n := reruns(t, env, id); code != http.StatusOK || n != want {
			t.Errorf("%s: %d, %d reruns, want %d: %v", state, code, n, want, fmt.Sprint(body))
		}
	}
}

// A step of a fold or an automation is not run again while the sources do
// not fold: a 409 that says why and changes nothing (qits-5237). A step of a
// source's worktree never is (qits-5504).
// The ask for a memory limit is taken: the next fold owes it a run.
func TestAStepsRerunIsRefusedWhileTheSourcesDoNotFold(t *testing.T) {
	env, sys, id := twoSources(t)
	exec(t, env, `insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
		select w.id, r.id, w.kind, w.name, '/workspace/' || w.name, r.fold_branch, r.merged_sha, 1, 1, 'READY', '2026-12-15T12:00:00Z'
		from release_request r, (values (902, 'SOURCE', 'one'), (903, 'AUTOMATION', 'cli-tapes'), (904, 'AUTOMATION', 'memory-limit')) w (id, kind, name)
		where r.id = $1`, id)
	exec(t, env, `insert into release_automation (id, request_id, sha, kind, state, trigger, created_at, updated_at)
		select 'a2', id, merged_sha, 'memory-limit', 'FAILED', 'FOLD', '2026-12-15T12:00:00Z', '2026-12-15T12:00:00Z'
		from release_request where id = $1`, id)
	exec(t, env, `insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, attempt, created_at, updated_at)
		select w - 900, $1, w, 1, 0, 'build', 'test', 'archetype', 'sha', 'd', 'FAILED', 1, '2026-12-15T12:00:00Z', '2026-12-15T12:00:00Z'
		from generate_series(901, 904) w`, id)
	rerun := func(step int) (int, map[string]any) {
		return sys.do("POST", fmt.Sprintf("%s/ci-rr-1/steps/%d/rerun", base, step), "")
	}
	const ofSource = 2
	for _, state := range []string{requests.SourceMissing, requests.Conflicted} {
		exec(t, env, `update release_request set state = $2, detail = 'x' where id = $1`, id, state)
		before := rowsOf(t, env, id)
		for step := 1; step <= 3; step++ {
			code, body := rerun(step)
			why := "ci-rr-1 is " + state + ": its sources do not fold"
			if step == ofSource {
				why = "it ran in a worktree of the branch one"
			}
			if message, _ := body["message"].(string); code != http.StatusConflict || !strings.Contains(message, why) || strings.HasSuffix(message, "..") {
				t.Errorf("%s, step %d: %d %v", state, step, code, body)
			}
		}
		if after := rowsOf(t, env, id); after != before {
			t.Errorf("%s: a refused rerun changed\n%s\nto\n%s", state, before, after)
		}
	}
	if code, body := rerun(4); code != http.StatusOK || body["scope"] != "AUTOMATION" {
		t.Errorf("the memory limit: %d %v", code, body)
	}
	exec(t, env, `update release_request set state = 'REJECTED' where id = $1`, id)
	for step := 1; step <= 3; step++ {
		want := http.StatusOK
		if step == ofSource {
			want = http.StatusConflict
		}
		if code, body := rerun(step); code != want {
			t.Errorf("once it folds, step %d: %d %v", step, code, body)
		}
	}
}
