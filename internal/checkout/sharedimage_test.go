package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// qits-5565: the node keeps the layers of base images alone, and knows them by
// what a build publishes. A check publishes nothing.
func TestAPushSaysWhatItPublishes(t *testing.T) {
	ib := &leases.ImageBuild{DockerfileDir: "ci-slot", Dockerfile: "Dockerfile", Target: "check"}
	l := system.StepLease{ProjectID: "p-1", Builds: "qits-build-images-oci", ImageBuild: ib}
	if got, want := sharedImage(l), "qits-build-images-oci|ci-slot|Dockerfile|check"; got != want {
		t.Errorf("a check is %q, want %q", got, want)
	}
	ib.Target, ib.Push, ib.Image = "ci-slot", true, "registry.qits.example/qits/build-images/ci-slot:2026.1227.195118"
	if got, want := sharedImage(l), "qits-build-images-oci|ci-slot|Dockerfile|ci-slot|"+ib.Image; got != want {
		t.Errorf("a push is %q, want %q", got, want)
	}
}
