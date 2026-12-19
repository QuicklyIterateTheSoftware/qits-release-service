package parity

import (
	"reflect"
	"strings"
	"testing"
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
		{Provider: "qits-ci-service", OperationID: "getRun", MadeBy: landingApp, LackedBy: cliRepo, Status: Unmatched, Pact: "pacts/qits-landing-app_qits-ci-service.json"},
		{Provider: "qits-ci-service", OperationID: "retryRun", MadeBy: cliRepo, LackedBy: landingApp, Status: Unmatched, Pact: "pacts/qits-platform-access-monorepo_qits-ci-service.json"},
		{Provider: "qits-idp-service", OperationID: "token", MadeBy: cliRepo, LackedBy: landingApp, Status: Ignored, Reason: "the browser signs in through the edge", Pact: "pacts/qits-platform-access-monorepo_qits-idp-service.json"},
		{Provider: "qits-system-service", OperationID: "listTargets", MadeBy: landingApp, LackedBy: cliRepo, Status: Ignored, Reason: "the CLI shows no targets", Pact: "pacts/qits-landing-app_qits-system-service.json"},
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
	old := Report{Repository: landingApp, Counterpart: cliRepo, Entries: []Entry{{Provider: "x-service", OperationID: "stale", MadeBy: landingApp, Status: Unmatched}}}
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
