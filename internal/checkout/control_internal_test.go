package checkout

import (
	"context"
	"errors"
	"testing"
	"time"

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
