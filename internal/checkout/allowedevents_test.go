package checkout_test

import (
	"maps"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// allowedEvents is every event this service may send on qits-events, with the
// states it may tell where it tells some (qits-5566). qits-events keeps each one
// for days and passes it to every page and every waiting agent. So a name or a
// state is added here only when another part or a person acts on it; what only
// shows progress belongs on the live API (internal/feed), which has every
// change already.
var allowedEvents = map[string][]string{
	events.NameChanged:                    nil,
	events.NameSourceMoved:                nil,
	events.NameStalled:                    nil,
	events.NameApprovalRequirementChanged: nil,
	events.NameThreadCommented:            nil,
	events.NameThreadResolved:             nil,
	events.NameBranchDeliveryChanged:      nil,
	events.NameRelease:                    nil,
	events.NameSoftwareRelease:            nil,
	events.NameSigningKeyCreated:          nil,
	events.NameSigningKeyExported:         nil,
	// Each state of a request is one: its release waits on them.
	events.NameStateChanged: nil,
	// SUCCEEDED of `build and test` alone, FAILED of every step. The end of any
	// other step is told by its phase's.
	events.NameStepChanged:       {dsl.BuildAndTestStep + " SUCCEEDED", "FAILED"},
	events.NamePhaseEnded:        {"build", "publish"},
	events.NameAutomationChanged: {automations.Fresh, automations.Committed, automations.Failed},
}

func TestWhatMayGoOnQitsEvents(t *testing.T) {
	const why = "%s may be sent, and allowedEvents has it not: read there what is an event"
	for _, name := range events.Names {
		if _, ok := allowedEvents[name]; !ok {
			t.Errorf(why, name)
		}
	}
	for name := range maps.Keys(allowedEvents) {
		if !slices.Contains(events.Names, name) {
			t.Errorf("%s is allowed and is no event of this service", name)
		}
	}
	compare := func(name string, sent []string) {
		t.Helper()
		for _, s := range sent {
			if !slices.Contains(allowedEvents[name], s) {
				t.Errorf(why, name+" "+s)
			}
		}
		for _, s := range allowedEvents[name] {
			if !slices.Contains(sent, s) {
				t.Errorf("%s %s is allowed and never sent", name, s)
			}
		}
	}
	var steps []string
	ran := time.Now()
	for _, state := range slices.Concat(queue.LiveStates, queue.EndedStates) {
		for _, started := range []*time.Time{nil, &ran} {
			any := checkout.StepIsTold(store.ReleaseStepRun{Step: "build image", State: state, StartedAt: started})
			if any {
				steps = append(steps, state)
			}
			if checkout.StepIsTold(store.ReleaseStepRun{Step: dsl.BuildAndTestStep, State: state, StartedAt: started}) && !any {
				steps = append(steps, dsl.BuildAndTestStep+" "+state)
			}
		}
	}
	compare(events.NameStepChanged, steps)
	compare(events.NamePhaseEnded, checkout.ToldPhases)
	var ended []string
	for _, state := range []string{automations.Requested, automations.Running, automations.Waiting, automations.Superseded, automations.Fresh,
		automations.Committed, automations.Failed, automations.Deferred, automations.NotApplicable} {
		if automations.Ended(state) {
			ended = append(ended, state)
		}
	}
	compare(events.NameAutomationChanged, ended)
}
