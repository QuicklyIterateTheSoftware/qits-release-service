package requests_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

func deletedCommitOf(t *testing.T, s *requests.Service, branch string) (step, deletedCommit string) {
	t.Helper()
	got, err := s.BranchDeliveries(ctx, branch, "", "")
	if err != nil || len(got.Deliveries) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	d := got.Deliveries[0]
	if d.DeletedCommit != nil {
		return d.Step, *d.DeletedCommit
	}
	return d.Step, ""
}

func wantDeletedCommit(t *testing.T, s *requests.Service, branch, wantStep, wantSHA string) {
	t.Helper()
	step, got := deletedCommitOf(t, s, branch)
	if step != wantStep || got != wantSHA {
		t.Fatalf("%s is %s, deletedCommit=%q; want %s, %q", branch, step, got, wantStep, wantSHA)
	}
}

// Deleting a branch records its last commit on branch_delivery across
// single-source withdrawn, multi-source re-folded, unfolded/queued,
// already-withdrawn, pushed, and live rows; re-pushing clears it; and
// deleting a branch with no delivery row creates none (qits-5789).
func TestDeletedCommitRecordedAndCleared(t *testing.T) {
	t.Run("single-source withdrawn and cleared on re-push", func(t *testing.T) {
		_, s, gh := setup(t)
		const b = "ticket/qits-1"
		v := open(t, s, branch(gh, b)).Request
		sha := gh.Head(repo, b)
		gh.Delete(repo, b)
		if err := deleted(s, b, sha); err != nil {
			t.Fatal(err)
		}
		r, err := s.Get(ctx, repo, v.ID)
		if err != nil || r.State != requests.Withdrawn {
			t.Fatalf("request = %+v %v", r, err)
		}
		wantDeletedCommit(t, s, b, requests.DeliveryJoined, sha)

		// Pushing the branch again clears deletedCommit.
		gh.Push(repo, b)
		hear(t, s, requests.NamePublishCommit, repo, b)
		wantDeletedCommit(t, s, b, requests.DeliveryJoined, "")
	})

	t.Run("multi-source re-folded", func(t *testing.T) {
		_, s, gh := setup(t)
		const b1, b2 = "ticket/qits-1", "ticket/qits-2"
		open(t, s, branch(gh, b1))
		open(t, s, branch(gh, b2))
		sha2 := gh.Head(repo, b2)
		gh.Delete(repo, b2)
		if err := deleted(s, b2, sha2); err != nil {
			t.Fatal(err)
		}
		s.FoldOwed(ctx)
		wantDeletedCommit(t, s, b2, requests.DeliveryJoined, sha2)
		wantDeletedCommit(t, s, b1, requests.DeliveryJoined, "")
	})

	t.Run("unfolded queued request", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
		open(t, s, branch(gh, "ticket/qits-1"))
		q := open(t, s, branch(gh, "ticket/qits-2")).Request
		if q.State != requests.Queued {
			t.Fatalf("state = %s, want QUEUED", q.State)
		}
		sha := gh.Head(repo, "ticket/qits-2")
		gh.Delete(repo, "ticket/qits-2")
		if err := deleted(s, "ticket/qits-2", sha); err != nil {
			t.Fatal(err)
		}
		r, err := s.Get(ctx, repo, q.ID)
		if err != nil || r.State != requests.Withdrawn {
			t.Fatalf("request = %+v %v", r, err)
		}
		wantDeletedCommit(t, s, "ticket/qits-2", requests.DeliveryJoined, sha)
	})

	t.Run("already withdrawn request", func(t *testing.T) {
		_, s, gh := setup(t)
		const b = "ticket/qits-1"
		v := open(t, s, branch(gh, b)).Request
		if _, err := s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
			t.Fatal(err)
		}
		sha := gh.Head(repo, b)
		gh.Delete(repo, b)
		if err := deleted(s, b, sha); err != nil {
			t.Fatal(err)
		}
		wantDeletedCommit(t, s, b, requests.DeliveryWithdrawn, sha)

		// Pushing again moves the withdrawn row back to PUSHED and clears deletedCommit.
		gh.Push(repo, b)
		hear(t, s, requests.NamePublishCommit, repo, b)
		wantDeletedCommit(t, s, b, requests.DeliveryPushed, "")
	})

	t.Run("pushed row and missing row", func(t *testing.T) {
		_, s, gh := setup(t)
		const b = "ticket/qits-1"
		gh.Push(repo, b)
		hear(t, s, requests.NamePublishCommit, repo, b)
		sha := gh.Head(repo, b)
		gh.Delete(repo, b)
		if err := deleted(s, b, sha); err != nil {
			t.Fatal(err)
		}
		wantDeletedCommit(t, s, b, requests.DeliveryPushed, sha)

		gh.Push(repo, b)
		hear(t, s, requests.NamePublishCommit, repo, b)
		wantDeletedCommit(t, s, b, requests.DeliveryPushed, "")

		// No delivery row exists: untouched, no row created.
		if err := deleted(s, "ticket/qits-never-seen", sha); err != nil {
			t.Fatal(err)
		}
		got, err := s.BranchDeliveries(ctx, "ticket/qits-never-seen", "", "")
		if err != nil || len(got.Deliveries) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("live row", func(t *testing.T) {
		_, s, gh := setup(t)
		const b = "ticket/qits-1"
		v := open(t, s, branch(gh, b)).Request
		s.FoldOwed(ctx)
		r, err := s.Get(ctx, repo, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.MoveState(ctx, v.ID, r.State, requests.Released); err != nil {
			t.Fatal(err)
		}
		if err := s.MoveState(ctx, v.ID, requests.Released, requests.Finalized); err != nil {
			t.Fatal(err)
		}
		sha := gh.Head(repo, b)
		gh.Delete(repo, b)
		if err := deleted(s, b, sha); err != nil {
			t.Fatal(err)
		}
		wantDeletedCommit(t, s, b, requests.DeliveryLive, sha)

		gh.Push(repo, b)
		hear(t, s, requests.NamePublishCommit, repo, b)
		wantDeletedCommit(t, s, b, requests.DeliveryLive, "")
	})
}
