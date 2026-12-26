package requests_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// What a request merged (qits-5176): the commits, sources and changes of a
// request that ended are read against main as the fold took it, never
// against main now, which holds the fold itself.

// merging is releasing with a githost that leaves out a source another one
// contains: a fold of main and one branch is the branch's tip, and the fold
// names no commit for main.
func merging(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost) {
	t.Helper()
	env, s, gh := releasing(t)
	gh.SkipContained(true)
	return env, s, gh
}

func hashes(c requests.Commits) []string {
	out := []string{}
	for _, x := range c.Commits {
		out = append(out, x.Hash)
	}
	return out
}

func paths(c requests.Changes) []string {
	out := []string{}
	for _, f := range c.Files {
		out = append(out, f.Path)
	}
	return out
}

// same fails unless two readings of a request's fold agree.
func same(t *testing.T, before, after reads) {
	t.Helper()
	if !slices.Equal(hashes(before.commits), hashes(after.commits)) || text(before.commits.Detail) != text(after.commits.Detail) {
		t.Fatalf("commits %v %q, before %v %q", hashes(after.commits), text(after.commits.Detail), hashes(before.commits), text(before.commits.Detail))
	}
	if len(before.commits.Sources) != len(after.commits.Sources) {
		t.Fatalf("sources %+v, before %+v", after.commits.Sources, before.commits.Sources)
	}
	for i, src := range before.commits.Sources {
		if got := after.commits.Sources[i]; got.Name != src.Name || text(got.TipSha) != text(src.TipSha) {
			t.Fatalf("source %+v, before %+v", got, src)
		}
	}
	if !slices.Equal(paths(before.changes), paths(after.changes)) || text(before.changes.Base) != text(after.changes.Base) {
		t.Fatalf("changes %v on %s, before %v on %s", paths(after.changes), text(after.changes.Base), paths(before.changes), text(before.changes.Base))
	}
}

// ship releases the folded request v and answers it FINALIZED, with what it
// read just before.
func ship(t *testing.T, s *requests.Service, v requests.View) (requests.View, reads) {
	t.Helper()
	before := readAll(t, s, v.ID)
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	return got, before
}

// Two requests of one repository in a row: each answers after its merge,
// and after the next one's, what it answered just before its own.
func TestAMergedRequestAnswersWhatItMerged(t *testing.T) {
	_, s, gh := merging(t)
	main := gh.Head(repo, "main")
	gh.Push(repo, "ticket/qits-1")
	gh.PushFiles(repo, "ticket/qits-1", "second.txt")
	one, oneBefore := ship(t, s, open(t, s, "ticket/qits-1").Request)
	if c := oneBefore.commits; len(c.Commits) != 2 || c.Sources[0].TipSha != nil || *oneBefore.changes.Base != main {
		t.Fatalf("the fold is not the case of the ticket: %+v", oneBefore)
	}
	same(t, oneBefore, readAll(t, s, one.ID))
	// The request itself keeps each source's commit.
	if src := one.Sources; len(src) != 2 || text(src[0].HeadSha) != main || text(src[1].HeadSha) != *one.MergedSha {
		t.Fatalf("%+v", src)
	}

	second := gh.Head(repo, "main")
	gh.Push(repo, "ticket/qits-2")
	gh.Push(repo, "ticket/qits-3")
	v := open(t, s, "ticket/qits-2").Request
	if _, err := s.Join(ctx, repo, v.ID, "ticket/qits-3", "", system); err != nil {
		t.Fatal(err)
	}
	two, twoBefore := ship(t, s, get(t, s, v.ID))
	if len(twoBefore.commits.Commits) != 3 || *twoBefore.changes.Base != second {
		t.Fatalf("%+v", twoBefore)
	}
	same(t, oneBefore, readAll(t, s, one.ID))
	same(t, twoBefore, readAll(t, s, two.ID))
}

// Main moves on by a push of its own after the request's merge.
func TestAMergedRequestAfterMainMovedOn(t *testing.T) {
	_, s, gh := merging(t)
	v, before := ship(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	gh.PushFiles(repo, "main", "elsewhere.txt")
	same(t, before, readAll(t, s, v.ID))
}

// An open request without a commit for main reads against main now, as
// before (qits-5176 changes ended requests only).
func TestAnOpenRequestReadsAgainstMainNow(t *testing.T) {
	_, s, gh := merging(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	now := gh.Push(repo, "main")
	if c, err := s.ChangesOf(ctx, repo, v.ID, 0); err != nil || *c.Base != now {
		t.Fatalf("%v %+v", err, c)
	}
}

// A withdrawn request whose sources shipped with another one still shows
// the commits it had folded.
func TestAWithdrawnRequestWhoseSourcesShipped(t *testing.T) {
	_, s, gh := merging(t)
	b := branch(gh, "ticket/qits-1")
	v := open(t, s, b).Request
	before := readAll(t, s, v.ID)
	if _, err := s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
		t.Fatal(err)
	}
	ship(t, s, open(t, s, b).Request)
	same(t, before, readAll(t, s, v.ID))
	if len(before.commits.Commits) != 1 {
		t.Fatalf("%+v", before.commits)
	}
}

// A fold that added nothing still says so once its request ended.
func TestAFoldOfNothingSaysSo(t *testing.T) {
	_, s, _ := merging(t)
	v := open(t, s, "main").Request
	before := readAll(t, s, v.ID)
	verdict(t, s, v, requests.VerdictGreen, "")
	if _, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), *v.MergedSha, nil, alice); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	if before.commits.Detail == nil || !strings.HasPrefix(*before.commits.Detail, "The fold brought nothing in") {
		t.Fatalf("%+v", before.commits)
	}
	same(t, before, readAll(t, s, v.ID))
}

// old is a legacy request (V0049) that ended at minute n on fold: it keeps
// its sources by name and no commit of main.
func old(t *testing.T, env *testkit.Env, id string, n int, state, fold string, branches ...string) {
	t.Helper()
	legacyRequest(t, env, id, repo, "qits-ci-service", n, "2026.1101."+id[len(id)-1:])
	at := time.Date(2026, 11, 1, 10, n, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`delete from release_release where request_id = $1`, id)
	exec(`update release_request set state = $2, merged_sha = $3, version = null where id = $1`, id, state, fold)
	for i, b := range append([]string{"main"}, branches...) {
		exec(`insert into release_request_source (request_id, branch, priority, added_at, feature, explicit_join)
			values ($1, $2, 'MEDIUM', $3, false, false)`,
			id, b, at.Add(time.Duration(i)*time.Second))
	}
}

// commitOn writes a commit onto a branch as the release does.
func commitOn(t *testing.T, s *requests.Service, gh *testkit.Githost, branch, message string) string {
	t.Helper()
	head := gh.Head(repo, branch)
	c, err := s.Releases.Commit(ctx, repo, githost.CommitFiles{Ref: "refs/heads/" + branch, Message: message,
		Files: map[string]string{"pom.xml": message}, Parent: head, ExpectedOld: head})
	if err != nil {
		t.Fatal(err)
	}
	return c.SHA
}

// A request that kept no commit of main (the legacy rows of V0049, and
// those before qits-3381) reads against the release before it: that
// release's commit, or its fold where the release wrote none.
func TestAnOldRequestReadsAgainstTheReleaseBefore(t *testing.T) {
	env, s, gh := merging(t)
	first := gh.Push(repo, "main")
	stamped := commitOn(t, s, gh, "main", "release(2026.1101.1): release request qits-ci-service-rr-1")
	a := gh.PushFiles(repo, "main", "a.txt")
	b := gh.PushFiles(repo, "main", "b.txt")
	c := gh.PushFiles(repo, "main", "c.txt")
	old(t, env, "old-1", 1, requests.Finalized, first, "ticket/qits-1")
	old(t, env, "old-2", 2, requests.Finalized, b, "ticket/qits-2")
	old(t, env, "old-3", 3, requests.Finalized, c, "ticket/qits-3")
	old(t, env, "old-4", 4, requests.Finalized, c)                   // nothing over old-3
	old(t, env, "old-5", 5, requests.Withdrawn, stamped)             // nothing over old-1, which ended before
	old(t, env, "old-6", 6, requests.Withdrawn, b, "ticket/qits-2")  // shipped with old-2 while it was open
	old(t, env, "old-7", 7, requests.Withdrawn, "00", "ticket/gone") // its fold is pruned
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set created_at = '2026-11-01T10:01:30Z' where id = 'old-6'`); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]struct {
		base    string
		commits []string
		files   []string
		detail  string
	}{
		"old-2": {stamped, []string{b, a}, []string{"a.txt", "b.txt"}, ""},
		"old-3": {b, []string{c}, []string{"c.txt"}, ""},
		"old-4": {c, nil, nil, "The fold brought nothing in: every source was already contained in what it was folded onto"},
		"old-5": {stamped, nil, nil, "The fold brought nothing in: every source was already contained in what it was folded onto"},
		"old-6": {stamped, []string{b, a}, []string{"a.txt", "b.txt"}, ""},
	} {
		r := readAll(t, s, id)
		if !slices.Equal(hashes(r.commits), append([]string{}, want.commits...)) || text(r.commits.Detail) != want.detail ||
			text(r.changes.Base) != want.base || !slices.Equal(paths(r.changes), append([]string{}, want.files...)) {
			t.Errorf("%s: %v %q, changes %v on %s", id, hashes(r.commits), text(r.commits.Detail), paths(r.changes), text(r.changes.Base))
		}
	}
	src := readAll(t, s, "old-2").commits.Sources
	if len(src) != 2 || src[0].Name != "main" || src[1].Name != "ticket/qits-2" || src[1].TipSha != nil {
		t.Fatalf("%+v", src)
	}
	if r := readAll(t, s, "old-7"); text(r.commits.Detail) != gone || text(r.changes.Detail) != gone {
		t.Fatalf("%+v", r)
	}
}

// The first release ever, from before main's commit was kept: no commit is
// known to read it against. Its changes are its whole tree, and its commits
// say why there are none.
func TestTheFirstReleaseEver(t *testing.T) {
	env, s, gh := merging(t)
	old(t, env, "old-1", 1, requests.Finalized, gh.Push(repo, "main"), "ticket/qits-1")
	r := readAll(t, s, "old-1")
	if len(r.commits.Commits) != 0 || !strings.HasPrefix(text(r.commits.Detail), "No release came before this one") || len(r.changes.Files) != 2 {
		t.Fatalf("%+v %+v", r.commits, r.changes)
	}
}
