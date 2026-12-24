package parity

import (
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// The report names every operation one side makes and the other does not,
// in both directions, ignored where the side that lacks it excludes it,
// whether or not the gate would refuse.
func TestTheReportListsBothDirectionsWithTheirExclusions(t *testing.T) {
	r, ok := BuildReport(
		landing(t, "      qits-idp-service: \"the browser signs in through the edge\"\n",
			map[string][]string{"qits-ci-service": {"listRuns", "getRun"}, "qits-system-service": {"listTargets"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", "      qits-system-service:\n        listTargets: \"the CLI shows no targets\"\n"),
			map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}, "qits-idp-service": {"token"}},
			map[string][]string{"qits-ci-service": {"getRun"}}))
	if !ok {
		t.Fatal("no report")
	}
	want := []Entry{
		{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: landingApp, LackedBy: cliRepo, Status: apigen.ParityStatusUnmatched.String(), Pact: "pacts/qits-landing-app_qits-ci-service.json"},
		{Provider: "qits-ci-service", OperationID: "retryRun", MadeBy: cliRepo, LackedBy: landingApp, Status: apigen.ParityStatusUnmatched.String(), Pact: "pacts/qits-platform-access-monorepo_qits-ci-service.json"},
		{Provider: "qits-idp-service", OperationID: "token", MadeBy: cliRepo, LackedBy: landingApp, Status: apigen.ParityStatusIgnored.String(), Reason: "the browser signs in through the edge", Pact: "pacts/qits-platform-access-monorepo_qits-idp-service.json"},
		{Provider: "qits-system-service", OperationID: "listTargets", MadeBy: landingApp, LackedBy: cliRepo, Status: apigen.ParityStatusIgnored.String(), Reason: "the CLI shows no targets", Pact: "pacts/qits-landing-app_qits-system-service.json"},
	}
	if !reflect.DeepEqual(r.Entries, want) {
		t.Fatalf("entries:\n%+v\nwant\n%+v", r.Entries, want)
	}
	if r.Repository != landingApp || r.Counterpart != cliRepo || r.CounterpartAt != "release 2026.1123.1" || r.Unmatched() != 2 {
		t.Fatalf("%+v", r)
	}
	if got, _ := BuildReport(landing(t, "", nil), Side{Repository: cliRepo, Unavailable: "gone"}); got.Repository != "" {
		t.Fatal("an unavailable counterpart reported")
	}
	if _, ok := BuildReport(side(t, landingApp, "the fold", "", nil), cli(t, "", nil)); ok {
		t.Fatal("no mirror reported")
	}
}

// The report goes through the log: one line per entry and a head line
// counting them; a log cut short, or a line of another shape, reads as
// none.
func TestTheReportRoundTripsThroughTheLog(t *testing.T) {
	r, _ := BuildReport(landing(t, "", map[string][]string{"qits-ci-service": {"getRun", "listRuns"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"retryRun"}}))
	r.Failures = []string{"a file could not be read"}
	lines := r.Lines("n0nce ")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "n0nce "+EntryPrefix) || !strings.HasPrefix(lines[3], "n0nce "+ReportPrefix) {
		t.Fatalf("%q", lines)
	}
	strip := func(ls []string) string {
		var out []string
		for _, l := range ls {
			out = append(out, strings.TrimPrefix(l, "n0nce "))
		}
		return strings.Join(out, "\n")
	}
	old := Report{Repository: landingApp, Counterpart: cliRepo, Entries: []Entry{{Provider: "x-service", OperationID: "stale", MadeBy: landingApp, Status: apigen.ParityStatusUnmatched.String()}}}
	log := strip(old.Lines("")) + "\nbuilding\n" + strip(lines) + "\n"
	got, ok := ParseReport(log)
	if !ok || !reflect.DeepEqual(got, r) {
		t.Fatalf("%v %+v\nwant %+v", ok, got, r)
	}
	if _, ok := ParseReport(strip(lines[1:])); ok {
		t.Fatal("a log cut short read")
	}
	if _, ok := ParseReport(strings.Replace(strip(lines), `"status":"unmatched"`, `"status":"lost"`, 1)); ok {
		t.Fatal("an unknown status read")
	}
	if _, ok := ParseReport("nothing here"); ok {
		t.Fatal("no report read")
	}
	empty := Report{Repository: landingApp, Counterpart: cliRepo, Entries: []Entry{}}
	if got, ok := ParseReport(strip(empty.Lines(""))); !ok || !reflect.DeepEqual(got, empty) {
		t.Fatalf("an empty report: %v %+v", ok, got)
	}
}

// Attribution (qits-3721): each pact file a report names once, and each
// entry of that file given the commit that introduced its operation.
func TestAttributeNamesTheCommitOfEachEntry(t *testing.T) {
	landingPact, cliPact := PactPath(landingApp, "qits-ci-service"), PactPath(cliRepo, "qits-ci-service")
	r := Report{Repository: landingApp, Counterpart: cliRepo, Entries: []Entry{
		{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: landingApp, LackedBy: cliRepo, Status: apigen.ParityStatusUnmatched.String(), Pact: landingPact},
		{Provider: "qits-ci-service", OperationID: "listRuns", MadeBy: landingApp, LackedBy: cliRepo, Status: apigen.ParityStatusIgnored.String(), Reason: "r", Pact: landingPact},
		{Provider: "qits-ci-service", OperationID: "retryRun", MadeBy: cliRepo, LackedBy: landingApp, Status: apigen.ParityStatusUnmatched.String(), Pact: cliPact},
	}}
	want := []PactOf{{MadeBy: landingApp, Pact: landingPact}, {MadeBy: cliRepo, Pact: cliPact}}
	if got := r.Pacts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	r.Attribute(want[0], map[string]Introduction{
		"getRun":   {Sha: "s1", ShortSha: "s1", Subject: "feat(qits-7): show a run", Tickets: []string{"qits-7"}},
		"retryRun": {Sha: "wrong"},
	})
	r.Attribute(want[1], map[string]Introduction{"retryRun": {Sha: "s2", Subject: "a subject naming nothing"}})
	if in := r.Entries[0].Introduction; in == nil || in.Sha != "s1" || !reflect.DeepEqual(in.Tickets, []string{"qits-7"}) {
		t.Errorf("getRun: %+v", in)
	}
	if r.Entries[1].Introduction != nil {
		t.Errorf("listRuns, untraced: %+v", r.Entries[1].Introduction)
	}
	if in := r.Entries[2].Introduction; in == nil || in.Sha != "s2" || in.Tickets == nil || len(in.Tickets) != 0 {
		t.Errorf("retryRun, the other side's file: %+v", in)
	}
}
