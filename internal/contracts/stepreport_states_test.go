package contracts_test

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider state of the report step's upload (qits-5225): the caller has
// no token, only the nonce of its running step.
const stateReporting = "a mirrored release request whose report step runs"

// The provider state of the release commit step's generated files read
// (qits-6230): the caller has no token, only the nonce of its running step.
const stateReleaseCommitting = "a release request whose release commit step runs"

// The provider states of the reads of a request's test report. In each the
// build of the request ended; the report is what its step 105 stored.
const (
	stateReport   = "a release request with a test report"
	stateNoReport = "a release request without a test report"
	// The request folded again since, and its report took the place of the
	// one of step 95.
	stateOutdatedReport = "a release request whose newer test report is outdated"
	statePrunedReport   = "a release request whose test report was pruned"
	// The other answers of the changed lines no test ran (qits-5227), beside
	// those of the states above.
	stateChangesCovered = "a release request whose changed lines a test ran"
	stateChangesInPart  = "a release request whose changed lines are compared in part"
	stateNoCoverage     = "a release request whose test report has no coverage"
	stateNoSizes        = "a release request whose test report has no sizes"
)

func (s *states) stepReportStates() map[string]func() params {
	p := params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "stepRunId": "105"}
	return map[string]func() params{stateReport: func() params {
		s.testReport(foldSHA)
		return p
	}, stateNoReport: func() params {
		s.green()
		return p
	}, stateOutdatedReport: func() params {
		s.testReport(sourceSHA)
		heads := `[{"branch": "main", "sha": "` + mainSHA + `"}, {"branch": "` + sourceBranch + `", "sha": "` + sourceSHA + `"}]`
		s.exec(`insert into release_request_fold (request_id, started_at, finished_at, outcome, sha, parents, heads) values ($1, $2, $2, 'FOLDED', $3, '{}', $4)`,
			requestID, instant(-50), sourceSHA, heads)
		return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "stepRunId": "95"}
	}, statePrunedReport: func() params {
		s.testReport(foldSHA)
		s.exec(`delete from release_report_test`)
		s.exec(`update release_report set payload = '{}', bytes = 0, pruned_at = $1`, instant(15*24*3600))
		return p
	}, stateChangesCovered: func() params {
		s.testReport(foldSHA)
		s.changedClock("@@ -30 +30 @@ func Zone() string {\n-\treturn \"\"\n+\treturn zone\n", false)
		return p
	}, stateChangesInPart: func() params {
		s.testReport(foldSHA)
		s.changedClock("", true)
		return p
	}, stateNoCoverage: func() params {
		s.testReport(foldSHA)
		s.exec(`update release_report set lines = null, covered = null, payload = '{"warnings": 0, "coverage": {"unmeasured": [".qits-reports/jacoco.exec"], "files": []}}' where request_id = $1`, requestID)
		return p
	}, stateNoSizes: func() params {
		s.testReport(foldSHA)
		s.exec(`update release_report set size_bytes = null, size_compressed_bytes = null, size_summary = null, payload = payload - 'sizes' where request_id = $1`, requestID)
		return p
	}, stateReporting: func() params {
		s.building(apigen.ReleaseStepStateRunning.String(), 2048, true)
		nonce := strings.Repeat("5", 32)
		s.exec(`update release_step_run set state = $1, nonce = $2 where id = 105`, apigen.ReleaseStepStateRunning.String(), nonce)
		return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "stepNonce": nonce}
	}, stateReleaseCommitting: func() params {
		s.green()
		nonce := strings.Repeat("6", 32)
		const genFiles = `{"docs/release-notes/2026.1209.104500/CHANGELOG.md":"# contract-suite-app 2026.1209.104500\n\n_Initial release._\n\nassociated tickets:\n","docs/release-notes/2026.1209.104500/meta.json":"{\n  \"schemaVersion\": 1\n}\n"}`
		s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, generated_files, created_at, updated_at)
			values ($1, $2, $3, $4, $5, $5, '{}', 1, $6, $7, $7)`,
			requestID, foldSHA, requests.ModeReal, requests.StageCutting, appVersion, genFiles, instant(400))
		s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state, updated_at)
			values (201, $1, 'RELEASE_COMMIT', $2, $3, $4, $5, 1, 1, 'CHECKOUT', $6)`,
			requestID, appVersion, "/workspace/rel/"+appVersion+"-commit", "rel/"+qualifiedID+"/fold", foldSHA, instant(401))
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, nonce, created_at, updated_at)
			values (205, $1, 201, 1, 0, 'checkout', 'release commit', 'platform', $2, 'd', 'RUNNING', $3, $4, $4)`,
			requestID, foldSHA, nonce, instant(401))
		return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "stepNonce": nonce}
	}}
}

// clockDiff changes the lines 6 to 8 and 21 of clock/clock.go, which no test
// ran, and 30, which one did.
const clockDiff = `@@ -5,3 +5,6 @@ func Read() time.Time {
 	if frozen {
+		if at.IsZero() {
+			return epoch
+		}
 		return at
 	}
@@ -17,3 +20,3 @@ func Tick() {
 	for range ticks {
-		beat()
+		beat(now)
 	}
@@ -27 +30 @@ func Zone() string {
-	return ""
+	return zone
`

// changedClock is the request's change of clock/clock.go by diff, beside one
// of a file no coverage names.
func (s *states) changedClock(diff string, truncated bool) {
	file := func(path, before, after string) githost.FileChange {
		return githost.FileChange{Path: path, OldPath: nil, ChangeType: "MODIFIED", OldMode: ptr("100644"), NewMode: ptr("100644"),
			OldSha: ptr(strings.Repeat(before, 40)), NewSha: ptr(strings.Repeat(after, 40))}
	}
	s.env.Githost.Answer(testkit.ReadChanges, http.StatusOK, githost.Changes{Total: 2, Truncated: false,
		Files: []githost.FileChange{file("README.md", "1", "2"), file("clock/clock.go", "3", "4")}})
	s.env.Githost.Answer(testkit.ReadDiff, http.StatusOK, githost.FileDiff{Path: "clock/clock.go", ChangeType: "MODIFIED", Diff: diff, Truncated: truncated})
}

// testReport is a green request whose build stored a report made from sha,
// in a repository with the numbers of a release and of a green build.
func (s *states) testReport(sha string) {
	s.green()
	s.changedClock(clockDiff, false)
	const currentSizesSummary = `{"producer":"angular-esbuild","totals":{"rawBytes":412000,"compressedBytes":118500},` +
		`"categories":[{"category":"initial","rawBytes":242000,"compressedBytes":71000,"count":2},` +
		`{"category":"lazy","rawBytes":78000,"compressedBytes":22500,"count":1},` +
		`{"category":"asset","rawBytes":12000,"compressedBytes":6000,"count":1},` +
		`{"category":"server","rawBytes":80000,"compressedBytes":19000,"count":1}],` +
		`"entries":[{"name":"main.js","category":"initial","rawBytes":210000,"compressedBytes":63000},` +
		`{"name":"server/server.mjs","category":"server","rawBytes":80000,"compressedBytes":19000},` +
		`{"name":"chunk-settings.js","category":"lazy","rawBytes":78000,"compressedBytes":22500},` +
		`{"name":"styles.css","category":"initial","rawBytes":32000,"compressedBytes":8000},` +
		`{"name":"media/logo.svg","category":"asset","rawBytes":12000,"compressedBytes":6000}]}`
	const releasedSizesSummary = `{"producer":"angular-esbuild","totals":{"rawBytes":398000,"compressedBytes":114200},` +
		`"categories":[{"category":"initial","rawBytes":232000,"compressedBytes":68000,"count":2},` +
		`{"category":"lazy","rawBytes":74000,"compressedBytes":21200,"count":1},` +
		`{"category":"asset","rawBytes":12000,"compressedBytes":6000,"count":1},` +
		`{"category":"server","rawBytes":80000,"compressedBytes":19000,"count":1}],` +
		`"entries":[{"name":"main.js","category":"initial","rawBytes":200000,"compressedBytes":60000},` +
		`{"name":"server/server.mjs","category":"server","rawBytes":80000,"compressedBytes":19000},` +
		`{"name":"chunk-settings.js","category":"lazy","rawBytes":74000,"compressedBytes":21200},` +
		`{"name":"styles.css","category":"initial","rawBytes":32000,"compressedBytes":8000},` +
		`{"name":"media/logo.svg","category":"asset","rawBytes":12000,"compressedBytes":6000}]}`
	s.exec(`insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, payload, bytes)
		values ($1, 105, $2, $3, 4, 2, 1, 1320, 40, 31, 412000, 118500, $4, $5, 1800)`, requestID, sha, instant(300), currentSizesSummary, `{"warnings": 1,
		"coverage": {"unmeasured": ["web/dist/app.js"], "files": [{"path": "clock/clock.go", "lines": 40, "covered": 31, "uncovered": [[4, 9], [20, 22]]}]},
		"contracts": {"goldenMasters": true, "pacts": [{"file": "contract-suite-app_contract-suite-lib.json", "consumer": "contract-suite-app", "provider": "contract-suite-lib"}],
			"verifications": [{"file": "contract-suite-app.json", "provider": "contract-suite-app", "consumers": ["contract-suite-cli"]}]},
		"goldenMasterCoverage": {"operations": 1, "first": ["getClock"]},
		"sizes": {"producer": "angular-esbuild", "totals": {"rawBytes": 412000, "compressedBytes": 118500},
			"categories": [
				{"category": "initial", "rawBytes": 242000, "compressedBytes": 71000, "count": 2},
				{"category": "lazy", "rawBytes": 78000, "compressedBytes": 22500, "count": 1},
				{"category": "asset", "rawBytes": 12000, "compressedBytes": 6000, "count": 1},
				{"category": "server", "rawBytes": 80000, "compressedBytes": 19000, "count": 1}
			],
			"entries": [
				{"name": "main.js", "file": "browser/main-ABC12345.js", "category": "initial", "rawBytes": 210000, "compressedBytes": 63000, "entryPoint": "src/main.ts", "inputs": [
					{"path": "node_modules/@angular/core/fesm2022/core.mjs", "group": "@angular/core", "bytes": 128000},
					{"path": "src/app/app.ts", "group": "src/app", "bytes": 54000},
					{"path": "src/main.ts", "group": "src", "bytes": 28000}
				], "truncatedInputs": 0},
				{"name": "server/server.mjs", "file": "server/server.mjs", "category": "server", "rawBytes": 80000, "compressedBytes": 19000, "entryPoint": "src/server.ts", "inputs": [
					{"path": "node_modules/@angular/ssr/fesm2022/ssr.mjs", "group": "@angular/ssr", "bytes": 56000},
					{"path": "src/server.ts", "group": "src", "bytes": 24000}
				], "truncatedInputs": 0},
				{"name": "chunk-settings.js", "file": "browser/chunk-XYZ98765.js", "category": "lazy", "rawBytes": 78000, "compressedBytes": 22500, "entryPoint": "src/app/pages/settings/settings.routes.ts", "inputs": [
					{"path": "src/app/pages/settings/settings.page.ts", "group": "src/app/pages", "bytes": 52000},
					{"path": "node_modules/rxjs/dist/esm/internal/Observable.js", "group": "rxjs", "bytes": 26000}
				], "truncatedInputs": 0},
				{"name": "styles.css", "file": "browser/styles-DEF67890.css", "category": "initial", "rawBytes": 32000, "compressedBytes": 8000, "entryPoint": "angular:styles/global:styles", "inputs": [
					{"path": "src/styles.css", "group": "src", "bytes": 32000}
				], "truncatedInputs": 0},
				{"name": "media/logo.svg", "file": "browser/media/logo-11223344.svg", "category": "asset", "rawBytes": 12000, "compressedBytes": 6000, "entryPoint": "", "inputs": [], "truncatedInputs": 0}
			]}}`)
	s.exec(`insert into release_report_test (request_id, position, suite, name, file, status, duration_ms, message, stack, output) values
		($1, 0, 'example.test/x/clock', 'TestReads', '', 'passed', 20, '', '', ''),
		($1, 1, 'example.test/x/clock', 'TestTick', '', 'failed', 1250, 'Failed', '', 'clock_test.go:19: too late'),
		($1, 2, 'example.test/x/clock', 'TestZone', '', 'skipped', 0, 'no zone data here', '', ''),
		($1, 3, 'src/app/clock.spec.ts', 'shows <b>12:00</b>', 'src/app/clock.spec.ts', 'error', 50, $2, $3, 'rendered')`,
		requestID, "Error: expected 12:00\nreceived 11:59", "at src/app/clock.spec.ts:12:5")
	s.exec(`insert into release_report_totals (repo_id, basis, qualified_id, sha, at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, suites) values
		($1, 'GREEN', $2, $3, $4, 3, 0, 1, 950, 40, 31, 398000, 114200, $5, '{}')`, repoID, qualifiedID, earlierSHA, instant(-3600), releasedSizesSummary)
	// The release main stood on when the request folded (qits-5227).
	s.insertRequest(request{id: otherRequestID, qualifiedID: shortSlug + "-rr-0", number: 0, state: requests.Finalized, mergedSHA: ptr(mainSHA),
		version: ptr(appVersion), created: instant(-9000), updated: instant(-7000)})
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at, merged_sha, merged_at, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5, '{}', 1, $2, $6, $2, $7, $6, $7)`,
		otherRequestID, mainSHA, requests.ModeReal, requests.StageFinalized, appVersion, instant(-7200), instant(-7000))
	s.exec(`insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, payload, bytes)
		values ($1, 85, $2, $3, 3, 0, 1, 900, 38, 30, 398000, 114200, $4, '{}', 0)`, otherRequestID, mainSHA, instant(-7300), releasedSizesSummary)
}
