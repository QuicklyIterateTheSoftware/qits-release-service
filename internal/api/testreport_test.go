package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// upload sends body as the running report step with nonce.
func upload(t *testing.T, env *testkit.Env, nonce, body string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, env.URL+reports.Path, strings.NewReader(body))
	req.Header.Set(reports.NonceHeader, nonce)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("the upload: %d", res.StatusCode)
	}
}

// A request's test report through its whole life (qits-5225): none, one of
// another commit, one of the current commit, a newer one, and pruned.
func TestTheTestReportIsRead(t *testing.T) {
	env, run, nonce := reporting(t)
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")}
	const report = "/release/api/repositories/-/release-requests/ci-rr-1/test-report"
	get := func(tail string, want int) map[string]any {
		t.Helper()
		code, body := agent.do("GET", report+tail, "")
		if code != want {
			t.Fatalf("%s: %d %v", tail, code, body)
		}
		return body
	}
	one := func(position any) string { return fmt.Sprintf("/tests/%v?stepRunId=%d", position, run) }

	// Never had one: normal answers that say so.
	if got := get("", 200); got["report"] != nil || got["released"] != nil || got["green"] != nil || got["request"] != "ci-rr-1" || got["sha"] == nil {
		t.Fatalf("no report: %v", got)
	}
	if got := get("/tests", 200); got["report"] != nil || len(got["tests"].([]any)) != 0 {
		t.Fatalf("no tests: %v", got)
	}
	if got := get("/details", 200); got["report"] != nil || got["coverage"] != nil {
		t.Fatalf("no details: %v", got)
	}
	if got := get("/changed-coverage", 200); got["report"] != nil || got["state"] != "NO_REPORT" || len(got["files"].([]any)) != 0 || len(got["leftOut"].([]any)) != 0 {
		t.Fatalf("no changed coverage: %v", got)
	}
	if got := get(one(0), 404); got["code"] != "NO_SUCH_TEST" {
		t.Fatalf("a test of no report: %v", got)
	}

	const markup = "<script>x</script>\n\tsecond & \"line\""
	long := strings.Repeat("ü", 300)
	text := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	row := func(suite, name, status, message, output string) string {
		return fmt.Sprintf(`{"suite":%s,"name":%s,"file":"f","status":%q,"durationMs":5,"message":%s,"stack":"","output":%s}`, text(suite), text(name), status, text(message), text(output))
	}
	upload(t, env, nonce, `{"warnings":2,"tests":[`+strings.Join([]string{
		row("pkg/a", "Passes", "passed", "", ""),
		row("pkg/a", "Skips_50%", "skipped", "no kvm", ""),
		row("pkg/B", "Breaks", "error", "\n"+long+"\nrest", ""),
		row("pkg/B", "Fails", "failed", markup, markup),
		row("pkg/c", "PassesToo", "passed", "", "said"),
	}, ",")+`],"coverage":{"unmeasured":null,"files":[{"path":"a.go","lines":10,"covered":7,"uncovered":[[1,3]]},{"path":"b.go","lines":1,"covered":1,"uncovered":null}]},
		"contracts":{"goldenMasters":true,"pacts":null,"verifications":[{"file":"v","provider":"p","consumers":null}]},"goldenMasterCoverage":{"operations":0,"first":null}}`)

	// Its step ran at another commit than the request's current one.
	got := get("", 200)
	if want := map[string]any{"tests": 5.0, "failed": 2.0, "skipped": 1.0, "durationMs": 25.0, "lines": 11.0, "covered": 8.0}; fmt.Sprint(field(got, "report", "numbers")) != fmt.Sprint(want) {
		t.Fatalf("the numbers: %v", got)
	}
	if field(got, "report", "outdated") != true || field(got, "report", "sha") != "abc" || field(got, "report", "stepRunId") != float64(run) ||
		field(got, "report", "warnings") != 2.0 || field(got, "report", "prunedAt") != nil {
		t.Fatalf("the report of an earlier commit: %v", got)
	}
	exec(t, env, `update release_request set merged_sha = 'abc'`)
	if got = get("", 200); field(got, "report", "outdated") != false {
		t.Fatalf("the report of the current commit: %v", got)
	}
	exec(t, env, `update release_request set merged_sha = null`)
	if got = get("", 200); field(got, "report", "outdated") != true || got["sha"] != nil {
		t.Fatalf("the report of a request without a commit: %v", got)
	}

	// The tests, the failed first, and the filters.
	for query, want := range map[string]string{
		"":                          "Breaks Fails Skips_50% Passes PassesToo",
		"?status=failed":            "Breaks Fails",
		"?status=skipped":           "Skips_50%",
		"?status=passed":            "Passes PassesToo",
		"?text=PASSES":              "Passes PassesToo",
		"?text=pkg/b":               "Breaks Fails",
		"?text=%25":                 "Skips_50%",
		"?text=pkg/a&status=passed": "Passes",
		"?text=nothing":             "",
	} {
		var names []string
		for _, r := range get("/tests"+query, 200)["tests"].([]any) {
			names = append(names, r.(map[string]any)["name"].(string))
		}
		if strings.Join(names, " ") != want {
			t.Errorf("tests%s: %v, want %s", query, names, want)
		}
	}
	list := get("/tests", 200)["tests"].([]any)
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["message"] != strings.Repeat("ü", 100)+"…" || first["status"] != "error" || first["hasOutput"] != false {
		t.Errorf("a long message: %v", first)
	}
	if second["message"] != "<script>x</script>" || second["position"] != 3.0 || second["hasOutput"] != true || second["hasStack"] != false || second["output"] != nil {
		t.Errorf("a failed test: %v", second)
	}
	for _, bad := range []string{"/tests?status=error", "/tests/x?stepRunId=1", "/tests/3", "/tests/3?stepRunId=x"} {
		get(bad, 400)
	}

	// One test with its texts, as they are stored.
	if got = get(one(3), 200); got["message"] != markup || got["output"] != markup || got["status"] != "failed" || got["position"] != 3.0 {
		t.Fatalf("a test: %v", got)
	}
	if got = get(one(5), 404); got["code"] != "NO_SUCH_TEST" {
		t.Fatalf("no such test: %v", got)
	}

	// The rest; a list the upload named null is an empty one.
	got = get("/details", 200)
	delete(got, "report")
	b, _ := json.Marshal(got)
	if want := `{"contracts":{"goldenMasters":true,"pacts":[],"verifications":[{"consumers":[],"file":"v","provider":"p"}]},` +
		`"coverage":{"files":[{"covered":7,"lines":10,"path":"a.go","uncovered":[[1,3]]},{"covered":1,"lines":1,"path":"b.go","uncovered":[]}],"unmeasured":[]},` +
		`"goldenMasterCoverage":{"first":[],"operations":0}}`; string(b) != want {
		t.Fatalf("the details: %s", b)
	}

	// The numbers of the last release before it and the last green build, of
	// this repository only.
	exec(t, env, `insert into release_report_totals (repo_id, basis, qualified_id, sha, version, at, tests, failed, skipped, duration_ms, lines, covered, suites) values
		('r1', 'RELEASED', 'ci-rr-1', 'r', '9.9.9', now(), 1, 0, 1, 20, null, null, '{}'), ('r1', 'GREEN', 'ci-rr-1', 'g', null, now(), 6, 0, 0, 30, 9, 8, '{}'),
		('r2', 'GREEN', 'x-rr-1', 'x', null, now(), 1, 0, 0, 1, 1, 1, '{}')`)
	for id, repo := range map[string]string{"zero": "r1", "other": "r2"} {
		exec(t, env, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
			values ($1, $2, 'p1', 'ci', 0, 'ci-rr-0', 'f', 'main', 'FINALIZED', now(), now())`, id, repo)
		exec(t, env, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, payload, bytes) values ($1, 1, 'r', now(), $2, 0, 1, 20, '{}', 0)`, id, map[string]int{"r1": 4, "r2": 1}[repo])
		exec(t, env, `insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at, tagged_at)
			values ($1, 'r', 'REAL', 'FINALIZED', '1.2.3', '1.2.3', '{}', now(), now(), now())`, id)
	}
	if got = get("", 200); field(got, "released", "version") != "1.2.3" || field(got, "released", "request") != "ci-rr-0" || field(got, "released", "numbers", "tests") != 4.0 ||
		field(got, "released", "numbers", "lines") != nil || field(got, "green", "version") != nil || field(got, "green", "numbers", "covered") != 8.0 {
		t.Fatalf("the numbers to compare with: %v", got)
	}

	// A position of a report another one replaced is refused.
	exec(t, env, `update release_report set step_run_id = step_run_id + 1`)
	if got = get(one(3), 409); got["code"] != "TEST_REPORT_REPLACED" {
		t.Fatalf("a replaced report: %v", got)
	}
	exec(t, env, `update release_report set step_run_id = step_run_id - 1`)

	// Pruned: the numbers stay, and every answer says when.
	exec(t, env, `delete from release_report_test`)
	exec(t, env, `update release_report set payload = '{}', bytes = 0, pruned_at = now()`)
	if got = get("", 200); field(got, "report", "prunedAt") == nil || field(got, "report", "warnings") != nil || field(got, "report", "numbers", "tests") != 5.0 {
		t.Fatalf("a pruned report: %v", got)
	}
	if got = get("/tests", 200); field(got, "report", "prunedAt") == nil || len(got["tests"].([]any)) != 0 {
		t.Fatalf("its tests: %v", got)
	}
	if got = get("/details", 200); field(got, "report", "prunedAt") == nil || got["coverage"] != nil || got["contracts"] != nil || got["goldenMasterCoverage"] != nil {
		t.Fatalf("its details: %v", got)
	}
	if got = get("/changed-coverage", 200); field(got, "report", "prunedAt") == nil || got["state"] != "PRUNED" || got["base"] != nil {
		t.Fatalf("its changed coverage: %v", got)
	}
	if got = get(one(3), 410); got["code"] != "TEST_REPORT_PRUNED" {
		t.Fatalf("a test of a pruned report: %v", got)
	}
}

// Who reads a request reads its test report, and nobody else: a caller of
// another project, one without a role that reads, and a request named within
// another project get what the request itself answers them.
func TestTheTestReportIsReadAsItsRequest(t *testing.T) {
	env, run, nonce := reporting(t)
	upload(t, env, nonce, `{"warnings":0,"tests":[{"suite":"s","name":"n","file":"","status":"passed","durationMs":1,"message":"","stack":"","output":""}]}`)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p2", ProjectSlug: "other", Name: "other-service", ShortSlug: "os"})
	env.Githost.Push("r2", "ticket/other-1")
	if code, body := (client{t, env, env.Idp.Mint(t, "qits:system")}).do("POST", "/release/api/repositories/r2/release-requests", `{"branch":"ticket/other-1"}`); code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	callers := map[string]client{
		"no sign-in":                  {t, env, "none"},
		"a person":                    {t, env, env.Idp.Mint(t, "qits:admin")},
		"an agent":                    {t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")},
		"an agent of another project": {t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")},
		"a desk's role alone":         {t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:desk")},
		"a build's run":               {t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:ci-run")},
	}
	seen := map[int]bool{}
	for who, c := range callers {
		for _, request := range []string{"-/release-requests/ci-rr-1", "qits-ci-service/release-requests/open", "other-service/release-requests/ci-rr-1", "r2/release-requests/ci-rr-1", "-/release-requests/ci-rr-9"} {
			for _, project := range []string{"", "qits", "other"} {
				path := "/release/api/repositories/" + request
				want, _ := c.do("GET", path+"?project="+project, "")
				seen[want] = true
				for _, tail := range []string{"/test-report?", "/test-report/tests?", "/test-report/details?", "/test-report/changed-coverage?", "/size-report?", "/changes/contracts?", fmt.Sprintf("/test-report/tests/0?stepRunId=%d&", run)} {
					if code, body := c.do("GET", path+tail+"project="+project, ""); code != want {
						t.Errorf("%s, %s%sproject=%s: %d %v, the request itself %d", who, path, tail, project, code, body, want)
					}
				}
			}
		}
	}
	for _, code := range []int{200, 401, 403, 404} {
		if !seen[code] {
			t.Errorf("no caller got %d", code)
		}
	}
}

// A request's size report through every state (qits-6145): NO_REPORT, NO_SIZES,
// AVAILABLE (outdated and current, with durable released baseline surviving
// pruning), and PRUNED (preserving durable totals and categories).
func TestTheSizeReportIsRead(t *testing.T) {
	env, _, nonce := reporting(t)
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")}
	const sizePath = "/release/api/repositories/-/release-requests/ci-rr-1/size-report"
	get := func(want int) map[string]any {
		t.Helper()
		code, body := agent.do("GET", sizePath, "")
		if code != want {
			t.Fatalf("%s: %d %v", sizePath, code, body)
		}
		return body
	}

	// NO_REPORT: before any report step uploads.
	got := get(200)
	if got["report"] != nil || got["state"] != "NO_REPORT" || got["producer"] != nil || got["totals"] != nil ||
		len(got["categories"].([]any)) != 0 || len(got["entries"].([]any)) != 0 || got["released"] != nil {
		t.Fatalf("NO_REPORT: %v", got)
	}

	// NO_SIZES: report uploaded without sizes.
	upload(t, env, nonce, `{"warnings":0,"tests":[]}`)
	got = get(200)
	if got["report"] == nil || got["state"] != "NO_SIZES" || got["producer"] != nil || got["totals"] != nil ||
		len(got["categories"].([]any)) != 0 || len(got["entries"].([]any)) != 0 {
		t.Fatalf("NO_SIZES: %v", got)
	}

	// Seed a prior finalized real release whose payload was already pruned,
	// leaving only durable size_summary on release_report.
	exec(t, env, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
		values ('prev-rel', 'r1', 'p1', 'ci', 0, 'ci-rr-0', 'f', 'main', 'FINALIZED', now() - interval '20 days', now() - interval '20 days')`)
	exec(t, env, `insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at, tagged_at)
		values ('prev-rel', 'oldsha', 'REAL', 'FINALIZED', '2026.1.1', '2026.1.1', '{}', now() - interval '20 days', now() - interval '20 days', now() - interval '20 days')`)
	exec(t, env, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, size_bytes, size_compressed_bytes, size_summary, payload, bytes, pruned_at)
		values ('prev-rel', 1, 'oldsha', now() - interval '20 days', 2, 0, 0, 10, 1000, 300,
			'{"producer":"angular-esbuild","totals":{"rawBytes":1000,"compressedBytes":300},"categories":[{"category":"initial","rawBytes":1000,"compressedBytes":300,"count":1}],"entries":[{"name":"main.js","category":"initial","rawBytes":1000,"compressedBytes":300}]}',
			'{}', 0, now() - interval '5 days')`)

	// AVAILABLE: upload report with sizes.
	upload(t, env, nonce, `{"warnings":0,"tests":[],"sizes":{"producer":"angular-esbuild","totals":{"rawBytes":1200,"compressedBytes":350},
		"categories":[{"category":"initial","rawBytes":1200,"compressedBytes":350,"count":1}],
		"entries":[{"name":"main.js","file":"browser/main-ABC12345.js","category":"initial","rawBytes":1200,"compressedBytes":350,"entryPoint":"src/main.ts",
			"inputs":[{"path":"src/main.ts","group":"src","bytes":1200}],"truncatedInputs":0}]}}`)

	// Initially outdated because merged_sha differs from step sha ('abc').
	got = get(200)
	if got["state"] != "AVAILABLE" || field(got, "report", "outdated") != true || got["producer"] != "angular-esbuild" ||
		field(got, "totals", "rawBytes") != 1200.0 || field(got, "totals", "compressedBytes") != 350.0 ||
		len(got["entries"].([]any)) != 1 || field(got, "released", "version") != "2026.1.1" ||
		field(got, "released", "totals", "rawBytes") != 1000.0 {
		t.Fatalf("AVAILABLE (outdated): %v", got)
	}

	// Current commit: outdated becomes false.
	exec(t, env, `update release_request set merged_sha = 'abc'`)
	got = get(200)
	if got["state"] != "AVAILABLE" || field(got, "report", "outdated") != false {
		t.Fatalf("AVAILABLE (current): %v", got)
	}

	// PRUNED: payload cleared, durable summary and released baseline survive.
	exec(t, env, `update release_report set payload = '{}', bytes = 0, pruned_at = now() where request_id <> 'prev-rel'`)
	got = get(200)
	if got["state"] != "PRUNED" || field(got, "report", "prunedAt") == nil || got["producer"] != "angular-esbuild" ||
		field(got, "totals", "rawBytes") != 1200.0 || len(got["categories"].([]any)) != 1 ||
		len(got["entries"].([]any)) != 0 || field(got, "released", "version") != "2026.1.1" {
		t.Fatalf("PRUNED: %v", got)
	}
}
