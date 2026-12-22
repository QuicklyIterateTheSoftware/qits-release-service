package flaky_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/flaky"
)

func TestATestIsFoundByTheNameItsLogGivesIt(t *testing.T) {
	passed := []string{
		"qits.wohlben.eu/x/internal/server.TestDoors/a_service_reads(own)",
		"qits.wohlben.eu/x/internal/server.TestDoors",
		"qits.wohlben.eu/x.TestRoot",
		"eu.wohlben.qits.LeaseExecsBashTest.secretFiles",
		"eu.wohlben.qits.PathTest.reads(Path)[2]",
		"src/a.spec.ts.list > shows an item",
	}
	for failed, want := range map[string]string{
		"internal/server TestDoors/a_service_reads(own)":     passed[0],
		"internal/server TestDoors":                          passed[1],
		". TestRoot":                                         passed[2],
		"LeaseExecsBashTest>LeaseExecsTest.secretFiles":      passed[3],
		"PathTest.reads":                                     passed[4],
		"src/a.spec.ts > list > shows an item":               passed[5],
		"internal/server TestDoors/a_service_reads(another)": "",
		"server TestDoor":                                    "",
		"internal/client TestDoors":                          "",
		"OtherLeaseExecsBashTest.secretFiles":                "",
		"BashTest.secretFiles":                               "",
		"":                                                   "",
	} {
		if got, ok := flaky.Match(passed, failed); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", failed, got, ok, want)
		}
	}
}
