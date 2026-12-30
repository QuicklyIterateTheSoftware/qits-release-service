package checkout_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
)

// A build asks for its node's image builder while the node is switched on (qits-5760), and
// not elsewhere.
func TestABuildAsksForTheImageBuilderOfItsNode(t *testing.T) {
	parallel(t)
	for name, want := range map[string]bool{"target-1": true, "elsewhere": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			f.s.HasImageBuilder = func(_ context.Context, id string) bool { return id == name }
			fakeBuilder(t, tgt, false, 1)
			f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
			f.repo.Commit("main", "Dockerfile", "FROM scratch\n")
			r, _ := f.folded()
			f.until("the request is ready", f.all(r.ID, checkout.Ready))
			var built int
			for _, ran := range tgt.Ran() {
				if ran.Env["QITS_IMAGE_BUILD_DOCKERFILE"] == "" {
					continue
				}
				built++
				if got := ran.Env["QITS_IMAGE_BUILD_SHARED"]; (got != "") != want {
					t.Errorf("the build asks for %q", got)
				}
			}
			if built == 0 {
				t.Fatal("no image was built")
			}
		})
	}
}
