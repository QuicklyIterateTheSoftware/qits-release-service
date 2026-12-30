package checkout

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
)

// The lines of a real build that imported the layers of the image before, so that its base
// came without a name into the builder's store (qits-5760).
const importedBase = `cat <<'LOG'
#2 [internal] load metadata for docker.io/library/node:24-alpine
#3 [1/4] FROM docker.io/library/node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f
#3 resolve docker.io/library/node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f 0.0s done
#4 importing cache manifest from registry.qits.example.org/qits/qits-landing:2026.1230.1727
#5 [workspace-base  1/48] FROM registry.qits.example.org/qits/build-images/ci-slot:latest@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f
#6 [2/4] RUN apk add --no-cache curl
#6 CACHED
#7 0.31 #3 [1/2] FROM evil/image:1@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f
LOG
`

func TestASharedBuildSaysItsBaseImagesLast(t *testing.T) {
	t.Parallel()
	code, log, _, _ := runOnBuilder(t, importedBase, builderKeys...)
	if want := "\nQITS_IMAGE_BASE=docker.io/library/node:24-alpine\nQITS_IMAGE_BASE=registry.qits.example.org/qits/build-images/ci-slot:latest\nQITS_IMAGE_SHARED_BUILD=1\n"; code != 0 ||
		!strings.Contains(log, want) || strings.Count(log, "QITS_IMAGE_BASE=") != 2 {
		t.Fatalf("exit %d:\n%s", code, log)
	}
}

func TestTheBasesOfASharedBuildAreKnown(t *testing.T) {
	_, log, _, _ := runOnBuilder(t, importedBase, builderKeys...)
	pool := testdb.Database(t)
	if err := recordPeak(t.Context(), store.Open(pool), store.InsertStepMemoryParams{RepoID: "r", Phase: "p", Step: "s", LimitMb: 100}, log, false); err != nil {
		t.Fatal(err)
	}
	var bases string
	if err := pool.QueryRow(t.Context(), "select pins::text from release_image_pins where source = 'bases'").Scan(&bases); err != nil ||
		!strings.Contains(bases, "docker.io/library/node:24-alpine ") || !strings.Contains(bases, "ci-slot:latest ") || strings.Contains(bases, "evil") {
		t.Fatalf("known are %s, %v", bases, err)
	}
}
