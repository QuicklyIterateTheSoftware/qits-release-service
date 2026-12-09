package checkout

import (
	"context"
	"log/slog"
	"strconv"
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
	l, err := s.lease(r, v, w, run, step, "o")
	if err != nil {
		t.Fatal(err)
	}
	// Only a UUID names the node git mirror's directory of the project (qits-3545).
	if _, ok := l.Env["QITS_CI_PROJECT_ID"]; ok || l.Repository != name {
		t.Fatalf("a project id that is no UUID reached the step: %v %q", l.Env, l.Repository)
	}
	uuid := store.ReleaseRequest{ProjectID: "0b6c1f2e-4d3a-4b5c-8d9e-0f1a2b3c4d5e", ProjectSlug: &slug, RepoName: &name}
	if l, err := s.lease(uuid, v, w, run, step, "o"); err != nil || l.Env["QITS_CI_PROJECT_ID"] != uuid.ProjectID {
		t.Fatalf("%v %v", err, l.Env)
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

type countingPinner struct{ n int }

func (c *countingPinner) Pin(_ context.Context, ref string) (string, error) {
	c.n++
	return ref + "-" + strconv.Itoa(c.n), nil
}

// Each request keeps its own digests until its volume is gone; then the
// next ask of that request asks the registry again.
func TestPinsAreKeptPerRequestAndForgotten(t *testing.T) {
	p := &countingPinner{}
	s := &Service{Images: p}
	a, b := store.ReleaseRequest{ID: "a"}, store.ReleaseRequest{ID: "b"}
	ctx := context.Background()
	first, _ := s.pin(ctx, a, "img:1")
	again, _ := s.pin(ctx, a, "img:1")
	other, _ := s.pin(ctx, b, "img:1")
	if first != "img:1-1" || again != first || other != "img:1-2" {
		t.Fatalf("%s %s %s", first, again, other)
	}
	s.forgetPins("a")
	if got, _ := s.pin(ctx, a, "img:1"); got != "img:1-3" {
		t.Fatalf("%s", got)
	}
	if got, _ := s.pin(ctx, b, "img:1"); got != "img:1-2" {
		t.Fatalf("%s", got)
	}
	none := &Service{}
	if got, err := none.pin(ctx, a, "img:1"); got != "img:1" || err != nil {
		t.Fatalf("%s %v", got, err)
	}
}

// Where each kind of step runs: the platform's in the preparer, but an
// automation's run step; an archetype's dependency step there only when
// it says it runs no repository code; everything else in the container.
func TestPlaceOf(t *testing.T) {
	for _, c := range []struct {
		step dsl.PlanStep
		want string
	}{
		{dsl.PlanStep{Phase: dsl.Checkout, Name: "checkout", Owner: dsl.OwnerPlatform}, PlacePreparer},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "publish openapi", Owner: dsl.OwnerPlatform}, PlaceContainer},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "run openapi", Owner: dsl.OwnerPlatform}, PlaceContainer},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "go modules", Owner: dsl.OwnerArchetype}, PlacePreparer},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "npm packages", Owner: dsl.OwnerArchetype}, PlacePreparer},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "d", Owner: dsl.OwnerRepository}, PlacePreparer},
		{dsl.PlanStep{Phase: dsl.Checkout, Name: "c", Owner: dsl.OwnerRepository}, PlacePreparer},
		{dsl.PlanStep{Phase: dsl.Build, Name: "b", Owner: dsl.OwnerArchetype}, PlaceContainer},
		{dsl.PlanStep{Phase: dsl.Publish, Name: "p", Owner: dsl.OwnerRepository}, PlaceContainer},
		{dsl.PlanStep{Phase: dsl.Publish, Name: "stage artifacts", Owner: dsl.OwnerPlatform}, PlaceContainer},
		{dsl.PlanStep{Phase: dsl.Build, Name: "submit reports", Owner: dsl.OwnerPlatform}, PlaceContainer},
	} {
		if got := placeOf(c.step); got != c.want {
			t.Errorf("%s/%s by %s: %s, want %s", c.step.Phase, c.step.Name, c.step.Owner, got, c.want)
		}
	}
}
