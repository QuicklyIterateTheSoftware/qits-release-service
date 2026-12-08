package checkout

import (
	"log/slog"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

func TestHelpers(t *testing.T) {
	if (&Service{}).log() != slog.Default() {
		t.Fatal("no logger is not the default")
	}
	long := strings.Repeat("a", 1200) + " qits_tok_abc"
	if got := clip(long); len(got) != 1000+len("…") || strings.Contains(clip("x qits_tok_abc"), "qits_tok_") {
		t.Fatalf("%q", got)
	}
	if got := lastLines("1\n2\n3\n", 2); got != "2\n3" {
		t.Fatalf("%q", got)
	}
	if short("abc") != "abc" || short(strings.Repeat("f", 40)) != strings.Repeat("f", 12) {
		t.Fatal("short")
	}
	if got := owedDetail(dsl.PlanStep{Builtin: "other", Feature: "qits-1"}); !strings.Contains(got, "qits-1 brings it") {
		t.Fatalf("%q", got)
	}
	env := NewPlatform("example.test", "qits-cli", "1.0").registries()
	if env["QITS_ARTIFACTS_CLI_PACKAGE"] != "qits-cli" || env["QITS_ARTIFACTS_CLI_VERSION"] != "1.0" {
		t.Fatalf("%v", env)
	}
	if _, ok := NewPlatform("example.test", "", "").registries()["QITS_ARTIFACTS_CLI_PACKAGE"]; ok {
		t.Fatal("a CLI without a version")
	}
}

// lease refuses every value its patterns do not take.
func TestLeaseRefusesHostileValues(t *testing.T) {
	s := &Service{Platform: NewPlatform("example.test", "", "")}
	slug, name := "qits", "qits-release-service"
	r := store.ReleaseRequest{ProjectID: "p-1", ProjectSlug: &slug, RepoName: &name}
	v := store.ReleaseVolume{WorkKey: "rel-qrels-rr-1"}
	w := store.ReleaseWorktree{Branch: "main", Path: "/workspace/fold"}
	run := store.ReleaseStepRun{Sha: strings.Repeat("a", 40)}
	step := dsl.PlanStep{Image: dsl.ImagePrefix + "go"}
	if _, err := s.lease(r, v, w, run, step, "o"); err != nil {
		t.Fatal(err)
	}
	bad := "$(touch x)"
	for what, change := range map[string]func(*store.ReleaseRequest, *store.ReleaseVolume, *store.ReleaseWorktree, *store.ReleaseStepRun, *dsl.PlanStep){
		"repository": func(r *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			r.RepoName = &bad
		},
		"no repository": func(r *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			r.RepoName, r.ProjectSlug = nil, nil
		},
		"branch": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, w *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			w.Branch = "-x"
		},
		"sha": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, run *store.ReleaseStepRun, _ *dsl.PlanStep) {
			run.Sha = bad
		},
		"path": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, w *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			w.Path = "/workspace/../etc"
		},
		"work key": func(_ *store.ReleaseRequest, v *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			v.WorkKey = "build-1"
		},
		"image": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, step *dsl.PlanStep) {
			step.Image = "docker.io/evil"
		},
	} {
		r2, v2, w2, run2, step2 := r, v, w, run, step
		change(&r2, &v2, &w2, &run2, &step2)
		if _, err := s.lease(r2, v2, w2, run2, step2, "o"); err == nil {
			t.Errorf("%s: a hostile value was taken", what)
		}
	}
}
