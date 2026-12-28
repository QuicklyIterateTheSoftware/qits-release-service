package checkout

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/archetypes"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
)

// A step that publishes may have pushed part of its output: a cancel
// leaves it to finish.
func TestPublishes(t *testing.T) {
	for _, c := range []struct {
		phase, step string
		want        bool
	}{
		{string(dsl.Publish), dsl.PublishArtifactsStep, true},
		{string(dsl.Publish), dsl.StageArtifactsStep, true},
		{string(dsl.Automation), "publish entity-diagram", true},
		{string(dsl.Automation), "run entity-diagram", false},
		{string(dsl.Build), "npm test", false},
		{string(dsl.Checkout), "checkout", false},
	} {
		if got := publishes(store.ReleaseStepRun{Phase: c.phase, Step: c.step}); got != c.want {
			t.Errorf("%s/%s: %v, want %v", c.phase, c.step, got, c.want)
		}
	}
}

// A request's container is ended when its step daemon stays away (qits-5338),
// also once a step in it was stopped and nobody knows how far it came. So no
// step runs there that is given what a push needs: each of those runs in the
// preparer, which that limit never ends, whatever its job says.
func TestNoPublishStepThatPushesRunsInARequestsContainer(t *testing.T) {
	preparer, container := apigen.ReleaseStepPlacePreparer.String(), apigen.ReleaseStepPlaceContainer.String()
	job := int64(7)
	pushes := map[string]bool{}
	for _, archetype := range archetypes.Names() {
		a, err := archetypes.Load(archetype)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := dsl.Compose(&a, nil, dsl.Inputs{HasSourcemaps: true, HasDaemon: true, HasDaemonSbom: true, DaemonSbomDir: "x", RoutesFrom: "routes", HasOciMaven: true})
		if err != nil {
			t.Fatal(err)
		}
		steps := automations.Steps(automations.Kind{Name: "entity-diagram", Script: "true"}, "img")
		for _, ph := range plan.Phases {
			steps = append(steps, ph.Steps...)
		}
		for _, step := range steps {
			run := store.ReleaseStepRun{Phase: string(step.Phase), Step: step.Name, Owner: string(step.Owner), JobID: &job}
			if !publishes(run) {
				continue
			}
			// A job planned in the container by a version before.
			given := credentialed(storedStep(run))
			if got := (places{job: container}).of(run); given != (got == preparer) {
				t.Errorf("%s %s of %s: given a credential: %v, and it runs in the %s", archetype, step.Name, step.Owner, given, got)
			}
			if given {
				pushes[step.Name] = true
			}
		}
	}
	for _, name := range []string{dsl.PublishArtifactsStep, dsl.FetchBaselinesStep, dsl.SignApkStep, "publish entity-diagram"} {
		if !pushes[name] {
			t.Errorf("%s was not looked at", name)
		}
		delete(pushes, name)
	}
	if len(pushes) != 0 {
		t.Errorf("a new step that is given a credential: %v; say in this test's list what happens when it is lost", pushes)
	}
}

// The warning's command for a publish step says who may end its request.
func TestTheWayOutOfATaggedRelease(t *testing.T) {
	slug, name, version := "qits", "qits-release-service", "2026.1227.1"
	r := store.ReleaseRequest{ID: "r", ProjectID: "p", ProjectSlug: &slug, RepoID: "q", RepoName: &name, QualifiedID: "qrels-rr-439"}
	run := store.ReleaseStepRun{ID: 7, Phase: string(dsl.Publish), Step: "publish jars"}
	command := "qits release-request withdraw --project=qits --repository=qits-release-service --request=qrels-rr-439"
	if got := wayOut(r, run, true); got != "a publish step takes no cancel, the end of its request ends it: "+command {
		t.Error(got)
	}
	r.Version = &version
	if got := wayOut(r, run, true); got != "a publish step takes no cancel, the end of its request ends it (its version is tagged, so only a person or an admin agent may): "+command {
		t.Error(got)
	}
}

// A cancel waits for the checkout pass's lock, and gives up after a while.
func TestPassLockWaits(t *testing.T) {
	ctx := context.Background()
	s := &Service{DB: testdb.Database(t)}
	defer func(w time.Duration) { cancelWait = w }(cancelWait)
	cancelWait = 300 * time.Millisecond
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "checkout-pass")
	if err != nil || !ok {
		t.Fatalf("the pass's lock: %v %v", ok, err)
	}
	if _, err := s.passLock(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("while a pass holds it: %v", err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		unlock()
	}()
	release, err := s.passLock(ctx)
	if err != nil {
		t.Fatalf("once the pass let go: %v", err)
	}
	release()
}
