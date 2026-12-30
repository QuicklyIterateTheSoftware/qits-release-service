package imagebuilder_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	golang = "registry.qits.example.org/hub/library/golang:1.27"
	slot   = "registry.qits.example.org/qits/build-images/ci-slot:latest"
	work   = "registry.qits.example.org/qits/workspace:2026.1229.10"
)

// warm unpacks what is lacking, with the clean-up that follows each image.
func (e *env) warm() []string {
	e.t.Helper()
	e.daemon.warmed = nil
	for range 10 {
		n := len(e.daemon.warmed)
		if e.must(e.s.WarmUp(e.t.Context())); len(e.daemon.warmed) == n {
			break
		}
		e.clean()
	}
	return e.daemon.warmed
}

// from is the log of a build made from images.
func from(images ...string) string {
	log := "qits-release: building on the node's shared builder\n"
	for _, image := range images {
		log += "QITS_IMAGE_BASE=" + image + "\n"
	}
	log += "QITS_IMAGE_SHARED_BUILD=1\n"
	return log
}

func (e *env) note(images ...string) {
	e.t.Helper()
	e.must(imagebuilder.NoteBases(e.t.Context(), store.Open(e.s.DB), from(images...), e.clock.now()))
}

// built is a node whose builder made one build, from the three images. Its base layers came
// with the layers of the image before (--import-cache), so they have the names of its history.
func (e *env) built() {
	e.t.Helper()
	e.request("a1", "lease-1", node)
	e.up()
	e.begin("lease-1", "b1", "repo|.|Dockerfile|")
	at := e.clock.now()
	e.daemon.records = []imagebuilder.Record{record("layer", "RUN /bin/sh -c apk add curl # buildkit", at, at)}
	e.clock.pass(time.Minute)
	e.end("lease-1", "b1")
	e.note(golang, slot, work)
	e.clock.pass(time.Minute)
	e.clean()
}

func TestANewBuilderUnpacksWhatBuildsWereLatelyMadeFrom(t *testing.T) {
	e := setup(t)
	e.built()
	// This process does not know that they are there, and asks once.
	if got := e.warm(); !slices.Equal(got, []string{golang, slot, work}) {
		t.Fatalf("%q were unpacked", got)
	}
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked again", got)
	}
	if log := e.logs.String(); strings.Count(log, "was unpacked ahead of time") != 3 || !strings.Contains(log, "layers=2") || !strings.Contains(log, "took=") {
		t.Errorf("the log says %s", log)
	}
	// Its container was given up: the new one has an empty store.
	before := e.row().ContainerID
	e.nodes.set(nodescontrol.StateEnding)
	e.converge()
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if e.row().ContainerID == before {
		t.Fatal("the node has no new builder")
	}
	if got := e.warm(); !slices.Equal(got, []string{golang, slot, work}) {
		t.Fatalf("%q were unpacked in the new builder", got)
	}
	// Nothing is made from them for a week.
	e.clock.pass(8 * 24 * time.Hour)
	e.s = e.process(e.s.DB)
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked, which nobody used for a week", got)
	}
}

func TestAPublishedVersionIsUnpacked(t *testing.T) {
	e := setup(t)
	e.built()
	e.warm()
	e.s.Published(t.Context(), "qits/workspace", "2026.1229.9") // an older one
	e.warm()
	e.s.Published(t.Context(), "qits/workspace", "2026.1230.1")
	if got := e.warm(); !slices.Equal(got, []string{"registry.qits.example.org/qits/workspace:2026.1230.1"}) {
		t.Fatalf("%q were unpacked", got)
	}
	e.s.Published(t.Context(), "qits/build-images/ci-slot", "2026.1230.2")
	if got := e.warm(); !slices.Equal(got, []string{slot}) {
		t.Fatalf("%q were unpacked after the tag moved", got)
	}
	e.s.Published(t.Context(), "qits/qits-ci", "2026.1230.3")
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked for an image that nothing is made from", got)
	}
}

func TestABuildGoesBeforeAnUnpacking(t *testing.T) {
	e := setup(t)
	e.built()
	e.daemon.hang = true
	e.daemon.onWarm = func() { e.begin("lease-1", "b2", "repo|.|Dockerfile|") }
	e.must(e.s.WarmUp(t.Context()))
	if e.daemon.cancelled != 1 {
		t.Fatalf("it was cancelled %d times", e.daemon.cancelled)
	}
	if strings.Contains(e.logs.String(), "could not be unpacked") {
		t.Errorf("the log says %s", e.logs)
	}
	e.daemon.hang, e.daemon.onWarm = false, nil
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked beside a build", got)
	}
	e.end("lease-1", "b2")
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked before the clean-up", got)
	}
	e.clean()
	if got := e.warm(); len(got) != 3 {
		t.Fatalf("%q were unpacked after the build", got)
	}
}

func TestAnUnpackingThatFailsHoldsUpNothing(t *testing.T) {
	e := setup(t)
	e.built()
	e.daemon.fail = true
	if got := e.warm(); len(got) != 3 {
		t.Fatalf("%q were tried", got)
	}
	if log := e.logs.String(); strings.Count(log, "could not be unpacked ahead of time") != 3 {
		t.Errorf("the log says %s", log)
	}
	if !e.s.Ready(t.Context(), node) {
		t.Error("the builder takes no builds")
	}
	e.daemon.fail = false
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were tried again at once", got)
	}
	e.clock.pass(time.Hour)
	if got := e.warm(); len(got) != 3 {
		t.Fatalf("%q were tried again an hour later", got)
	}
}

func TestNothingIsUnpackedWithoutABuilderThatIsOn(t *testing.T) {
	e := setup(t)
	e.s.Published(t.Context(), "qits/workspace", "2026.1230.1")
	e.warm()
	if len(e.daemon.scripts) != 0 {
		t.Fatal("something ran though no node is on")
	}
	e.built()
	e.disable()
	if got := e.warm(); len(got) != 0 {
		t.Fatalf("%q were unpacked on a node that is off", got)
	}
}

// warmRecords is what each warm-up leaves in the store: the layer of the image, by whatever
// name, and the step on it.
func (e *env) warmRecords() {
	e.daemon.onWarm = func() {
		n, image, at := len(e.daemon.warmed), e.daemon.warmed[len(e.daemon.warmed)-1], e.clock.now()
		base := fmt.Sprintf("base%d", n)
		e.daemon.records = append(e.daemon.records, record(base, "RUN /bin/sh -c apk add curl # buildkit", at, at),
			record(fmt.Sprintf("step%d", n), "[2/2] COPY Dockerfile /.qits-warm/"+image, at, at, base))
	}
}

func TestACleanUpKeepsWhatIsUnpackedAheadOfTime(t *testing.T) {
	e := setup(t)
	e.built()
	e.exec(`update release_request set state = 'WITHDRAWN' where id = 'a1'`)
	e.warmRecords()
	e.warm()
	all := []string{"base1", "base2", "base3", "step1", "step2", "step3"}
	if !slices.Equal(e.stored(), all) {
		t.Fatalf("%q stayed", e.stored())
	}
	// The next version is not there yet: the one before it stays till then, as they share
	// layers.
	e.s.Published(t.Context(), "qits/workspace", "2026.1230.1")
	e.exec(`update release_image_builder set clean_asked_at = now()`)
	if e.clean(); !slices.Equal(e.stored(), all) {
		t.Fatalf("%q stayed", e.stored())
	}
	// Nothing is made from them for a week.
	e.clock.pass(8 * 24 * time.Hour)
	e.exec(`update release_image_builder set clean_asked_at = now()`)
	if e.clean(); len(e.stored()) != 0 {
		t.Fatalf("%q stayed", e.stored())
	}
	e.warm()
	// A build is made from one again.
	e.note(golang)
	if got := e.warm(); !slices.Equal(got, []string{golang}) {
		t.Fatalf("%q were unpacked again", got)
	}
}

func TestTheVersionBeforeGoesWithoutABuild(t *testing.T) {
	e := setup(t)
	e.built()
	e.exec(`update release_request set state = 'WITHDRAWN' where id = 'a1'`)
	e.warmRecords()
	e.warm()
	old := []string{"base1", "base2", "step1", "step2"}
	inner := e.daemon.onWarm
	for i, name := range []string{"qits/workspace", "qits/workspace", "qits/build-images/ci-slot"} {
		e.clock.pass(time.Hour)
		e.s.Published(t.Context(), name, fmt.Sprintf("2026.1230.%d", i+1))
		now := fmt.Sprint(i + 7)
		e.daemon.onWarm = func() {
			kept := e.daemon.warmed
			e.daemon.warmed = append(make([]string, i+6), kept...)
			inner()
			e.daemon.warmed = kept
		}
		e.warm()
		if i == 2 {
			// The tag moved: its layers of before go.
			old = []string{"base1", "base8", "step1", "step8"}
		}
		want := append(slices.Clone(old), "base"+now, "step"+now)
		slices.Sort(want)
		if got := e.stored(); !slices.Equal(got, want) {
			t.Fatalf("%q stayed after release %d, not %q", got, i, want)
		}
	}
}

func TestTheLogOfABuildNamesItsBases(t *testing.T) {
	e := setup(t)
	e.up()
	e.clean()
	e.must(imagebuilder.NoteBases(t.Context(), store.Open(e.s.DB),
		"#9 0.31 QITS_IMAGE_BASE=evil/image:1\nQITS_IMAGE_BASE=no/tag\nQITS_IMAGE_BASE=a/b:1 c\n"+from(work, slot), e.clock.now()))
	if got := e.warm(); !slices.Equal(got, []string{work, slot}) {
		t.Fatalf("known are %q", got)
	}
}

func TestOfAnImagesReleasesTheNewestIsKnown(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	got := imagebuilder.MergeBases(
		[]imagebuilder.Base{{Image: "r/a:2026.1230.1", Used: ago(30)}, {Image: "r/b:latest", Used: ago(5)}, {Image: "r/c:1", Used: ago(24 * 8)}},
		[]imagebuilder.Base{{Image: "r/a:2026.1229.9", Used: ago(1)}, {Image: "r/b:2026.1.1", Used: ago(3)}, {Image: "r/b:latest", Used: ago(2)}}, now)
	want := []imagebuilder.Base{{Image: "r/a:2026.1230.1", Used: ago(1)}, {Image: "r/b:latest", Used: ago(2)}, {Image: "r/b:2026.1.1", Used: ago(3)}}
	if !slices.Equal(got, want) {
		t.Errorf("known are %v", got)
	}
}
