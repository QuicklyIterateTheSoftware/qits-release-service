package requests_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// deleted hands the listener the deletion of a branch that stood at sha.
func deleted(s *requests.Service, branch, sha string) error {
	raw, _ := json.Marshal(map[string]any{"repoId": repo, "branch": branch, "sha": sha})
	return s.Listener().Handle(ctx, nil, eventstream.Frame{ID: "e1", Name: requests.NameDeleteBranch, Payload: string(raw)})
}

// delivered is the branch's delivery: its step and the commit it was given up at.
func delivered(t *testing.T, s *requests.Service, branch string) (step, commit string) {
	t.Helper()
	got, err := s.BranchDeliveries(ctx, branch, "", "")
	if err != nil || len(got.Deliveries) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if d := got.Deliveries[0]; d.GivenUpCommit != nil {
		return d.Step, *d.GivenUpCommit
	}
	return got.Deliveries[0].Step, ""
}

func wantDelivery(t *testing.T, s *requests.Service, branch, step, commit string) {
	t.Helper()
	if gotStep, got := delivered(t, s, branch); gotStep != step || got != commit {
		t.Fatalf("%s is %s, given up at %q; want %s, %q", branch, gotStep, got, step, commit)
	}
}

// The delivery of a given-up branch says so beside its step, and nobody hears
// of a new step: qits-projects, the waits and the CLI go on as before. A push
// makes it a branch like any other.
func TestAGivenUpBranchSaysSo(t *testing.T) {
	env, s, gh := setup(t)
	const b = "ticket/qits-1"
	gh.Push(repo, b)
	hear(t, s, requests.NamePublishCommit, repo, b)
	env.Bus.Reset()
	sha := gh.GiveUp(repo, b)
	if err := deleted(s, b, sha); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryPushed, sha)
	if got, _ := s.BranchDeliveries(ctx, b, "", ""); got.Everywhere == nil || *got.Everywhere != requests.DeliveryPushed {
		t.Errorf("everywhere = %v", got.Everywhere)
	}
	if n := len(env.Bus.Of(events.NameBranchDeliveryChanged)); n != 0 {
		t.Errorf("%d events", n)
	}
	gh.Push(repo, b)
	gh.Push(repo, b) // another commit than before
	hear(t, s, requests.NamePublishCommit, repo, b)
	wantDelivery(t, s, b, requests.DeliveryPushed, "")

	// Deleted without keeping the commit: not given up.
	head := gh.Head(repo, b)
	gh.Delete(repo, b)
	if err := deleted(s, b, head); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryPushed, "")
	// A branch without a delivery gets none.
	if err := deleted(s, "ticket/qits-2", sha); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.BranchDeliveries(ctx, "ticket/qits-2", "", ""); len(got.Deliveries) != 0 {
		t.Errorf("%+v", got)
	}
}

// A branch whose request was withdrawn can be given up too.
func TestAGivenUpBranchOfAWithdrawnRequest(t *testing.T) {
	_, s, gh := setup(t)
	const b = "ticket/qits-1"
	v := open(t, s, branch(gh, b)).Request
	if _, err := s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
		t.Fatal(err)
	}
	sha := gh.GiveUp(repo, b)
	if err := deleted(s, b, sha); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryWithdrawn, sha)
}

// A release deletes its branch. That is no giving up, also when the git host
// keeps the commit from before; what was pushed after the release is.
func TestAReleasedBranchIsNotGivenUp(t *testing.T) {
	_, s, gh := setup(t)
	const b = "ticket/qits-1"
	v := open(t, s, branch(gh, b)).Request
	s.FoldOwed(ctx)
	for _, move := range [][2]string{{"", requests.Released}, {requests.Released, requests.Finalized}} {
		from := move[0]
		if from == "" {
			r, err := s.Get(ctx, repo, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			from = r.State
		}
		if err := s.MoveState(ctx, v.ID, from, move[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleted(s, b, gh.GiveUp(repo, b)); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryLive, "")

	gh.Push(repo, b)
	gh.Push(repo, b) // another commit than before
	hear(t, s, requests.NamePublishCommit, repo, b)
	sha := gh.GiveUp(repo, b)
	if err := deleted(s, b, sha); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryLive, sha)
}

// A git host that does not answer has the deletion offered again. One that
// refuses the question does not hold the listener up.
func TestAnUnansweredQuestionAboutAGivenUpBranch(t *testing.T) {
	_, s, gh := setup(t)
	var logs bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	const b = "ticket/qits-1"
	gh.Push(repo, b)
	hear(t, s, requests.NamePublishCommit, repo, b)
	sha := gh.GiveUp(repo, b)
	gh.Answer(testkit.ReadContains, http.StatusServiceUnavailable, map[string]string{})
	if err := deleted(s, b, sha); err == nil {
		t.Fatal("no error")
	}
	gh.Answer(testkit.ReadContains, http.StatusBadRequest, map[string]string{"error": "bad-request"})
	if err := deleted(s, b, sha); err != nil {
		t.Fatal(err)
	}
	wantDelivery(t, s, b, requests.DeliveryPushed, "")
	// Kept WARN per qits-5517: a refused githost lookup must remain WARN.
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a deleted branch is not looked up at the githost") {
		t.Fatalf("refused lookup should still log WARN: %s", got)
	}
}
