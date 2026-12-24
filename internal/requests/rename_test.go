package requests_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// hearRename hands the listener a RepositoryRenamed, as the githost sends it.
func hearRename(s *requests.Service, repoID, from, to string) error {
	raw, _ := json.Marshal(map[string]any{"projectId": "qits", "repositoryId": repoID, "oldName": from, "newName": to, "renamedAt": "2026-12-24T12:00:00Z"})
	return s.RenamesListener().Handle(ctx, nil, eventstream.Frame{ID: "e1", Name: requests.NameRepositoryRenamed, Payload: string(raw)})
}

// storedNames are the names repoID is stored under, per table.
func storedNames(t *testing.T, env *testkit.Env, repoID string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, table := range []string{"release_request", "branch_delivery", "release_test_failure"} {
		rows, err := env.Deps.DB.Query(ctx, `select distinct coalesce(repo_name, '') from `+table+` where repo_id = $1 order by 1`, repoID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			out[table] = append(out[table], name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// wantNames fails unless every table has repoID under name alone.
func wantNames(t *testing.T, env *testkit.Env, repoID, name string) {
	t.Helper()
	got := storedNames(t, env, repoID)
	for _, table := range []string{"release_request", "branch_delivery", "release_test_failure"} {
		if !slices.Equal(got[table], []string{name}) {
			t.Fatalf("%s of %s: %v, want %s", table, repoID, got[table], name)
		}
	}
}

// runID numbers the step runs of named's test failures.
var runID atomic.Int64

// named gives the githost a repository, with an ended request, an open one,
// their branch deliveries and a test failure here.
func named(t *testing.T, env *testkit.Env, id, project, name, short string) (ended, open requests.View) {
	t.Helper()
	s, gh := env.Deps.Requests, env.Githost
	gh.AddRepository(testkit.Repo{ID: id, ProjectID: project, ProjectSlug: "slug-" + project, Name: name, ShortSlug: short, Archetype: "SERVICE"})
	ask := func(branch string) requests.View {
		gh.Push(id, branch)
		a, err := s.Open(ctx, id, branch, "", system)
		if err != nil {
			t.Fatal(err)
		}
		return a.Request
	}
	first := ask("ticket/qits-1")
	ended, err := s.Withdraw(ctx, id, first.ID, "", system)
	if err != nil {
		t.Fatal(err)
	}
	open = ask("ticket/qits-2")
	if _, err := env.Deps.DB.Exec(ctx, `insert into release_test_failure (project_id, repo_id, repo_name, request_id, qualified_id, step_run_id, step, attempt, sha, name, lines, failed_at)
		values ($1, $2, $3, $4, $5, $6, 'build', 1, $7, 'TestX', '[]', now())`,
		project, id, name, open.ID, open.QualifiedID, runID.Add(1), fmt.Sprintf("%040d", 1)); err != nil {
		t.Fatal(err)
	}
	return ended, open
}

// A rename reaches every row of the repository, ended requests too, and
// changes nothing else of them. The same event again changes nothing.
func TestARenameIsFollowed(t *testing.T) {
	env := testkit.Start(t)
	s := env.Deps.Requests
	ended, live := named(t, env, "r1", "p1", "qits-a", "a")
	named(t, env, "r2", "p1", "qits-b", "b")
	ended, live = requestOf(t, s, "r1", ended.ID), requestOf(t, s, "r1", live.ID)

	env.Githost.Rename("r1", "qits-c")
	for range 2 {
		if err := hearRename(s, "r1", "qits-a", "qits-c"); err != nil {
			t.Fatal(err)
		}
		wantNames(t, env, "r1", "qits-c")
		wantNames(t, env, "r2", "qits-b")
	}
	for _, was := range []requests.View{ended, live} {
		is := requestOf(t, s, "r1", was.ID)
		if text(is.RepoName) != "qits-c" || is.State != was.State || is.QualifiedID != was.QualifiedID || string(is.UpdatedAt) != string(was.UpdatedAt) {
			t.Fatalf("%+v\nwas %+v", is, was)
		}
	}
	// The branch's row is found by the new name, and not by the old one.
	for name, n := range map[string]int{"qits-c": 1, "qits-a": 0} {
		if got, err := s.BranchDeliveries(ctx, "ticket/qits-2", name, ""); err != nil || len(got.Deliveries) != n {
			t.Fatalf("%s: %+v %v", name, got.Deliveries, err)
		}
	}
}

func requestOf(t *testing.T, s *requests.Service, repoID, id string) requests.View {
	t.Helper()
	v, err := s.Get(ctx, repoID, id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Two renames heard in the wrong order leave the name the githost has now.
func TestRenamesInTheWrongOrder(t *testing.T) {
	env := testkit.Start(t)
	s := env.Deps.Requests
	named(t, env, "r1", "p1", "qits-a", "a")
	env.Githost.Rename("r1", "qits-c")
	for _, e := range [][2]string{{"qits-b", "qits-c"}, {"qits-a", "qits-b"}} {
		if err := hearRename(s, "r1", e[0], e[1]); err != nil {
			t.Fatal(err)
		}
		wantNames(t, env, "r1", "qits-c")
	}
}

// An unknown repository, one the githost no longer has and a payload that
// does not decode are handled; a githost that does not answer is not.
func TestARenameOfNothingHere(t *testing.T) {
	env := testkit.Start(t)
	s, gh := env.Deps.Requests, env.Githost
	named(t, env, "r1", "p1", "qits-a", "a")
	gh.AddRepository(testkit.Repo{ID: "r9", ProjectID: "p1", Name: "qits-z"})
	if err := hearRename(s, "r9", "qits-y", "qits-z"); err != nil {
		t.Fatal(err)
	}
	var counters int
	if err := env.Deps.DB.QueryRow(ctx, `select count(*) from repository_counter where repo_id = 'r9'`).Scan(&counters); err != nil || counters != 0 {
		t.Fatalf("an unknown repository left %d rows: %v", counters, err)
	}
	if err := s.RenamesListener().Handle(ctx, nil, eventstream.Frame{Name: requests.NameRepositoryRenamed, Payload: "[1"}); err != nil {
		t.Fatal(err)
	}
	gh.RemoveRepository("r1")
	if err := hearRename(s, "r1", "qits-a", "qits-b"); err != nil {
		t.Fatal(err)
	}
	wantNames(t, env, "r1", "qits-a")
	// No answer: the event is offered again, and the name comes then.
	gh.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", Name: "qits-b"})
	there := s.Githost
	s.Githost = githost.New("http://127.0.0.1:1", testkit.Tokens("t"))
	if err := hearRename(s, "r1", "qits-a", "qits-b"); err == nil {
		t.Fatal("the event is handled though the githost did not answer")
	}
	wantNames(t, env, "r1", "qits-a")
	s.Githost = there
	if err := hearRename(s, "r1", "qits-a", "qits-b"); err != nil {
		t.Fatal(err)
	}
	wantNames(t, env, "r1", "qits-b")
}

// The comparison corrects a rename nobody heard, on the first round of Run
// too, and a name an older replica wrote back. A deleted repository keeps
// its last name. A name that another repository has now goes to that one's
// rows alone.
func TestTheNamesAreCompared(t *testing.T) {
	env := testkit.Start(t)
	s, gh := env.Deps.Requests, env.Githost
	named(t, env, "r1", "p1", "qits-a", "a")
	named(t, env, "gone", "p1", "qits-gone", "g")
	named(t, env, "other", "p2", "qits-a", "o") // the same name in another project
	compare := func() {
		t.Helper()
		if err := s.NamesPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	gh.Rename("r1", "archived_qits-a")
	named(t, env, "r2", "p1", "qits-a", "n") // the old name's next repository
	gh.RemoveRepository("gone")

	// The githost is away: nothing changes, and the pass does not fail.
	gh.Answer(testkit.ReadRepositories, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	compare()
	wantNames(t, env, "r1", "qits-a")
	gh.Answer(testkit.ReadRepositories, 0, nil)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { s.Run(runCtx, time.Hour); close(done) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); !slices.Equal(storedNames(t, env, "r1")["release_test_failure"], []string{"archived_qits-a"}); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first round corrected nothing")
		}
	}
	right := func() {
		t.Helper()
		wantNames(t, env, "r1", "archived_qits-a")
		wantNames(t, env, "r2", "qits-a")
		wantNames(t, env, "other", "qits-a")
		wantNames(t, env, "gone", "qits-gone")
	}
	right()
	// An older replica writes the old name into one row, and one without a name.
	for _, set := range []string{`update branch_delivery set repo_name = 'qits-a' where repo_id = 'r1'`,
		`update release_request set repo_name = null where repo_id = 'r2'`} {
		if _, err := env.Deps.DB.Exec(ctx, set); err != nil {
			t.Fatal(err)
		}
	}
	compare()
	right()
}

// A request open across a rename goes on, and what it asks the githost from
// then on carries the new name.
func TestAnOpenRequestAcrossARename(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Rename(repo, "qits-new-service")
	if err := hearRename(s, repo, "qits-ci-service", "qits-new-service"); err != nil {
		t.Fatal(err)
	}
	gh.Push(repo, "ticket/qits-1")
	hear(t, s, requests.NamePublishCommit, repo, "ticket/qits-1")
	s.FoldOwed(ctx)
	merges := gh.Merges()
	if got := merges[len(merges)-1].RepoName; got != "qits-new-service" {
		t.Fatalf("the fold after the rename names %s", got)
	}
	got := get(t, s, r.ID)
	if got.State != requests.Folded || got.QualifiedID != r.QualifiedID || text(got.RepoName) != "qits-new-service" {
		t.Fatalf("%+v", got)
	}
	// A branch joins the same request.
	if again := open(t, s, branch(gh, "ticket/qits-2")).Request; again.ID != r.ID {
		t.Fatalf("%s, want %s", again.QualifiedID, r.QualifiedID)
	}
}
