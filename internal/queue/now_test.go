package queue

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

func TestPlacementNow(t *testing.T) {
	p := func(s string) *string { return &s }
	w := func(k apigen.ReleasePlacementDtoWait) *apigen.ReleasePlacementDtoWait { return &k }
	for want, given := range map[string]Placement{
		"":                                 {},
		"build/build image":                {Phase: p("build"), Step: p("build image")},
		"checkout":                         {Step: p("checkout")},
		"MEMORY on ws-proof: needs 320 MB": {Phase: p("build"), Step: p("test"), Wait: w(apigen.ReleasePlacementDtoWaitMemory), WaitNode: p("ws-proof"), Detail: p("needs\n320 MB")},
		"APPROVAL: Waits for a person.":    {Wait: w(apigen.ReleasePlacementDtoWaitApproval), Detail: p("Waits for a person.")},
		"TURN":                             {Wait: w(apigen.ReleasePlacementDtoWaitTurn), Detail: p("")},
	} {
		got := Now(given)
		if want == "" && got != nil || want != "" && (got == nil || *got != want) {
			t.Errorf("%q: %v", want, got)
		}
	}
}
