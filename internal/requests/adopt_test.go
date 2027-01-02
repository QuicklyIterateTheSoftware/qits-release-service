package requests_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// setGate sets the fold's gate of kind to state.
func setGate(t *testing.T, s *requests.Service, id, kind, state string) {
	t.Helper()
	if _, err := s.DB.Exec(ctx, `update release_gate set state = $3 where request_id = $1 and kind = $2`, id, kind, state); err != nil {
		t.Fatal(err)
	}
}

// forge writes, as another principal could, a commit on the fold with the
// release commit's message, parent and stamped pom: everything content
// could compare. (The fake githost names a commit by its content, so it
// is a different commit from the release's only while no release commit
// of that version was written.)
func forge(t *testing.T, s *requests.Service, gh *testkit.Githost, fold, version string) string {
	t.Helper()
	head := gh.Push(repo, "evil")
	c, err := s.Releases.Commit(ctx, repo, githost.CommitFiles{Ref: "refs/heads/evil", ExpectedOld: head, Parent: fold,
		Message: "release(" + version + "): release request ci-rr-1",
		Files:   map[string]string{"pom.xml": strings.Replace(pomOnMain, "0-SNAPSHOT", version, 1)}})
	if err != nil {
		t.Fatal(err)
	}
	return c.SHA
}

// A release a gate refused is never released by a tag that looks like its
// own: the retry stamps a new version and checks every gate again.
func TestGateRefusalIsNotUndoneByAPlantedTag(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	setGate(t, s, v.ID, "approval", "PENDING")
	pass(t, s)
	refused := row(t, s, v.ID)
	if refused.Stage != requests.StageFailed || text(refused.Failure) != requests.FailureGate {
		t.Fatalf("%+v", refused)
	}
	// As a refusal after a stamped attempt leaves it.
	if _, err := s.DB.Exec(ctx, `update release_release set attempts = 1 where request_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	gh.MoveTag(repo, refused.Version, forge(t, s, gh, *v.MergedSha, refused.Version))
	forceDue(t, s, v.ID)
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Failed || got.Version != nil || row(t, s, v.ID).Stage != requests.StageFailed {
		t.Fatalf("released past a refused gate: %s %+v", got.State, got.Release)
	}
	setGate(t, s, v.ID, "approval", "PASSED")
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || *got.Version == refused.Version || *got.ReleasedSha == gh.Tag(repo, refused.Version) {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A tag call whose answer was lost: the tag is out at exactly the commit
// the row stored, and the next pass adopts it at the same version, also
// when main moved since (main takes the tag by a merge).
func TestLostTagAnswerIsAdopted(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	cutting := row(t, s, v.ID)
	if cutting.Stage != requests.StageCutting || cutting.TaggingSha == nil {
		t.Fatalf("%+v", cutting)
	}
	gh.Answer(testkit.WriteTag, 0, nil)
	gh.MoveTag(repo, cutting.Version, *cutting.TaggingSha)
	gh.Push(repo, "main")
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || *got.Version != cutting.Version || *got.ReleasedSha != *cutting.TaggingSha {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
}

// An adopted tag is released only while the gates still pass: an approval
// declined after the tag call holds the release at CUTTING, saying so; it
// is not failed and not stamped again, and goes on at the same version
// once the gate passes.
func TestAdoptionChecksTheGatesAgain(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	cutting := row(t, s, v.ID)
	gh.Answer(testkit.WriteTag, 0, nil)
	gh.MoveTag(repo, cutting.Version, *cutting.TaggingSha)
	setGate(t, s, v.ID, "approval", "FAILED")
	forceDue(t, s, v.ID)
	pass(t, s)
	held := row(t, s, v.ID)
	if got := get(t, s, v.ID); got.State != requests.Ready || held.Stage != requests.StageCutting || held.Version != cutting.Version ||
		!strings.Contains(text(held.Detail), "is out at") || !strings.Contains(text(held.Detail), "approval gate") {
		t.Fatalf("%s %+v", got.State, held)
	}
	setGate(t, s, v.ID, "approval", "PASSED")
	forceDue(t, s, v.ID)
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Finalized || *got.Version != cutting.Version {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A tag of the release's name on any other commit is never adopted: a new
// version is stamped and the other tag stays where it is.
func TestTagOnAnotherCommitStampsANewVersion(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	cutting := row(t, s, v.ID)
	gh.Answer(testkit.WriteTag, 0, nil)
	forged := *v.MergedSha
	gh.MoveTag(repo, cutting.Version, forged)
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || *got.Version == cutting.Version || gh.Tag(repo, cutting.Version) != forged {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A retry after a githost failure checks the gates again: an approval
// declined between the attempts leaves the request FAILED with no tag.
func TestApprovalDeclinedBeforeTheRetry(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteCommit, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	first := row(t, s, v.ID)
	if first.Stage != requests.StageFailed || text(first.Failure) != requests.FailureGithost {
		t.Fatalf("%+v", first)
	}
	gh.Answer(testkit.WriteCommit, 0, nil)
	setGate(t, s, v.ID, "approval", "FAILED")
	forceDue(t, s, v.ID)
	pass(t, s)
	again := row(t, s, v.ID)
	if got := get(t, s, v.ID); got.State != requests.Failed || again.Stage != requests.StageFailed || text(again.Failure) != requests.FailureGate ||
		gh.Tag(repo, again.Version) != "" || got.Version != nil {
		t.Fatalf("%s %+v", got.State, again)
	}
}

// A CUTTING release whose githost does not list the tags waits.
func TestCuttingWaitsForTheTagList(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	gh.Answer(testkit.ReadTags, http.StatusServiceUnavailable, map[string]string{})
	forceDue(t, s, v.ID)
	pass(t, s)
	if got := row(t, s, v.ID); got.Stage != requests.StageCutting || !strings.Contains(text(got.Detail), "did not answer whether the tag") {
		t.Fatalf("%+v", got)
	}
}

// A fold whose tree the githost does not serve at the stamp fails the
// attempt as the githost's, retryable.
func TestStampWithoutTheTreeIsTheGithosts(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	if err := s.PlanRelease(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	gh.Answer(testkit.ReadTree, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	got := get(t, s, v.ID)
	if rel := row(t, s, v.ID); got.State != requests.Failed || !got.Retryable || text(rel.Failure) != requests.FailureGithost {
		t.Fatalf("%s %+v", got.State, rel)
	}
}

// A fold whose manifests read differently at the stamp than at the plan
// is refused for good.
func TestManifestsThatChangedSincePlanning(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	if err := s.PlanRelease(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	gh.SetFile(repo, "package.json", `{"name":"a","version":"0.0.0"}`)
	pass(t, s)
	got := get(t, s, v.ID)
	if rel := row(t, s, v.ID); got.State != requests.Failed || got.Retryable || text(rel.Failure) != requests.FailureRefused ||
		!strings.Contains(text(rel.Detail), "read differently") {
		t.Fatalf("%s %+v", got.State, rel)
	}
}

// A fold with no manifest still receives a release commit containing
// docs/release-notes/<version>/ before tagging (qits-6230).
func TestAFoldWithNoManifestCommitsReleaseNotes(t *testing.T) {
	_, s, gh := setup(t)
	s.Releases = githost.New(gh.URL, testkit.Tokens("service-bearer"))
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.ReleasedSha == nil || got.Version == nil {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	sha := *got.ReleasedSha
	if sha == *v.MergedSha || gh.Tag(repo, *got.Version) != sha || !slices.Equal(gh.Parents(repo, sha), []string{*v.MergedSha}) {
		t.Fatalf("sha=%s fold=%s tag=%s parents=%v", sha, *v.MergedSha, gh.Tag(repo, *got.Version), gh.Parents(repo, sha))
	}
	prefix := release.ReleaseNotesPrefix(*got.Version)
	files := gh.Committed(sha)
	if files[prefix+"CHANGELOG.md"] == "" || files[prefix+"meta.json"] == "" {
		t.Fatalf("expected release notes files under %s, got %v", prefix, sortedMapKeys(files))
	}
}
