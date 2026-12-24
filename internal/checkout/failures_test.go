package checkout_test

import (
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// qits-4026: a build that fails keeps what failed, read from its whole log,
// in its detail, its verdict and its failures, redacted; not the log's last
// lines, which qargs-rr-27 showed as a coverage table.
func TestAFailedBuildSaysWhichTestsFailed(t *testing.T) {
	raw, err := os.ReadFile("../failures/testdata/gotestsum.log")
	if err != nil {
		t.Fatal(err)
	}
	log := strings.Replace(string(raw), "    httpkit_test.go:227: the stalled download was not ended",
		"    httpkit_test.go:227: the stalled download was not ended; Authorization: Bearer qits_tok_secret123", 1)
	f := newFixture(t)
	r, sha := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	// The same tests fail in the run after it too (qits-4741): a real failure.
	f.red(r.ID, log)
	f.red(r.ID, log)
	run := f.run(s)
	d := text(run.Detail)
	for _, want := range []string{
		"it exited with 1; 2 tests failed:\n- internal/contracts TestConsumerPacts/daemons/qits-landing-app/download-artifact-daemon:_getDaemon/Provider_pact_verification\n    verifier.go:105: the verifier failed to execute",
		"\n- internal/httpkit TestSendFileStallTimeout\n    httpkit_test.go:227: the stalled download was not ended",
	} {
		if !strings.Contains(d, want) {
			t.Fatalf("%q not in the detail:\n%s", want, d)
		}
	}
	if strings.Contains(d, "its log ends") || strings.Contains(d, "| explorer |") || strings.Contains(d, "qits_tok_secret") {
		t.Fatalf("the detail:\n%s", d)
	}
	got := failures.Read(run.Failures).Failures
	if len(got) != 2 || got[1].Name != "internal/httpkit TestSendFileStallTimeout" ||
		strings.Contains(got[1].Lines[0], "qits_tok_secret") || !strings.Contains(got[1].Lines[0], "<redacted>") {
		t.Fatalf("%+v", got)
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || !strings.Contains(text(v.Detail), "2 tests failed:") {
		t.Fatalf("%+v", v)
	}
	if views := f.steps(r.ID); !hasFailures(views, s.ID, 2) {
		t.Fatalf("the step view has no failures: %+v", views)
	}
}

// A log no runner wrote keeps its last lines, and no failures.
func TestAFailedBuildWithoutKnownFailuresKeepsItsLastLines(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.logs[*s.LeaseID] = "preparing\nsomething broke\n"
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
	run := f.run(s)
	if d := text(run.Detail); !strings.Contains(d, "it exited with 2; its log ends:") || !strings.HasSuffix(d, " something broke") || run.Failures != nil {
		t.Fatalf("%q %s", d, run.Failures)
	}
}

func hasFailures(views []checkout.StepView, id int64, n int) bool {
	for _, v := range views {
		if v.ID == id {
			return len(v.Failures) == n
		}
	}
	return false
}
