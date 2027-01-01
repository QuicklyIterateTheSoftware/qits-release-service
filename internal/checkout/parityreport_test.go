package checkout_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// parityLog is what a parity check that found one unmatched operation
// prints.
func parityLog() string {
	r := parity.Report{Repository: "qits-landing-app", Counterpart: "qits-platform-access-monorepo", CounterpartAt: "release 2026.101.1",
		Entries: []parity.Entry{{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: "qits-landing-app",
			LackedBy: "qits-platform-access-monorepo", Status: apigen.ParityStatusUnmatched.String(), Pact: "pacts/qits-landing-app_qits-ci-service.json"}}}
	return strings.Join(r.Lines(""), "\n") + "\n"
}

// paritied lets the parity check exit with code having printed log.
func (f *fixture) paritied(id, log string, code int) {
	f.t.Helper()
	lease := f.leaseOf(f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep))
	f.sys.mu.Lock()
	f.sys.logs[lease] = f.sys.bind(lease, log)
	f.sys.mu.Unlock()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep, code, false)
}

// The parity check's report is stored at its fold commit whether the
// check passed or refused the fold (qits-3721); a step that printed none
// stores nothing and keeps its verdict.
func TestTheParityReportIsStoredWhateverTheVerdict(t *testing.T) {
	parallel(t)
	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			f := newFixture(t)
			r, sha := f.prepared()
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
			f.paritied(r.ID, "reading the pacts\n"+parityLog(), code)
			row, err := f.q.GetReport(f.ctx, store.GetReportParams{RequestID: r.ID, Sha: sha, Kind: checkout.ReportParity})
			if err != nil {
				t.Fatalf("exit %d: %v", code, err)
			}
			var got parity.Report
			if err := json.Unmarshal(row.Payload, &got); err != nil || row.RepoID != r.RepoID || len(got.Entries) != 1 ||
				got.Entries[0].OperationID != "getRun" || got.Unmatched() != 1 {
				t.Fatalf("exit %d: %+v %+v %v", code, row, got, err)
			}
			want := apigen.ReleaseStepStateSucceeded.String()
			if code != 0 {
				want = apigen.ReleaseStepStateFailed.String()
			}
			if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep); s.State.String() != want {
				t.Fatalf("exit %d: %+v", code, s)
			}
		})
	}

	t.Run("no report", func(t *testing.T) {
		f := newFixture(t)
		r, sha := f.prepared()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		f.paritied(r.ID, "qits-release: qits-x declares no contracts.mirror, so pact parity is not checked\n", 0)
		if rows, err := f.q.ListRequestReports(f.ctx, store.ListRequestReportsParams{RequestID: r.ID, Sha: sha}); err != nil || len(rows) != 0 {
			t.Fatalf("%v %v", rows, err)
		}
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			t.Fatalf("%+v", s)
		}
	})
}

// Each entry of a stored report names the commit that added it and its
// tickets (qits-3721): the request's own pacts read at the fold, the
// counterpart's at the release the check read; a pact file the githost
// cannot trace leaves its entries unattributed, and a githost that does
// not answer stores the report all the same.
func TestTheParityReportNamesTheCommitOfEachEntry(t *testing.T) {
	parallel(t)
	landingPact, cliPact := "pacts/qits-landing-app_qits-ci-service.json", "pacts/qits-platform-access-monorepo_qits-ci-service.json"
	log := func() string {
		r := parity.Report{Repository: "qits-landing-app", Counterpart: "qits-platform-access-monorepo", CounterpartAt: "release 2026.101.1",
			Entries: []parity.Entry{
				{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: "qits-landing-app", LackedBy: "qits-platform-access-monorepo",
					Status: apigen.ParityStatusUnmatched.String(), Pact: landingPact},
				{Provider: "qits-ci-service", OperationID: "retryRun", MadeBy: "qits-platform-access-monorepo", LackedBy: "qits-landing-app",
					Status: apigen.ParityStatusIgnored.String(), Reason: "the CLI only", Pact: cliPact},
				{Provider: "qits-idp-service", OperationID: "whoAmI", MadeBy: "qits-landing-app", LackedBy: "qits-platform-access-monorepo",
					Status: apigen.ParityStatusUnmatched.String(), Pact: "pacts/qits-landing-app_qits-idp-service.json"},
			}}
		return strings.Join(r.Lines(""), "\n") + "\n"
	}
	stored := func(t *testing.T, f *fixture, id, sha string) parity.Report {
		t.Helper()
		row, err := f.q.GetReport(f.ctx, store.GetReportParams{RequestID: id, Sha: sha, Kind: checkout.ReportParity})
		var got parity.Report
		if err == nil {
			err = json.Unmarshal(row.Payload, &got)
		}
		if err != nil || len(got.Entries) != 3 {
			t.Fatalf("%+v %v", got, err)
		}
		return got
	}

	t.Run("attributed", func(t *testing.T) {
		f := newFixture(t)
		r, sha := f.prepared()
		f.sibling("repo-cli", parity.CLI)
		f.gh.mu.Lock()
		f.gh.intros = map[string]githost.Introductions{
			r.RepoID + " " + landingPact: {Introductions: []githost.Introduction{{OperationID: "getRun", Hash: "a1", ShortHash: "a1",
				Subject: "feat(qits-7): show a run", AuthorName: "dev", Date: "2026-01-01T00:00:00Z", QualifiedIDs: []string{"qits-7"}}}},
			"repo-cli " + cliPact: {Introductions: []githost.Introduction{{OperationID: "retryRun", Hash: "b2", ShortHash: "b2",
				Subject: "feat(qits-8, qits-9): retry a run", QualifiedIDs: []string{"qits-8", "qits-9"}}}},
		}
		f.gh.mu.Unlock()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		f.paritied(r.ID, log(), 1)
		got := stored(t, f, r.ID, sha)
		if in := got.Entries[0].Introduction; in == nil || in.Sha != "a1" || in.Subject != "feat(qits-7): show a run" || in.Author != "dev" ||
			!slices.Equal(in.Tickets, []string{"qits-7"}) {
			t.Errorf("getRun: %+v", in)
		}
		if in := got.Entries[1].Introduction; in == nil || in.Sha != "b2" || !slices.Equal(in.Tickets, []string{"qits-8", "qits-9"}) {
			t.Errorf("retryRun: %+v", in)
		}
		if got.Entries[2].Introduction != nil {
			t.Errorf("whoAmI, untraced: %+v", got.Entries[2].Introduction)
		}
		f.gh.mu.Lock()
		reads := slices.Clone(f.gh.introReads)
		f.gh.mu.Unlock()
		want := []string{r.RepoID + " " + sha + " " + landingPact, "repo-cli refs/tags/2026.101.1 " + cliPact,
			r.RepoID + " " + sha + " pacts/qits-landing-app_qits-idp-service.json"}
		if !slices.Equal(reads, want) {
			t.Errorf("reads %q\nwant %q", reads, want)
		}
	})

	t.Run("githost down", func(t *testing.T) {
		f := newFixture(t)
		r, sha := f.prepared()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep))
		f.sys.mu.Lock()
		f.sys.logs[lease] = f.sys.bind(lease, log())
		f.sys.mu.Unlock()
		f.gh.setDown(true)
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep, 0, false)
		f.gh.setDown(false)
		for _, e := range stored(t, f, r.ID, sha).Entries {
			if e.Introduction != nil {
				t.Errorf("attributed with the githost down: %+v", e)
			}
		}
	})
}

const jobsSpec = `openapi: 3.1.0
paths:
  /jobs/api/jobs:
    get:
      operationId: listJobs
      x-qits-action: { version: 1, command: jobs list, summary: Every job }
      responses: { "200": { description: OK, content: { application/json: { schema: { type: array, items: { type: object } } } } } }
  /jobs/api/jobs/{jobId}:
    get: { operationId: getJob }
    delete: { operationId: deleteJob, x-qits-no-action: Only a page deletes a job. }
    patch: { operationId: renameJob }
`

const jobsCommand = "| `jobs show` | `GET /jobs/api/jobs/{id}` | hand-written |\n"

// What the CLI makes from a service's spec, or by hand without a pact, is not
// lacking in the stored report (qits-4477), and the spec's own reason ignores
// an operation. The spec is the one of the service's newest release; the CLI's
// list is read where the check read its pacts. A step that fails or passes
// keeps its verdict.
func TestTheParityReportCountsTheCommandsOfTheSpecs(t *testing.T) {
	parallel(t)
	const app = "qits-landing-app"
	log := func(gated, counterpart string) string {
		r := parity.Report{Repository: gated, Counterpart: counterpart, CounterpartAt: "release 2026.101.1"}
		for _, e := range []struct{ provider, op string }{
			{"qits-jobs-service", "listJobs"}, {"qits-jobs-service", "getJob"}, {"qits-jobs-service", "deleteJob"},
			{"qits-jobs-service", "renameJob"},
			{"qits-gone-service", "listJobs"}, {"qits-other-service", "listJobs"}, {"qits-odd-service", "listJobs"},
			{"qits-new-service", "listJobs"}, {"qits-bare-service", "listJobs"},
		} {
			r.Entries = append(r.Entries, parity.Entry{Provider: e.provider, OperationID: e.op, MadeBy: app, LackedBy: parity.CLI,
				Status: apigen.ParityStatusUnmatched.String(), Pact: parity.PactPath(app, e.provider)})
		}
		return strings.Join(r.Lines(""), "\n") + "\n"
	}
	services := func(f *fixture) {
		jobs := f.sibling("repo-jobs", "qits-jobs-goservice")
		jobs.Commit("main", dsl.ReleasePath, "archetype: go-service\ncontracts: { provider: qits-jobs-service }\n")
		jobs.Commit("main", parity.SpecPath, jobsSpec)
		jobs.Tag("2026.101.2")
		jobs.Commit("main", parity.SpecPath, "paths: {}\n") // not released
		// It never answered under the Java service's name.
		other := f.sibling("repo-other", "qits-other-goservice")
		other.Commit("main", dsl.ReleasePath, "archetype: go-service\ncontracts: { provider: qits-other-goservice }\n")
		other.Commit("main", parity.SpecPath, jobsSpec)
		other.Tag("2026.101.2")
		odd := f.sibling("repo-odd", "qits-odd-service")
		odd.Commit("main", parity.SpecPath, "paths: [\n")
		odd.Tag("2026.101.2")
		f.sibling("repo-new", "qits-new-service").Commit("main", parity.SpecPath, jobsSpec) // no release
		bare := f.sibling("repo-bare", "qits-bare-service")
		bare.Commit("main", "README.md", "no spec\n")
		bare.Tag("2026.101.2")
	}
	stored := func(f *fixture, id, sha string) []string {
		t.Helper()
		row, err := f.q.GetReport(f.ctx, store.GetReportParams{RequestID: id, Sha: sha, Kind: checkout.ReportParity})
		var got parity.Report
		if err == nil {
			err = json.Unmarshal(row.Payload, &got)
		}
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range got.Entries {
			out = append(out, strings.TrimSpace(e.Provider+" "+e.OperationID+" "+e.Status+" "+e.Reason))
		}
		return out
	}
	unread := []string{"qits-gone-service listJobs unmatched", "qits-other-service listJobs unmatched", "qits-odd-service listJobs unmatched",
		"qits-new-service listJobs unmatched", "qits-bare-service listJobs unmatched"}
	want := append([]string{"qits-jobs-service deleteJob ignored Only a page deletes a job.", "qits-jobs-service renameJob unmatched"}, unread...)

	t.Run("the CLI is the counterpart", func(t *testing.T) {
		f := newFixture(t)
		services(f)
		cli := f.sibling("repo-cli", parity.CLI)
		cli.Commit("main", parity.CommandsPath, jobsCommand)
		cli.Tag("2026.101.1")
		r, sha := f.prepared()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		f.paritied(r.ID, log(app, parity.CLI), 0)
		if got := stored(f, r.ID, sha); !slices.Equal(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			t.Errorf("%+v", s)
		}
	})
	t.Run("the CLI is the fold", func(t *testing.T) {
		f := newFixture(t)
		services(f)
		r := f.open(requests.Pending)
		f.repo.Commit(r.FoldBranch, parity.CommandsPath, jobsCommand)
		f.fold(r, requests.Folded, nil)
		f.pass()
		f.pass()
		f.through(r.ID, beforeBuild...)
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		f.paritied(r.ID, log(parity.CLI, app), 1)
		if got := stored(f, r.ID, f.repo.Head(r.FoldBranch)); !slices.Equal(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})
	t.Run("the githost is down", func(t *testing.T) {
		f := newFixture(t)
		services(f)
		r, sha := f.prepared()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check application consistency", 0, false)
		lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep))
		f.sys.mu.Lock()
		f.sys.logs[lease] = f.sys.bind(lease, log(app, parity.CLI))
		f.sys.mu.Unlock()
		f.gh.setDown(true)
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep, 0, false)
		f.gh.setDown(false)
		if got := stored(f, r.ID, sha); len(got) != 9 || got[0] != "qits-jobs-service listJobs unmatched" {
			t.Errorf("%q", got)
		}
	})
}
