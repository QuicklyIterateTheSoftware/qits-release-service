package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The pacts of a build are those of the newest fetch that ran before it, in
// its worktree at its commit (qits-5294), also when they are not known.
func TestDeployedPactsOfBuild(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	w, other := worktree(t, q, "1", "FOLD", "fold"), worktree(t, q, "1", "SOURCE", "main")
	fetch := func(w store.ReleaseWorktree, gen int64, state string, ran bool, set *string) {
		t.Helper()
		s := step(t, q, w, gen, 0, "fetch", state)
		if ran {
			if err := q.SetStepNonce(ctx, store.SetStepNonceParams{ID: s.ID, Nonce: ptr("n")}); err != nil {
				t.Fatal(err)
			}
		}
		if err := q.SetStepDeployedPacts(ctx, store.SetStepDeployedPactsParams{ID: s.ID, DeployedPacts: set}); err != nil {
			t.Fatal(err)
		}
	}
	of := func(before int64, sha string) (*string, error) {
		return q.DeployedPactsOfBuild(ctx, store.DeployedPactsOfBuildParams{WorktreeID: w.ID, Sha: sha, Phase: "dependencies", Step: "fetch", Owner: "archetype", Before: before})
	}
	fetch(w, 1, "SUCCEEDED", true, ptr("one"))
	fetch(w, 2, "FAILED", true, ptr("failed"))
	fetch(w, 3, "SUCCEEDED", false, nil) // kept
	fetch(other, 1, "SUCCEEDED", true, ptr("other"))
	build := step(t, q, w, 3, 1, "build", "RUNNING")
	fetch(w, 4, "SUCCEEDED", true, nil) // it did not say
	later := step(t, q, w, 4, 1, "build", "RUNNING")
	if got, err := of(build.ID, "s"); err != nil || got == nil || *got != "one" {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := of(later.ID, "s"); err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := of(later.ID, "another commit"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
}
