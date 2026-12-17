package checkout

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// qits-3958: each release image build learns under a step of its own.
func TestAnImageBuildLearnsUnderAStableStepOfItsOwn(t *testing.T) {
	push := ImageBuild{RequestID: "r1", Version: "1.0.0", Generation: 3, Name: "qits/x", MemoryMB: 1408}
	if got := imageMemoryStep(push); got != "image qits/x" {
		t.Fatalf("%q", got)
	}
	again := push
	again.RequestID, again.Version, again.Generation, again.MemoryMB = "r2", "2.0.0", 1, 10000
	if imageMemoryStep(again) != imageMemoryStep(push) {
		t.Fatal("another release of the image learns under another step")
	}
	check := push
	check.Check, check.Target = "test", "test"
	export := push
	export.Target, export.OutputDir = "sbom", "out/sbom"
	if imageMemoryStep(check) != "image qits/x check test" || imageMemoryStep(export) != "image qits/x export sbom" {
		t.Fatalf("%q %q", imageMemoryStep(check), imageMemoryStep(export))
	}
	long := push
	long.Name = "qits/" + strings.Repeat("x", 300)
	if got := imageMemoryStep(long); len(got) > imageMemoryStepMax || !strings.HasPrefix(got, "image sha256:") || got == imageMemoryStep(push) {
		t.Fatalf("%q", got)
	}
}

func peaks(limit int32, mb ...int32) []store.ListStepMemoryRow {
	var out []store.ListStepMemoryRow
	for _, p := range mb {
		out = append(out, store.ListStepMemoryRow{PeakMb: p, LimitMb: limit})
	}
	return out
}

func TestAReleaseImageLearnsFromItsOwnBuildsElseItsBuildSteps(t *testing.T) {
	oom := store.ListStepMemoryRow{PeakMb: 1408, LimitMb: 1408, OomKilled: true}
	cases := []struct {
		name  string
		own   []store.ListStepMemoryRow
		steps [][]store.ListStepMemoryRow
		want  int
	}{
		{"no history asks what it declares", nil, nil, 10000},
		{"steps that never ran ask what it declares", nil, [][]store.ListStepMemoryRow{nil, {oom}}, 10000},
		{"its build step's peaks", nil, [][]store.ListStepMemoryRow{peaks(2000, 1080, 1100, 1050)}, 1408},
		{"the step that learned the most", nil,
			[][]store.ListStepMemoryRow{peaks(2000, 600), nil, peaks(2000, 1100), peaks(2000, 900)}, 1408},
		{"its own builds before its steps", peaks(10000, 700),
			[][]store.ListStepMemoryRow{peaks(2000, 1100)}, 960},
		{"its own run out of memory raises its step's figure", []store.ListStepMemoryRow{oom},
			[][]store.ListStepMemoryRow{peaks(2000, 1100)}, 2240},
		{"never more than it declares", nil, [][]store.ListStepMemoryRow{peaks(20000, 15000)}, 10000},
		{"a raise is no sample of its own builds, and raises its step's figure (qits-4034)",
			[]store.ListStepMemoryRow{{PeakMb: 7900, LimitMb: 10000, Raise: true}},
			[][]store.ListStepMemoryRow{peaks(2000, 1100)}, 9920},
	}
	for _, c := range cases {
		if got := learnedImage(10000, c.own, c.steps); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
