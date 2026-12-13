package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The daemon SBOM export's IMAGE_BUILD writes into the plan's directory,
// so a daemon declaring sbom: .sbom/sbom.json finds it there at staging
// (qits-3879); a plan that names none keeps out.
func TestDaemonSbomExportWritesThePlansDirectory(t *testing.T) {
	s := &Service{}
	w := store.ReleaseWorktree{Path: dsl.VolumeRoot + "/rel/2026.1213.1"}
	for dir, want := range map[string]string{".sbom": ".sbom", "out": "out", "": "out"} {
		b, ok := s.imageBuildOf("qits-workspace-daemon", w, dsl.PlanStep{Phase: dsl.Publish, Owner: dsl.OwnerPlatform,
			Name: dsl.ExportDaemonSbomStep, Buildkit: true, OutputDir: dir})
		if !ok || b.Target != "sbom" || b.OutputDir != want || b.Worktree != "rel/2026.1213.1" {
			t.Fatalf("%q: %+v %v", dir, b, ok)
		}
	}
}
