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

// qits-5294: TestConsumerPacts and its subtests, as a log and as a report
// name them, and nothing that only looks like it.
func TestAPactTestIsKnownByItsName(t *testing.T) {
	for name, want := range map[string]bool{
		"internal/contracts TestConsumerPacts":                                true,
		"internal/contracts TestConsumerPacts/qits-x/qits-landing-app/a_b(c)": true,
		"qits.wohlben.eu/x/internal/contracts.TestConsumerPacts":              true,
		"qits.wohlben.eu/x/internal/contracts.TestConsumerPacts/qits-x/a.b":   true,
		". TestConsumerPacts/a":                                               true,
		"qits.wohlben.eu/x.TestConsumerPacts/a":                               true,
		"internal/contracts TestConsumerPactsX":                               false,
		"internal/contracts TestConsumerPactsX/a":                             false,
		"qits.wohlben.eu/x/internal/contracts.TestOwnPacts":                   false,
		"internal/contracts TestDoors/TestConsumerPacts":                      false,
		"internal/contracts TestDoors/a.TestConsumerPacts/b":                  false,
		"qits.wohlben.eu/x.TestDoors/a.TestConsumerPacts/b":                   false,
		"eu.wohlben.qits.TestConsumerPacts.verify":                            false,
		"TestConsumerPacts > verifies":                                        false,
		"src/a.spec.ts > list > TestConsumerPacts holds":                      false,
		"": false,
	} {
		if got := flaky.IsPactTest(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}
