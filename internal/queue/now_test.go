package queue

import "testing"

func TestPlacementNow(t *testing.T) {
	p := func(s string) *string { return &s }
	for want, given := range map[string]Placement{
		"":                                 {},
		"build/build image":                {Phase: p("build"), Step: p("build image")},
		"checkout":                         {Step: p("checkout")},
		"MEMORY on ws-proof: needs 320 MB": {Phase: p("build"), Step: p("test"), Wait: p("MEMORY"), WaitNode: p("ws-proof"), Detail: p("needs\n320 MB")},
		"APPROVAL: Waits for a person.":    {Wait: p("APPROVAL"), Detail: p("Waits for a person.")},
		"TURN":                             {Wait: p("TURN"), Detail: p("")},
	} {
		got := given.Now()
		if want == "" && got != nil || want != "" && (got == nil || *got != want) {
			t.Errorf("%q: %v", want, got)
		}
	}
}
