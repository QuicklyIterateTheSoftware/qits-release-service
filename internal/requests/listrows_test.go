package requests_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A list reads what its rows show for all of them at once (qits-5573).

// seededAt is the clock of the seeded requests.
var seededAt = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

// seedRequests stores n requests of the project p1 (slug qits), one in five of
// p2 (other), in seven repositories, with about steps step runs each, and all
// that a view shows of a fold: gates, a verdict and what failed in its step,
// requirements and approvals of either kind, threads with comments, releases
// in each stage. Everything also has rows of an earlier fold, which a view
// must leave out. One request in ten is folded to the commit of the one before
// it, with rows of its own. Each part varies on its own, by a hash of the number, so
// the same call stores the same rows. The request many has more step runs
// than a view reads.
func seedRequests(t testing.TB, env *testkit.Env, n, steps int) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v in %s", err, sql)
		}
	}
	// pick(k, i, m) is a number from 0 to m-1; sha(k, i) a commit.
	exec(`create function pick(k text, i bigint, m int) returns int immutable language sql as
		$$ select ((hashtext(k || '/' || i)::bigint + 2147483648) % m)::int $$`)
	exec(`create function sha(k text, i bigint) returns text immutable language sql as
		$$ select md5(k || i) || substr(md5(i || k), 1, 8) $$`)
	exec(`create table seed as select i, 'seed-' || i as id, 'r' || i % 7 as repo, sha('fold', i - (i % 10 = 4)::int) as fold, sha('old', i) as old, sha('release', i) as released,
			($3::text[])[1 + pick('state', i, array_length($3::text[], 1))] as state,
			$2::timestamptz - i / 2 * interval '1 minute' as at
		from generate_series(1, $1::int) as i`, n, seededAt, requests.AllStates)
	exec(`insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id, main_branch, fold_branch,
			state, merged_sha, version, retryable, detail, deploy_hold, deploy_hold_by, deploy_hold_at, created_at, updated_at, attempt_started_at, attempt_finished_at)
		select id, case when i % 5 = 0 then 'p2' else 'p1' end, case when i % 5 = 0 then 'other' else 'qits' end, repo, 'repo-' || repo, 's' || repo, i, 's' || repo || '-rr-' || i,
			'main', 'rel/' || i || '/fold', state, case when pick('unfolded', i, 9) > 0 then fold end,
			case when state in ('RELEASED', 'FINALIZED') then '1.' || i - pick('version', i, 4) / 3 end, pick('retry', i, 2) = 0, case when pick('detail', i, 2) = 0 then 'detail ' || i end,
			pick('hold', i, 4) = 0, 'holder', at, at - interval '3 hours', at, at - interval '2 hours', case when pick('ended', i, 2) = 0 then at end
		from seed`)
	exec(`insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join)
		select id, case b when 0 then 'main' else 'ticket/qits-' || b end, 'MEDIUM', 'author-' || pick('author', i + b, 3), at - b * interval '1 minute', b > 0, false
		from seed, generate_series(0, 2) as b`)
	// The kinds in an order that is not the answer's.
	exec(`insert into release_gate (request_id, sha, kind, state, detail, checks, updated_at)
		select id, f, k, case when k = 'ci' and pick('red gate', i, 2) = 0 then 'FAILED' else (array['PENDING', 'PASSED', 'FAILED', 'SKIPPED'])[1 + pick(k || f, i, 4)] end, f || ' ' || k || ' of ' || id || '.', case when pick('checks', i, 2) = 0 then array['a', k] else '{}' end, at
		from seed, unnest(array[fold, old]) as f, unnest(array['upstream-in-flight', 'ci', 'automations', 'approval']) as k where pick('gate' || k || f, i, 5) > 0`)
	exec(`insert into release_worktree (request_id, kind, name, path, branch, state, updated_at)
		select id, 'FOLD', 'fold-' || w, 'fold-' || w, 'b', 'READY', at from seed, generate_series(1, 2) as w`)
	exec(`insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, detail, failures, usage, log_tail,
			created_at, granted_at, started_at, finished_at, updated_at)
		select p.id, w.id, 1 + pick('generation', x, 2), j, phase, case when pick('reports', x, 6) = 0 then 'submit reports' else 'step ' || j end,
			case when pick('owner', x, 2) = 0 then 'platform' else 'repository' end,
			case when pick('sha', x, 3) = 0 then old when phase = 'publish' then released else fold end, 'd', s, 'step detail ' || x,
			case when s = 'FAILED' then jsonb_build_object('failures', jsonb_build_array(jsonb_build_object('kind', 'TEST', 'name', 'Test' || x, 'lines', jsonb_build_array('line ' || x))), 'more', 0) end,
			jsonb_build_object('start', repeat(md5(x::text), 8), 'end', repeat(md5(j || x::text), 8)),
			case when pick('log', x, 40) = 0 then (select string_agg(md5(x || '-' || l), '') from generate_series(1, 250) as l) end,
			at - interval '2 hours', from_at - interval '5 seconds', case when s <> 'SKIPPED' then from_at end,
			case when s <> 'RUNNING' and pick('unended', x, 9) > 0 then from_at + pick('took', x, 900) * interval '1 second' end, at
		from (select seed.*, j, i * 100000::bigint + j as x, at - interval '2 hours' + j * interval '1 second' as from_at,
				(array['checkout', 'dependencies', 'build', 'publish', 'automation'])[1 + pick('phase', i * 100000::bigint + j, 5)] as phase,
				(array['SUCCEEDED', 'SUCCEEDED', 'FAILED', 'SKIPPED', 'SUPERSEDED', case when state in ('FOLDED', 'RELEASED') and j % 7 = 0 then 'RUNNING' else 'SUCCEEDED' end])[1 + pick('step', i * 100000::bigint + j, 6)] as s
			from seed, generate_series(1, $1::int / 2 + pick('steps', i, $1::int)) as j where pick('stepless', i, 12) > 0) as p
		join release_worktree w on w.request_id = p.id and w.name = 'fold-' || 1 + pick('worktree', x, 2)
		order by x`, steps)
	// One verdict in three names a failed step, one a step that did not fail, one none.
	exec(`insert into release_build_verdict (request_id, sha, state, reason, step_run_id, detail, created_at, updated_at)
		select id, f, (array['RED', 'GREEN', 'RED', 'WAITING', 'RED', 'RUNNING', 'BLOCKED', 'GREEN'])[1 + pick('verdict' || f, i, 8)], 'STEP',
			case pick('red', i, 4) when 0 then null when 1 then (select max(s.id) from release_step_run s where s.request_id = seed.id)
				when 2 then 999999999 else (select min(s.id) from release_step_run s where s.request_id = seed.id and s.state = 'FAILED') end,
			case when pick('vdetail', i, 3) > 0 then 'verdict ' || f || ' of ' || id || '.' end, at, at - interval '1 hour'
		from seed, unnest(array[fold, old]) as f where pick('judged' || f, i, 6) > 0`)
	exec(`insert into release_approval_reading (request_id, sha, read_at, base)
		select id, f, at, case when pick('base', i, 3) > 0 then 'base' end from seed, unnest(array[fold, old]) as f where pick('read' || f, i, 4) > 0`)
	exec(`insert into release_approval_requirement (request_id, sha, requirement_id, position, reason, admits, excludes_authors, detail, items)
		select id, f, 'req-' || k, 3 - k, 'reason ' || f, case k when 1 then array['person'] else array['person', 'agent'] end, pick('excludes', i, 2) = 0, array['d' || k], null
		from seed, unnest(array[fold, old]) as f, generate_series(0, 2) as k where pick('req' || k || f, i, 2) = 0`)
	exec(`insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind, given)
		select 'a-' || i || '-' || k, id, case when k % 2 = 0 then fold else old end, case when pick('decision' || k, i, 5) = 0 then 'DECLINED' else 'APPROVED' end,
			'author-' || pick('actor' || k, i, 5), case when pick('role' || k, i, 2) = 0 then array['person'] else array['agent'] end, 'note ' || k,
			at + pick('decided' || k, i, 3) * interval '1 minute', case when pick('kind' || k, i, 2) = 0 then 'REQUEST' else 'SHA' end,
			case when pick('given' || k, i, 3) = 0 then '{"base": "base", "requirements": [{"id": "req-0", "items": ["x"]}, {"id": "req-1", "items": null}]}'::jsonb end
		from seed, generate_series(0, 5) as k where pick('approval' || k, i, 2) = 0`)
	exec(`insert into release_thread (id, request_id, started_by, started_at, resolved, anchor_path, anchor_line_start, anchor_line_end, anchor_sha, anchor_outdated)
		select 't-' || i || '-' || k, id, 'reader', at + pick('started' || k, i, 2) * interval '1 minute', pick('resolved' || k, i, 3) > 0,
			case when pick('anchor' || k, i, 3) > 0 then 'src/' || k end, 1, 1 + pick('lines' || k, i, 3), fold, pick('outdated' || k, i, 3) = 0
		from seed, generate_series(1, 3) as k where pick('thread' || k, i, 5) = 0`)
	exec(`insert into release_thread_comment (id, thread_id, author, body, created_at)
		select t.id || '-' || c, t.id, 'reader', repeat('comment ' || c || ' of ' || t.id || ' ', 1 + 5 * pick(t.id, c, 2)) || E'\nmore', t.started_at + pick(t.id || 'c', c, 2) * interval '1 minute'
		from release_thread t, generate_series(1, 3) as c where t.id <> (select max(id) from release_thread where not resolved)`)
	exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at, publish_state, publish_detail,
			deploy_state, deploy_detail, merged_sha, merged_at, detail, application, created_at, updated_at)
		select id, f, 'REAL', (array['FINALIZED', 'PUBLISHING', 'DEPLOYING', 'MERGING', 'FAILED', 'TAGGED'])[1 + pick('stage' || f, i, 6)], '1.' || i, 'v1.' || i, '{"message": "m", "edits": []}', 1,
			case when pick('tagged', i, 5) > 0 then released end, case when pick('tagged', i, 5) > 0 then at end,
			(array['PASSED', 'PASSED', 'FAILED', 'PENDING', 'BLOCKED', null])[1 + pick('publish', i, 6)], case when pick('pdetail', i, 2) = 0 then 'published of ' || id || '.' end,
			(array['PASSED', 'SKIPPED', 'FAILED', 'PENDING', null, null])[1 + pick('deploy', i, 6)], 'deployed ' || f || ' of ' || id || '.', null, case when pick('merged', i, 3) > 0 then at end,
			'release ' || f || ' of ' || id || '.', case when pick('application', i, 2) = 0 then 'app' end, at, at
		from seed, unnest(array[fold, old]) as f where state in ('RELEASED', 'FINALIZED', 'FAILED', 'OBSOLETE') and pick('release' || f, i, 6) > 0`)
	exec(`insert into release_queue_wait (request_id, step_run_id, started_at, ended_at)
		select request_id, id, granted_at - interval '1 minute', granted_at from release_step_run where id % 9 = 0`)
	exec(`insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, created_at, started_at, finished_at, updated_at)
		select r.id, (select min(w.id) from release_worktree w where w.request_id = r.id), 9, j, 'build', 'many', 'repository', r.merged_sha, 'd', 'SUCCEEDED', $1,
			$1::timestamptz + j * interval '1 second', $1::timestamptz + j * interval '1 second', $1
		from (select * from release_request where state = 'FINALIZED' and merged_sha is not null and project_id = 'p1' order by updated_at desc, id limit 1) as r,
			generate_series(1, 1200) as j`, seededAt)
	exec("analyze")
}

// seeded is a service over seedRequests' rows with a clock that stands.
func seeded(t testing.TB, env *testkit.Env, n, steps int) *requests.Service {
	t.Helper()
	seedRequests(t, env, n, steps)
	s := env.Deps.Requests
	s.Queue = &queue.Reader{DB: s.DB, Now: func() time.Time { return seededAt.Add(time.Hour) }}
	return s
}

// countedQueries counts the queries of a pool by name.
type countedQueries struct {
	mu    sync.Mutex
	count map[string]int
}

func (c *countedQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	name, _, _ := strings.Cut(strings.TrimPrefix(q.SQL, "-- name: "), " ")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count[name]++
	return ctx
}

func (c *countedQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Each row of a list is the request's own page: what is read for all rows at
// once lands at its request, and nothing of another request or fold does.
func TestAListedRequestIsItsOwnPage(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	olds := map[string]string{} // each request's earlier fold
	rows, err := env.Deps.DB.Query(ctx, "select id, old from seed")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, old string
		if err := rows.Scan(&id, &old); err != nil {
			t.Fatal(err)
		}
		olds[id] = old
	}
	if err := rows.Err(); err != nil || len(olds) != 300 {
		t.Fatal(len(olds), err)
	}
	has := map[string]int{}
	folded := map[string]int{} // the requests with gates by their commit
	for _, project := range []string{"p1", "other"} {
		list, err := s.ListProject(ctx, project, requests.ProjectList{State: "all", Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range list {
			page, err := s.Get(ctx, v.RepoID, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, want := asJSON(t, v), asJSON(t, page)
			if got != want {
				t.Fatalf("%s in the list of %s:\n%s\nits page:\n%s", v.ID, project, got, want)
			}
			// A row of the earlier fold names it in its text.
			var shown []string
			for _, g := range v.QualityGates {
				shown = append(shown, text(g.Detail))
			}
			if v.BuildVerdict != nil {
				shown = append(shown, text(v.BuildVerdict.Detail))
			}
			if v.Release != nil {
				shown = append(shown, text(v.Release.Detail))
			}
			// Each names its request, which the commit alone does not tell.
			if slices.ContainsFunc(shown, func(line string) bool { return line != "" && !strings.HasSuffix(line, " of "+v.ID+".") }) {
				t.Fatalf("%s shows what is another request's: %q", v.ID, shown)
			}
			for _, r := range v.ApprovalRequirements {
				shown = append(shown, r.Reason)
			}
			if slices.ContainsFunc(shown, func(line string) bool { return strings.Contains(line, olds[v.ID]) }) {
				t.Fatalf("%s shows its earlier fold %s: %q", v.ID, olds[v.ID], shown)
			}
			count := func(what string, ok bool) {
				if ok {
					has[what]++
				}
			}
			count("requests", true)
			for _, g := range v.QualityGates {
				count("the gate "+g.Kind, true)
				count("failures at the gate "+g.Kind, len(g.Failures) > 0)
			}
			if len(v.QualityGates) > 0 {
				folded[*v.MergedSha]++
				count("the commit of another one", folded[*v.MergedSha] == 2)
			}
			count("failures", v.BuildVerdict != nil && len(v.BuildVerdict.Failures) > 0)
			count("release", v.Release != nil)
			count("approved", v.ApprovedBy != nil)
			for _, state := range []string{requests.ApprovalApproved, requests.ApprovalDeclined, requests.ApprovalWaiting, requests.ApprovalNotRequired} {
				count(state, v.ApprovalState != nil && *v.ApprovalState == state)
			}
			count("threads", slices.ContainsFunc(v.ApprovalRequirements, func(r requests.RequirementView) bool { return r.ID == requests.ReqThreadsResolved && !r.Satisfied }))
			count("phases with a time", v.Pipeline != nil && slices.ContainsFunc(v.Pipeline.Phases, func(p requests.PhaseView) bool { return p.StartedAt != nil }))
		}
	}
	for _, what := range []string{"the gate " + requests.KindAutomations, "the gate " + requests.KindUpstream, "the gate " + requests.KindBuild, "the gate " + requests.KindApproval,
		"failures at the gate " + requests.KindBuild, "the commit of another one", "failures", "release", "approved", requests.ApprovalApproved, requests.ApprovalDeclined, requests.ApprovalWaiting,
		requests.ApprovalNotRequired, "threads", "phases with a time"} {
		if has[what] < 5 {
			t.Errorf("%d requests with %s: the case proves little (%v)", has[what], what, has)
		}
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A list of any length sends each of its queries once at most: none for each
// request.
func TestAListSendsEachQueryOnce(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	counted := &countedQueries{}
	cfg := s.DB.Config()
	cfg.ConnConfig.Tracer = counted
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s.DB = pool
	once := func(what string, answered int) {
		t.Helper()
		if answered < 12 || len(counted.count) == 0 {
			t.Errorf("%s: %d requests by %d queries: the case proves nothing", what, answered, len(counted.count))
		}
		for name, n := range counted.count {
			if n > 1 {
				t.Errorf("%s: %d requests took %s %d times", what, answered, name, n)
			}
		}
		counted.count = map[string]int{}
	}
	counted.count = map[string]int{}
	var names []string
	for _, state := range []string{"", "all", "FINALIZED", "RELEASED", "FOLDED"} {
		list, err := s.ListProject(ctx, "p1", requests.ProjectList{State: state})
		if err != nil {
			t.Fatal(err)
		}
		once("state "+state, len(list))
		if state == "" {
			for _, v := range list {
				names = append(names, v.QualifiedID)
			}
		}
	}
	places, err := s.Places(ctx, []string{"p1"}, names)
	if err != nil {
		t.Fatal(err)
	}
	once("places", len(places))
}

// A list and the places share the usual run times of the steps, read once a
// minute. All else that they answer is read each time (qits-5573).
func TestAListKeepsTheRunTimesAlone(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	now := seededAt.Add(time.Hour)
	reader := func() *queue.Reader { return &queue.Reader{DB: s.DB, Now: func() time.Time { return now }} }
	counted := &countedQueries{count: map[string]int{}}
	cfg := s.DB.Config()
	cfg.ConnConfig.Tracer = counted
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s.DB, s.Queue = pool, reader()
	// read is the default list, whose predictions must be the ones that Places
	// answers, and how often the run times were read.
	read := func() (string, int) {
		t.Helper()
		counted.count = map[string]int{}
		list, err := s.ListProject(ctx, "p1", requests.ProjectList{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		predicted := 0
		for _, v := range list {
			names = append(names, v.QualifiedID)
			if v.Queue.PredictedFinishAt != nil {
				predicted++
			}
		}
		places, err := s.Places(ctx, []string{"p1"}, names)
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range places {
			at := list[i].Queue
			if got, want := asJSON(t, []any{p.Queue.Group, p.Queue.PredictedStartAt, p.Queue.PredictedFinishAt}), asJSON(t, []any{at.Group, at.PredictedStartAt, at.PredictedFinishAt}); got != want {
				t.Fatalf("%s is predicted at %s, in the list at %s", p.QualifiedID, got, want)
			}
		}
		if predicted < 5 {
			t.Fatalf("%d predictions: the case proves nothing", predicted)
		}
		return asJSON(t, list), counted.count["ListStepDurations"]
	}
	exec := func(sql string) {
		t.Helper()
		if done, err := env.Deps.DB.Exec(ctx, sql); err != nil || done.RowsAffected() == 0 {
			t.Fatalf("%v, %v in %s", done, err, sql)
		}
	}
	first, n := read()
	if n != 1 {
		t.Fatalf("the list and the places read the run times %d times, not once", n)
	}

	// What is not a run time shows at once: the answer is a new reader's.
	now = now.Add(59 * time.Second)
	exec(`update release_gate set state = case state when 'PASSED' then 'FAILED' else 'PASSED' end`)
	exec(`update release_approval set decision = 'DECLINED' where id like '%-0'`)
	exec(`update release_request set state = 'REJECTED' where state = 'FOLDED' and number % 2 = 0`)
	exec(`update release_step_run set state = 'FAILED', finished_at = updated_at where id in (select id from release_step_run where state = 'RUNNING' order by id limit 2)`)
	changed, n := read()
	if n != 0 {
		t.Errorf("the run times were read %d times within the minute", n)
	}
	kept := s.Queue
	s.Queue = reader()
	fresh, _ := read()
	if changed != fresh || changed == first {
		t.Errorf("a list within the minute (changed: %v):\n%s\nread anew:\n%s", changed != first, changed, fresh)
	}

	// A run time shows after the minute, in both.
	s.Queue = kept
	exec(`update release_step_run set started_at = started_at - interval '1 day' where state = 'SUCCEEDED'`)
	timed := func() string {
		t.Helper()
		v, err := s.Places(ctx, []string{"p1"}, placed(t, s))
		if err != nil {
			t.Fatal(err)
		}
		return asJSON(t, v)
	}
	before := timed()
	now = now.Add(time.Second)
	if _, n = read(); n != 1 {
		t.Errorf("the run times were read %d times after the minute, not once", n)
	}
	if after := timed(); after == before {
		t.Error("the predictions are the old ones after the minute")
	}
}

// placed are the names of the open requests of p1.
func placed(t *testing.T, s *requests.Service) []string {
	t.Helper()
	list, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "FOLDED"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, v := range list {
		names = append(names, v.QualifiedID)
	}
	return names
}
