package requests_test

import (
	"net/http"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The family of a work item's branch is that branch and <branch>-<suffix>, in
// every project, and no branch of an item with a longer number (qits-5428).
func TestTheFamilyOfABranch(t *testing.T) {
	env := testkit.Start(t)
	s, gh := env.Deps.Requests, env.Githost
	gh.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-alpha-service", ShortSlug: "alp"})
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p2", ProjectSlug: "nodes", Name: "nodes-beta-service", ShortSlug: "bet"})
	for _, at := range [][2]string{{"r1", "ticket/nodes-54"}, {"r2", "ticket/nodes-54"}, {"r2", "ticket/nodes-54-pact"}, {"r2", "ticket/nodes-54-"},
		{"r2", "ticket/nodes-540"}, {"r2", "ticket/nodes-540-pact"}, {"r2", "epic/nodes-54"}, {"r2", "ticket/nodesx54-pact"}} {
		gh.Push(at[0], at[1])
		if err := s.BranchMoved(ctx, at[0], at[1]); err != nil {
			t.Fatal(err)
		}
	}
	asked, err := s.Open(ctx, "r2", "ticket/nodes-54-pact", "", system)
	if err != nil {
		t.Fatal(err)
	}
	family := func(branch string) (out []string) {
		t.Helper()
		got, err := s.BranchFamily(ctx, branch)
		if err != nil || got.Branch != branch || got.Deliveries == nil {
			t.Fatalf("%+v %v", got, err)
		}
		for _, d := range got.Deliveries {
			if d.ProjectSlug == nil || d.ProjectID == "" {
				t.Fatalf("no project: %+v", d)
			}
			row := *d.ProjectSlug + "/" + d.Repository + " " + d.Branch + " " + d.Step
			if d.QualifiedID != nil {
				row += " " + *d.QualifiedID
			}
			out = append(out, row)
		}
		slices.Sort(out)
		return out
	}
	want := []string{"nodes/nodes-beta-service ticket/nodes-54 PUSHED", "nodes/nodes-beta-service ticket/nodes-54-pact JOINED " + asked.Request.QualifiedID,
		"qits/qits-alpha-service ticket/nodes-54 PUSHED"}
	if got := family("ticket/nodes-54"); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A character that LIKE reads as a wildcard is itself.
	for _, none := range []string{"ticket/nodes-9", "ticket/nodes_54", "ticket/%"} {
		if got := family(none); len(got) != 0 {
			t.Fatalf("%s: %q", none, got)
		}
	}
	_, err = s.BranchFamily(ctx, " ")
	refusal(t, err, http.StatusBadRequest, "branch is required")
}

// A push whose repository cannot be read is offered again: the ledger must not
// lose a branch that qits-projects waits for (qits-5428). One of a repository
// that is gone is not.
func TestAPushIsNotLostFromTheLedger(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	b := branch(gh, "ticket/qits-7")
	rows := func() int {
		t.Helper()
		got, err := s.BranchFamily(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		return len(got.Deliveries)
	}
	f.repository = errDown
	push := frame(requests.NamePublishCommit, repo, b)
	if err := s.Listener().Handle(ctx, nil, push); err == nil || rows() != 0 {
		t.Fatalf("down: %v, %d rows", err, rows())
	}
	f.repository = nil
	if err := s.Listener().Handle(ctx, nil, push); err != nil || rows() != 1 {
		t.Fatalf("up again: %v, %d rows", err, rows())
	}
	if err := s.Listener().Handle(ctx, nil, frame(requests.NamePublishCommit, "no-such-repository", b)); err != nil || rows() != 1 {
		t.Fatalf("gone: %v, %d rows", err, rows())
	}
}
