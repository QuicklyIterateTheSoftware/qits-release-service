package checkout_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// parityLog is what a parity check that found one unmatched operation
// prints.
func parityLog() string {
	r := parity.Report{Repository: "qits-landing-app", Counterpart: "qits-platform-access-monorepo", CounterpartAt: "release 2026.101.1",
		Entries: []parity.Entry{{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: "qits-landing-app",
			LackedBy: "qits-platform-access-monorepo", Status: parity.Unmatched, Pact: "pacts/qits-landing-app_qits-ci-service.json"}}}
	return strings.Join(r.Lines(""), "\n") + "\n"
}

// paritied lets the parity check exit with code having printed log.
func (f *fixture) paritied(id, log string, code int) {
	f.t.Helper()
	lease := f.leaseOf(f.step(id, checkout.KindFold, dsl.PactParityStep))
	f.sys.mu.Lock()
	f.sys.logs[lease] = f.sys.bind(lease, log)
	f.sys.mu.Unlock()
	f.exit(id, checkout.KindFold, dsl.PactParityStep, code, false)
}

// The parity check's report is stored at its fold commit whether the
// check passed or refused the fold (qits-3721); a step that printed none
// stores nothing and keeps its verdict.
func TestTheParityReportIsStoredWhateverTheVerdict(t *testing.T) {
	for _, code := range []int{0, 1} {
		f := newFixture(t)
		r, sha := f.prepared()
		f.exit(r.ID, checkout.KindFold, "check application consistency", 0, false)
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
		want := checkout.StepSucceeded
		if code != 0 {
			want = checkout.StepFailed
		}
		if s := f.step(r.ID, checkout.KindFold, dsl.PactParityStep); s.State != want {
			t.Fatalf("exit %d: %+v", code, s)
		}
	}

	f := newFixture(t)
	r, sha := f.prepared()
	f.exit(r.ID, checkout.KindFold, "check application consistency", 0, false)
	f.paritied(r.ID, "qits-release: qits-x declares no contracts.mirror, so pact parity is not checked\n", 0)
	if rows, err := f.q.ListRequestReports(f.ctx, store.ListRequestReportsParams{RequestID: r.ID, Sha: sha}); err != nil || len(rows) != 0 {
		t.Fatalf("%v %v", rows, err)
	}
	if s := f.step(r.ID, checkout.KindFold, dsl.PactParityStep); s.State != checkout.StepSucceeded {
		t.Fatalf("%+v", s)
	}
}
