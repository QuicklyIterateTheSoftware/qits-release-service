package archetypes

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// qits-5507: an app's routes site is published from the references of its
// pages, so contracts.routes adds no step that fetches them.
func TestARoutesSiteAddsNoStep(t *testing.T) {
	const yml = "archetype: app\ncontracts:\n  application: x\n"
	publish := func(yml string) []string {
		plan, err := Plan([]byte(yml), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(plan.Phases, func(ph dsl.PlanPhase) bool { return ph.Phase == dsl.Publish })
		return names(plan.Phases[i].Steps)
	}
	with, without := publish(yml+"  routes: { from: src/testing/browser/freezes }\n"), publish(yml)
	if !slices.Equal(with, without) || !slices.Contains(with, dsl.StageArtifactsStep) {
		t.Fatalf("with routes: %v, without: %v", with, without)
	}
}
