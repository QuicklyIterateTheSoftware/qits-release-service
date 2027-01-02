package requests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A repository with zero manifest edits (such as go-service, go-library, oci,
// or a project wrapper) still receives a release(<version>) commit containing
// docs/release-notes/<version>/CHANGELOG.md and meta.json before tagging and
// merging to main, and generated_files is cleared from release_release once
// finalized.
func TestZeroManifestEditRepoCommitsReleaseNotesAndClearsGeneratedFiles(t *testing.T) {
	_, s, gh := setup(t)
	s.Releases = githost.New(gh.URL, testkit.Tokens("service-bearer"))
	s.Domain = "example.test"
	gh.SetFile(repo, "go.mod", "module qits.example.test/qits-ci-service\n\ngo 1.27\n")
	gh.PushMessage(repo, "ticket/qits-6230", "feat(qits-6230): commit release notes in repo", "main.go")

	v := open(t, s, "ticket/qits-6230").Request
	fold := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)

	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.Version == nil {
		t.Fatalf("state=%s version=%v detail=%s", got.State, got.Version, text(got.Detail))
	}
	version := *got.Version
	sha := gh.Tag(repo, version)
	if sha == "" || sha == fold {
		t.Fatalf("expected dedicated release commit for zero-manifest-edit repo, got tag sha=%q fold=%q", sha, fold)
	}
	if !slices.Equal(gh.Parents(repo, sha), []string{fold}) {
		t.Fatalf("parents=%v, want [%s]", gh.Parents(repo, sha), fold)
	}
	prefix := release.ReleaseNotesPrefix(version)
	files := gh.Committed(sha)
	if len(files) != 2 {
		t.Fatalf("expected exactly CHANGELOG.md and meta.json, got %v", sortedMapKeys(files))
	}
	if !strings.Contains(files[prefix+"CHANGELOG.md"], "# qits-ci-service "+version) ||
		!strings.Contains(files[prefix+"CHANGELOG.md"], "associated tickets: `qits-6230`") {
		t.Fatalf("unexpected CHANGELOG.md:\n%s", files[prefix+"CHANGELOG.md"])
	}
	var meta struct {
		SchemaVersion  int      `json:"schemaVersion"`
		Repository     string   `json:"repository"`
		ProjectSlug    string   `json:"projectSlug"`
		Version        string   `json:"version"`
		Tag            string   `json:"tag"`
		FoldSha        string   `json:"foldSha"`
		SourceBranches []string `json:"sourceBranches"`
		Tickets        []string `json:"tickets"`
		Reports        []string `json:"reports"`
		ReleaseRequest struct {
			ID          string `json:"id"`
			QualifiedID string `json:"qualifiedId"`
			URL         string `json:"url"`
		} `json:"releaseRequest"`
	}
	if err := json.Unmarshal([]byte(files[prefix+"meta.json"]), &meta); err != nil {
		t.Fatalf("meta.json invalid JSON: %v\n%s", err, files[prefix+"meta.json"])
	}
	if meta.SchemaVersion != 1 || meta.Repository != "qits-ci-service" || meta.ProjectSlug != "qits" ||
		meta.Version != version || meta.Tag != version || meta.FoldSha != fold ||
		meta.ReleaseRequest.ID != v.ID || meta.ReleaseRequest.QualifiedID != v.QualifiedID ||
		meta.ReleaseRequest.URL != "https://qits.example.test/releases/requests/"+v.QualifiedID ||
		!slices.Equal(meta.SourceBranches, []string{"ticket/qits-6230"}) ||
		!slices.Equal(meta.Tickets, []string{"qits-6230"}) ||
		len(meta.Reports) != 0 {
		t.Fatalf("unexpected meta.json: %+v", meta)
	}

	// generated_files must be cleared once finalized to avoid DB bloat.
	var gen []byte
	if err := s.DB.QueryRow(ctx, `select generated_files from release_release where request_id = $1`, v.ID).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	if len(gen) != 0 {
		t.Fatalf("expected generated_files to be NULL on FINALIZED release, got %d bytes", len(gen))
	}
}

// All built-in dynamic exporters (tests.json, sizes.json, parity.json, and any
// future release_request_report kind without wiring changes) export
// deterministically into docs/release-notes/<version>/ and are indexed in
// meta.json.
func TestDynamicReportExportersAndFutureKindAutoExport(t *testing.T) {
	_, s, gh := releasing(t)
	s.Domain = "example.test"

	// First release seeds previous baselines for tests, sizes, and parity.
	gh.PushMessage(repo, "ticket/qits-1", "feat(qits-1): seed baselines", "a.go")
	v1 := open(t, s, "ticket/qits-1").Request
	fold1 := *v1.MergedSha
	const baseSizeSummary = `{"producer":"angular-esbuild","totals":{"rawBytes":100000,"compressedBytes":30000},"categories":[{"category":"initial","rawBytes":100000,"compressedBytes":30000,"count":1}],"entries":[{"name":"main.js","category":"initial","rawBytes":100000,"compressedBytes":30000}]}`
	if _, err := s.DB.Exec(ctx, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, payload, bytes)
		values ($1, 1, $2, now(), 10, 0, 0, 500, 100, 80, 100000, 30000, $3, '{}', 0)`, v1.ID, fold1, baseSizeSummary); err != nil {
		t.Fatal(err)
	}
	baseParity, _ := json.Marshal(parity.Report{
		Repository:    "qits-ci-service",
		Counterpart:   "qits-landing-app",
		CounterpartAt: "release 2026.1.1",
		Entries: []parity.Entry{
			{Provider: "qits-ci", OperationID: "oldOp", MadeBy: "qits-ci-service", LackedBy: "qits-landing-app", Status: apigen.ParityStatusUnmatched.String()},
		},
	})
	if _, err := s.DB.Exec(ctx, `insert into release_request_report (request_id, sha, kind, repo_id, payload, created_at)
		values ($1, $2, 'parity', $3, $4, now())`, v1.ID, fold1, repo, baseParity); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v1, requests.VerdictGreen, "")
	evaluate(t, s, v1)
	r1 := get(t, s, v1.ID)
	if r1.State != requests.Finalized {
		t.Fatalf("r1 state=%s", r1.State)
	}

	// Second release attaches step report (with tests, coverage, sizes), parity
	// report, AND a brand-new future release_request_report kind ("security-audit")
	// plus a colliding kind ("tests") that must fall back to "report-tests.json".
	gh.PushMessage(repo, "ticket/qits-2", "feat(qits-2): export reports", "b.go")
	v2 := open(t, s, "ticket/qits-2").Request
	fold2 := *v2.MergedSha
	const curSizeSummary = `{"producer":"angular-esbuild","totals":{"rawBytes":112000,"compressedBytes":32500},"categories":[{"category":"initial","rawBytes":112000,"compressedBytes":32500,"count":1}],"entries":[{"name":"main.js","category":"initial","rawBytes":112000,"compressedBytes":32500}]}`
	const stepPayload = `{"warnings":2,"coverage":{"unmeasured":["gen/x.go"],"files":[{"path":"b.go","lines":120,"covered":102,"uncovered":[[1,18]]}]},"goldenMasterCoverage":{"operations":1,"first":["getFoo"]},"contracts":{"goldenMasters":true,"pacts":[],"verifications":[]},"sizes":{"producer":"angular-esbuild","totals":{"rawBytes":112000,"compressedBytes":32500},"categories":[{"category":"initial","rawBytes":112000,"compressedBytes":32500,"count":1}],"entries":[{"name":"main.js","file":"browser/main-ABC.js","category":"initial","rawBytes":112000,"compressedBytes":32500,"inputs":[{"path":"src/main.ts","group":"src","bytes":112000}],"truncatedInputs":0}]}}`
	if _, err := s.DB.Exec(ctx, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, payload, bytes)
		values ($1, 2, $2, now(), 15, 1, 1, 620, 120, 102, 112000, 32500, $3, $4, 1000)`, v2.ID, fold2, curSizeSummary, stepPayload); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `insert into release_report_test (request_id, position, suite, name, file, status, duration_ms, message, stack, output) values
		($1, 0, 'pkg/a', 'TestPassingShouldBeOmitted', 'a_test.go', 'passed', 5, '', '', ''),
		($1, 1, 'pkg/b', 'TestFailedOne', 'b_test.go', 'failed', 40, E'boom line 1\nboom line 2', 'stack', 'out'),
		($1, 2, 'pkg/b', 'TestSkippedOne', 'b_test.go', 'skipped', 0, 'not applicable', '', '')`, v2.ID); err != nil {
		t.Fatal(err)
	}
	curParity, _ := json.Marshal(parity.Report{
		Repository:    "qits-ci-service",
		Counterpart:   "qits-landing-app",
		CounterpartAt: "release 2026.1.1",
		Entries: []parity.Entry{
			{Provider: "qits-ci", OperationID: "newOp", MadeBy: "qits-ci-service", LackedBy: "qits-landing-app", Status: apigen.ParityStatusUnmatched.String()},
		},
	})
	if _, err := s.DB.Exec(ctx, `insert into release_request_report (request_id, sha, kind, repo_id, payload, created_at) values
		($1, $2, 'parity', $3, $4, now()),
		($1, $2, 'security-audit', $3, '{"z":1,"a":{"d":4,"b":2}}', now()),
		($1, $2, 'tests', $3, '{"custom":"from-request-report"}', now()),
		($1, $2, '../invalid', $3, '{"bad":true}', now())`, v2.ID, fold2, repo, curParity); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v2, requests.VerdictGreen, "")
	evaluate(t, s, v2)
	r2 := get(t, s, v2.ID)
	if r2.State != requests.Finalized || r2.Version == nil {
		t.Fatalf("r2 state=%s detail=%s", r2.State, text(r2.Detail))
	}
	version := *r2.Version
	prefix := release.ReleaseNotesPrefix(version)
	files := gh.Committed(gh.Tag(repo, version))

	var meta struct {
		Reports []string `json:"reports"`
	}
	if err := json.Unmarshal([]byte(files[prefix+"meta.json"]), &meta); err != nil {
		t.Fatalf("meta.json: %v", err)
	}
	for _, wantReport := range []string{"parity.json", "report-tests.json", "security-audit.json", "sizes.json", "tests.json"} {
		if !slices.Contains(meta.Reports, wantReport) {
			t.Errorf("meta.json reports=%v missing %q", meta.Reports, wantReport)
		}
		if files[prefix+wantReport] == "" {
			t.Errorf("missing committed file %s%s", prefix, wantReport)
		}
	}
	// Invalid kind must never be written.
	for k := range files {
		if strings.Contains(k, "invalid") {
			t.Errorf("invalid report kind leaked into commit: %q", k)
		}
	}

	// Verify tests.json: concise summary, deltas, non-passing only (first line), no passing tests, no coverage.files line arrays.
	testsJSON := files[prefix+"tests.json"]
	if strings.Contains(testsJSON, "TestPassingShouldBeOmitted") || strings.Contains(testsJSON, "boom line 2") || strings.Contains(testsJSON, `"uncovered"`) {
		t.Errorf("tests.json leaked passing test, multiline message, or per-file coverage array:\n%s", testsJSON)
	}
	for _, want := range []string{`"tests": 15`, `"testsDelta": 5`, `"coveragePercent": 85`, `"measuredFiles": 1`, `"TestFailedOne"`, `"boom line 1"`, `"TestSkippedOne"`} {
		if !strings.Contains(testsJSON, want) {
			t.Errorf("tests.json missing %q:\n%s", want, testsJSON)
		}
	}

	// Verify sizes.json: compact summary without verbose inputs array + baseline delta.
	sizesJSON := files[prefix+"sizes.json"]
	if strings.Contains(sizesJSON, `"inputs"`) {
		t.Errorf("sizes.json should not include verbose inputs array:\n%s", sizesJSON)
	}
	for _, want := range []string{`"rawBytes": 112000`, `"rawBytes": 12000`, `"compressedBytes": 2500`, `"version": "` + *r1.Version + `"`} {
		if !strings.Contains(sizesJSON, want) {
			t.Errorf("sizes.json missing %q:\n%s", want, sizesJSON)
		}
	}

	// Verify parity.json: baseline + added/closed deltas.
	parityJSON := files[prefix+"parity.json"]
	for _, want := range []string{`"newOp"`, `"oldOp"`, `"` + apigen.ParityClosedEntryDtoNowMatched.String() + `"`, `"version": "` + *r1.Version + `"`} {
		if !strings.Contains(parityJSON, want) {
			t.Errorf("parity.json missing %q:\n%s", want, parityJSON)
		}
	}

	// Verify dynamic future kind security-audit.json has canonical sorted keys & 2-space indent.
	wantAudit := "{\n  \"a\": {\n    \"b\": 2,\n    \"d\": 4\n  },\n  \"z\": 1\n}\n"
	if files[prefix+"security-audit.json"] != wantAudit {
		t.Errorf("security-audit.json =\n%s\nwant:\n%s", files[prefix+"security-audit.json"], wantAudit)
	}
}

// Rolling upgrade safety: when an older release-tools image fails with the
// legacy "read differently than the plan" message on a release carrying
// generated_files, requests.Service falls back transparently to githost's
// commit API. When the new binary fails with "differ from the plan", it does
// NOT fall back.
func TestRollingUpgradeFallbackFromLegacyReleaseTools(t *testing.T) {
	t.Run("legacy release-tools falls back to githost", func(t *testing.T) {
		_, s, gh := releasing(t)
		var logs bytes.Buffer
		s.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		s.Committer = &committer{
			s:     s,
			state: requests.PhaseFailed,
			says:  "checkout/release commit failed: qits-release: the release commit is refused: the fold's manifests read differently than the plan: 1 file(s) made, 3 planned",
		}
		v := toReady(t, s, gh)
		got := get(t, s, v.ID)
		if got.State != requests.Finalized || got.Version == nil {
			t.Fatalf("expected transparent fallback to finalize, got state=%s detail=%s", got.State, text(got.Detail))
		}
		prefix := release.ReleaseNotesPrefix(*got.Version)
		files := gh.Committed(gh.Tag(repo, *got.Version))
		if files["pom.xml"] == "" || files[prefix+"CHANGELOG.md"] == "" || files[prefix+"meta.json"] == "" {
			t.Fatalf("fallback commit missing files: %v", sortedMapKeys(files))
		}
		if !strings.Contains(logs.String(), "falling back to githost commit API") {
			t.Fatalf("expected warning log for fallback, got %q", logs.String())
		}
	})

	t.Run("new binary mismatch does not fall back", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Committer = &committer{
			s:     s,
			state: requests.PhaseFailed,
			says:  "checkout/release commit failed: qits-release: the release commit is refused: the release commit files differ from the plan: 1 file(s) made, 3 planned",
		}
		v := toReady(t, s, gh)
		got := get(t, s, v.ID)
		if got.State != requests.Failed || !strings.Contains(text(got.Detail), "differ from the plan") {
			t.Fatalf("expected failure without fallback, got state=%s detail=%s", got.State, text(got.Detail))
		}
	})
}

// publishChangelog reuses the exact committed docs/release-notes/<version>/CHANGELOG.md
// without re-rendering when publishing @changelog/<repo>/-/<version>.
func TestPublishChangelogReusesExactCommittedMarkdown(t *testing.T) {
	_, s, gh := releasing(t)
	reg := newFakeChangelogRegistry(t)
	tok := &fakeTokenSource{}
	tickets := fakeTicketReader{items: map[string]string{"qits-6230": "Original Title"}}
	wireChangelogPublisher(t, s, reg, tok, tickets)

	gh.PushMessage(repo, "ticket/qits-6230", "feat(qits-6230): reuse committed changelog", "a.go")
	v := open(t, s, "ticket/qits-6230").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)

	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.Version == nil {
		t.Fatalf("state=%s detail=%s", got.State, text(got.Detail))
	}
	if len(reg.uploads) != 1 {
		t.Fatalf("got %d uploads, want 1", len(reg.uploads))
	}
	prefix := release.ReleaseNotesPrefix(*got.Version)
	committed := gh.Committed(gh.Tag(repo, *got.Version))[prefix+"CHANGELOG.md"]
	if committed == "" {
		t.Fatal("missing committed CHANGELOG.md")
	}
	if reg.uploads[0].markdown != committed {
		t.Fatalf("published @changelog differs from committed CHANGELOG.md:\npublished:\n%s\ncommitted:\n%s", reg.uploads[0].markdown, committed)
	}
}

type failingExporter struct{}

func (failingExporter) Name() string { return "broken" }
func (failingExporter) Export(context.Context, requests.ReleaseNotesInput) ([]requests.ReportFile, error) {
	return nil, errors.New("boom")
}

type hugeExporter struct{ count, size int }

func (h hugeExporter) Name() string { return "huge" }
func (h hugeExporter) Export(context.Context, requests.ReleaseNotesInput) ([]requests.ReportFile, error) {
	var out []requests.ReportFile
	for i := range h.count {
		out = append(out, requests.ReportFile{
			Filename: fmt.Sprintf("rep-%02d.json", i),
			Content:  []byte(`{"data":"` + strings.Repeat("a", h.size) + `"}` + "\n"),
		})
	}
	return out, nil
}

// RenderReleaseNotes is deterministic, isolates failing exporters, caps
// individual reports at 256 KiB, and caps the total bundle at 1 MiB.
func TestRenderReleaseNotesDeterminismFaultIsolationAndCaps(t *testing.T) {
	in := requests.ReleaseNotesInput{
		Request:    store.ReleaseRequest{ID: "req-1", QualifiedID: "ci-rr-1"},
		Repository: "qits-ci-service",
		Version:    "2027.102.120000",
		Tag:        "2027.102.120000",
		FoldSha:    strings.Repeat("a", 40),
		Domain:     "example.test",
		ChangedCoverage: &apigen.ReleaseRequestChangedCoverageDto{
			State: apigen.ChangedCoverageStateNoCoverage,
		},
		ContractChanges: &apigen.ReleaseRequestContractChangesDto{
			State: apigen.ContractChangesStateNoContracts,
		},
	}
	var warned int
	warn := func(string, ...any) { warned++ }
	exporters := append(requests.DefaultReportExporters(), failingExporter{}, hugeExporter{count: 6, size: 220 << 10})
	first := requests.RenderReleaseNotes(ctx, in, exporters, warn)
	second := requests.RenderReleaseNotes(ctx, in, exporters, nil)
	if warned == 0 {
		t.Fatal("expected failing exporter to log a warning")
	}
	if len(first) != len(second) {
		t.Fatalf("non-deterministic file count: %d vs %d", len(first), len(second))
	}
	total := 0
	for k, v := range first {
		if second[k] != v {
			t.Fatalf("non-deterministic output for %s", k)
		}
		if len(v) > 256<<10 {
			t.Fatalf("%s exceeded 256 KiB: %d", k, len(v))
		}
		total += len(v)
	}
	if total > 1<<20 {
		t.Fatalf("total bundle exceeded 1 MiB: %d", total)
	}
	prefix := release.ReleaseNotesPrefix(in.Version)
	if first[prefix+"CHANGELOG.md"] == "" || first[prefix+"meta.json"] == "" {
		t.Fatalf("core files missing: %v", sortedMapKeys(first))
	}
	if _, ok := first[prefix+"changed-coverage.json"]; ok {
		t.Error("changed-coverage.json should be omitted for NO_COVERAGE")
	}
	if _, ok := first[prefix+"contracts.json"]; ok {
		t.Error("contracts.json should be omitted for NO_CONTRACTS")
	}
	// Oversized single report (>256 KiB) is deterministically truncated.
	oversized := requests.RenderReleaseNotes(ctx, in, []requests.ReportExporter{hugeExporter{count: 1, size: 300 << 10}}, nil)
	if !strings.Contains(oversized[prefix+"rep-00.json"], `"truncated": true`) {
		t.Fatalf("expected truncated stub for >256 KiB report, got %q", oversized[prefix+"rep-00.json"])
	}
}

func sortedMapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
