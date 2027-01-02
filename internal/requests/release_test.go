package requests_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const pomOnMain = "<project>\n  <groupId>eu.wohlben.qits</groupId>\n  <artifactId>a</artifactId>\n  <version>0-SNAPSHOT</version>\n</project>\n"

// releasing runs the service with the release on, its githost the fake's,
// and a pom on main.
func releasing(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost) {
	t.Helper()
	env, s, gh := setup(t)
	gh.SetFile(repo, "pom.xml", pomOnMain)
	s.Releases = githost.New(gh.URL, testkit.Tokens("service-bearer"))
	return env, s, gh
}

// toReady opens a request on a branch and passes every gate of its fold.
func toReady(t *testing.T, s *requests.Service, gh *testkit.Githost) requests.View {
	t.Helper()
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictGreen, "")
	return evaluate(t, s, v)
}

func get(t *testing.T, s *requests.Service, id string) requests.View {
	t.Helper()
	v, err := s.Get(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func planIn(t *testing.T, v requests.View) release.Plan {
	t.Helper()
	if v.Release == nil {
		t.Fatalf("no release on %s (%s %s)", v.QualifiedID, v.State, text(v.Detail))
	}
	var p release.Plan
	if err := json.Unmarshal(v.Release.Plan, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func pass(t *testing.T, s *requests.Service) {
	t.Helper()
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
}

// A READY request's release goes on at once: the release commit
// holds only the stamped manifests, on the fold; the tag points at it; the
// request is RELEASED and SCMRelease goes out with Java's fields. With
// nothing to publish and no deployment, main takes the tag and the request
// is FINALIZED; its refs then go.
func TestRealReleaseTagsMergesAndFinalizes(t *testing.T) {
	env, s, gh := releasing(t)
	v := toReady(t, s, gh)
	fold := *v.MergedSha
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.Version == nil || got.Release.Stage != requests.StageFinalized {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	version := *got.Version
	sha := gh.Tag(repo, version)
	if sha == "" || text(got.ReleasedSha) != sha || !slices.Equal(gh.Parents(repo, sha), []string{fold}) || got.MergedToMainAt == nil {
		t.Fatalf("tag %q, released %q, parents %v", sha, text(got.ReleasedSha), gh.Parents(repo, sha))
	}
	files := gh.Committed(sha)
	prefix := release.ReleaseNotesPrefix(version)
	if files["pom.xml"] != strings.Replace(pomOnMain, "0-SNAPSHOT", version, 1) ||
		!strings.Contains(files[prefix+"CHANGELOG.md"], "# qits-ci-service "+version) ||
		!strings.Contains(files[prefix+"meta.json"], `"schemaVersion": 1`) {
		t.Fatalf("the release commit holds %v", files)
	}
	merges := gh.Merges()
	last := merges[len(merges)-1]
	if last.Target != "refs/heads/main" || !slices.Equal(last.Sources, []string{sha}) || last.Message != "Release "+version+" is deployed; finalizing refs/heads/main" {
		t.Fatalf("%+v", last)
	}
	rel := env.Bus.Of(events.NameRelease)
	if len(rel) != 1 {
		t.Fatalf("SCMRelease %d times", len(rel))
	}
	e := rel[0].Payload.(events.Release)
	if e.ProjectID != "qits" || text(e.RepositoryName) != "qits-ci-service" || e.Branch != "rel/ci-rr-1/fold" ||
		e.Version != version || e.CommitSha != sha || e.ReleaseRequestQualifiedID != "ci-rr-1" ||
		e.Priority != "MEDIUM" || e.DeployHold != nil || e.OccurredAt == "" {
		t.Fatalf("%+v", e)
	}
	var states []string
	for _, ev := range env.Bus.Of(events.NameStateChanged) {
		sc := ev.Payload.(events.StateChanged)
		states = append(states, sc.State)
		if sc.State == requests.Released && text(sc.Version) != version {
			t.Fatalf("RELEASED without its version: %+v", sc)
		}
	}
	if !slices.Contains(states, requests.Released) || states[len(states)-1] != requests.Finalized {
		t.Fatalf("states %v", states)
	}
	if err := s.DeleteEndedRefs(ctx); err != nil || !slices.Contains(gh.Deleted(), repo+"/rel/ci-rr-1/fold") {
		t.Fatalf("%v %v", err, gh.Deleted())
	}
}

// publishing is a publish phase that answers a fixed state.
type publishing struct {
	state, detail string
	published     []publish.Published
}

func (p publishing) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (requests.PublishOutcome, error) {
	return requests.PublishOutcome{State: p.state, Detail: p.detail, Published: p.published}, nil
}

// A release with artifacts waits in its publish phase; once published, a
// tag that declares a deployment waits for its verdict, and a failed
// publish moves the request to FAILED (keeping its version and stopping
// its timer) until publish resumes or a successor supersedes it.
func TestReleasePublishAndDeployGates(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StagePublishing ||
		!strings.Contains(text(got.Release.PublishDetail), "No publish phase runs") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	s.Publish = publishing{state: requests.PhaseFailed, detail: "the jar's version is not the stamp"}
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Failed || got.Version == nil ||
		got.AttemptFinishedAt == nil || got.Timing.ActiveStartedAt != nil || got.ReleaseSeconds == nil ||
		!strings.Contains(text(got.Release.Detail), "the jar's version") {
		t.Fatalf("%s ver=%v fin=%v live=%v secs=%v %+v", got.State, got.Version, got.AttemptFinishedAt, got.Timing.ActiveStartedAt, got.ReleaseSeconds, got.Release)
	}
	s.Publish = publishing{state: requests.PhaseBlocked, detail: "docker qits/x: an image is built by the platform's build lease"}
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Released || got.Release.Stage != requests.StagePublishing || text(got.Release.PublishState) != requests.PhaseBlocked ||
		!strings.Contains(text(got.Release.Detail), "The publish phase is blocked: docker qits/x") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	s.Publish = publishing{state: requests.PhasePassed, detail: "published", published: []publish.Published{
		{ID: "a1", Type: "maven", Name: "eu.wohlben.qits:a", Version: got.Release.Version, Outcome: publish.OutcomePublished},
		{ID: "a2", Type: "go", Name: "qits-x", Version: "v0.1", Outcome: publish.OutcomeUnchanged, Since: "v0.0"}}}
	s.ImagePublished = func(_ context.Context, name, _ string) { t.Errorf("%s is no image", name) }
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Released || got.Release.Stage != requests.StageDeploying || text(got.Release.DeployState) != requests.PhasePending {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	// One SoftwareRelease per artifact published, with Java's fields; the
	// unchanged one is not announced.
	sw := env.Bus.Of(events.NameSoftwareRelease)
	if len(sw) != 1 {
		t.Fatalf("SoftwareRelease %d times", len(sw))
	}
	e := sw[0].Payload.(events.SoftwareRelease)
	if e.RepoID != repo || e.ProjectID != "qits" || text(e.RepoName) != "qits-ci-service" || e.Version != got.Release.Version ||
		e.PackageType != "maven" || e.PackageName != "eu.wohlben.qits:a" || e.Section != "artifacts" || e.Priority != "MEDIUM" ||
		e.ReleaseRequestQualifiedID != "ci-rr-1" || e.DeployHold != nil || e.RunID != "" {
		t.Fatalf("%+v", e)
	}
	pass(t, s)
	if got = get(t, s, v.ID); got.Release.Stage != requests.StageDeploying {
		t.Fatalf("%+v", got.Release)
	}
}

// forceDue makes the request's release due now.
func forceDue(t *testing.T, s *requests.Service, id string) {
	t.Helper()
	if _, err := s.DB.Exec(ctx, `update release_release set due_at = now() - interval '1 second' where request_id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// The check and the tag share one transaction: a release is refused when
// main moved since the fold, the verdict is no longer GREEN, or a gate is
// not PASSED on the fold; each leaves the request FAILED, retryable.
func TestReleaseRefusedWhenNoLongerBound(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View){
		"main moved": func(_ *testing.T, _ *requests.Service, gh *testkit.Githost, _ requests.View) { gh.Push(repo, "main") },
		"verdict": func(t *testing.T, s *requests.Service, _ *testkit.Githost, v requests.View) {
			verdict(t, s, v, requests.VerdictRed, "STEP_FAILED")
		},
		"approval gate": func(t *testing.T, s *requests.Service, _ *testkit.Githost, v requests.View) {
			if _, err := s.DB.Exec(ctx, `update release_gate set state = 'PENDING' where request_id = $1 and kind = 'approval'`, v.ID); err != nil {
				t.Fatal(err)
			}
		},
		"gate not read": func(t *testing.T, s *requests.Service, _ *testkit.Githost, v requests.View) {
			if _, err := s.DB.Exec(ctx, `delete from release_gate where request_id = $1 and kind = 'ci'`, v.ID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, gh := releasing(t)
			s.Releaser = &releaser{}
			v := toReady(t, s, gh)
			spoil(t, s, gh, v)
			pass(t, s)
			got := get(t, s, v.ID)
			if got.State != requests.Failed || !got.Retryable || got.Release.Stage != requests.StageFailed || gh.Tag(repo, got.Release.Version) != "" {
				t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
			}
		})
	}
}

// One release at a time per repository: a READY request waits while
// another of the repository is RELEASED and not finalized.
func TestOneReleaseAtATime(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		values ('other', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
		t.Fatal(err)
	}
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Ready || text(got.Release.Detail) != "Waiting for ci-rr-99 (2026.1.1) to finalize" || got.Release.Stage != requests.StagePlanned {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A taken tag stamps a new version, three times at most; then the request
// is FAILED, retryable, and a later pass releases it.
func TestTakenTagIsStampedAgain(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusConflict, map[string]string{"error": "tag-exists"})
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Failed || !got.Retryable || got.Release.Attempts != 3 || !strings.Contains(text(got.Detail), "every one of 3 stamped versions") {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	gh.Answer(testkit.WriteTag, 0, nil)
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Finalized || got.Release.Attempts != 4 {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
}

// A fold whose manifests cannot be stamped is refused for good.
func TestUnstampableFoldIsRefused(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, "pom.xml", "<project><version>1</version></project>")
	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.State != requests.Failed || got.Retryable || !strings.Contains(text(got.Detail), "could not be stamped") || got.Release.Stage != requests.StageFailed {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	pass(t, s)
	if got = get(t, s, v.ID); got.Release.Attempts != 0 {
		t.Fatalf("a refused release was tried again: %+v", got.Release)
	}
}

// The release commit is proven, not reported: a commit the githost wrote
// onto another parent, one the fold branch does not stand at, one that
// changes other paths, and a fold branch someone else moved each refuse
// the release.
func TestReleaseCommitIsProven(t *testing.T) {
	const other = "9999999999999999999999999999999999999999"
	for name, c := range map[string]struct {
		spoil func(gh *testkit.Githost, v requests.View)
		says  string
	}{
		"another parent": {func(gh *testkit.Githost, _ requests.View) {
			gh.Answer(testkit.WriteCommit, http.StatusOK, map[string]string{"sha": other, "parent": other, "outcome": "committed"})
		}, "not the fold"},
		"not on the branch": {func(gh *testkit.Githost, v requests.View) {
			gh.Answer(testkit.WriteCommit, http.StatusOK, map[string]string{"sha": other, "parent": *v.MergedSha, "outcome": "committed"})
		}, "does not stand at the release commit"},
		"moved by someone": {func(gh *testkit.Githost, _ requests.View) { gh.Push(repo, "rel/ci-rr-1/fold") }, "moved past the gated fold"},
		"other paths": {func(gh *testkit.Githost, _ requests.View) {
			gh.Answer(testkit.ReadChanges, http.StatusOK, map[string]any{"files": []map[string]string{{"path": "evil.sh"}}})
		}, "changes [evil.sh]"},
		"githost down": {func(gh *testkit.Githost, _ requests.View) {
			gh.Answer(testkit.WriteCommit, http.StatusServiceUnavailable, map[string]string{})
		}, "did not write the release commit"},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, gh := releasing(t)
			s.Releaser = &releaser{}
			v := toReady(t, s, gh)
			c.spoil(gh, v)
			pass(t, s)
			got := get(t, s, v.ID)
			if got.State != requests.Failed || !strings.Contains(text(got.Detail), c.says) || gh.Tag(repo, got.Release.Version) != "" {
				t.Fatalf("%s %s", got.State, text(got.Detail))
			}
		})
	}
}

// A tag call that did not answer leaves the release CUTTING with its
// commit stored (the tag may be out); the next pass finds no tag, finds
// its own release commit on the fold branch, and cuts the tag at it.
func TestRetryWritesOverItsOwnCommit(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	first := gh.Head(repo, "rel/ci-rr-1/fold")
	if got := get(t, s, v.ID); got.State != requests.Ready || first == *v.MergedSha || got.Release.Stage != requests.StageCutting ||
		!strings.Contains(text(got.Release.Detail), "did not answer the tag") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	gh.Answer(testkit.WriteTag, 0, nil)
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || *got.ReleasedSha != first || !slices.Equal(gh.Parents(repo, *got.ReleasedSha), []string{*v.MergedSha}) {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
}

// A githost that does not say where main stands makes the release wait.
func TestReleaseWaitsForTheGithost(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Answer(testkit.ReadBranch, http.StatusServiceUnavailable, map[string]string{})
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Ready || !strings.Contains(text(got.Release.Detail), "did not answer where main stands") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	gh.Answer(testkit.ReadBranch, 0, nil)
	gh.Answer(testkit.ReadTree, http.StatusServiceUnavailable, map[string]string{})
	if _, err := s.DB.Exec(ctx, `delete from release_release where request_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	pass(t, s)
	if got = get(t, s, v.ID); got.Release != nil {
		t.Fatalf("planned without the fold's tree: %+v", got.Release)
	}
}

// committer is a release commit step that answers state; on PASSED with
// write set it first writes the release's commit at the githost, as the
// step's push does.
type committer struct {
	s           *requests.Service
	state, says string
	write       bool
	err         error
	asked       int
}

func (c *committer) CommitRelease(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (requests.CommitOutcome, error) {
	c.asked++
	if c.err != nil {
		return requests.CommitOutcome{}, c.err
	}
	if c.write {
		var p release.Plan
		if err := json.Unmarshal(rel.Plan, &p); err != nil {
			return requests.CommitOutcome{}, err
		}
		files := map[string]string{"pom.xml": strings.Replace(pomOnMain, "0-SNAPSHOT", p.Version, 1)}
		if len(rel.GeneratedFiles) > 0 {
			var gen map[string]string
			if err := json.Unmarshal(rel.GeneratedFiles, &gen); err != nil {
				return requests.CommitOutcome{}, err
			}
			for k, v := range gen {
				files[k] = v
			}
		}
		if _, err := c.s.Releases.Commit(ctx, r.RepoID, githost.CommitFiles{Ref: "refs/heads/" + r.FoldBranch, Message: p.Message,
			Files: files, Author: release.Author, ProjectID: r.ProjectID, Parent: rel.FoldSha, ExpectedOld: rel.FoldSha}); err != nil {
			return requests.CommitOutcome{}, err
		}
		c.write = false
	}
	return requests.CommitOutcome{State: c.state, Detail: c.says}, nil
}

// On the pipeline runner the release commit is a step's (qits-3545): the
// release waits at CUTTING while it runs, then takes the commit the step
// pushed once it is this release's own, and tags it.
func TestTheReleaseCommitStepMakesTheCommit(t *testing.T) {
	_, s, gh := releasing(t)
	c := &committer{s: s, state: requests.PhasePending, says: "The release commit step is queued."}
	s.Committer = c
	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.State != requests.Ready || got.Release.Stage != requests.StageCutting || text(got.Release.Detail) != "The release commit step is queued." ||
		gh.Head(repo, "rel/ci-rr-1/fold") != *v.MergedSha || c.asked == 0 {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	c.state, c.write = requests.PhasePassed, true
	forceDue(t, s, v.ID)
	pass(t, s)
	got = get(t, s, v.ID)
	head := gh.Head(repo, "rel/ci-rr-1/fold")
	if got.State != requests.Finalized || text(got.ReleasedSha) != head || !slices.Equal(gh.Parents(repo, head), []string{*v.MergedSha}) {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
}

// A step that failed, passed without moving the branch, or could not be
// asked for fails the attempt with the reason; no tag is cut.
func TestAFailedReleaseCommitStep(t *testing.T) {
	for name, c := range map[string]struct {
		committer *committer
		says      string
	}{
		"failed":        {&committer{state: requests.PhaseFailed, says: "checkout/release commit failed: refused"}, "--phase PUBLISH): checkout/release commit failed"},
		"did not push":  {&committer{state: requests.PhasePassed}, "not at this release's commit"},
		"not asked for": {&committer{err: context.DeadlineExceeded}, "could not be asked for"},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, gh := releasing(t)
			c.committer.s = s
			s.Committer = c.committer
			v := toReady(t, s, gh)
			got := get(t, s, v.ID)
			if got.State != requests.Failed || !strings.Contains(text(got.Detail), c.says) || gh.Tag(repo, got.Release.Version) != "" {
				t.Fatalf("%s %s", got.State, text(got.Detail))
			}
		})
	}
}

type countingPublish struct {
	state, detail string
	calls         int
}

func (p *countingPublish) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (requests.PublishOutcome, error) {
	p.calls++
	return requests.PublishOutcome{State: p.state, Detail: p.detail}, nil
}

// A release.yml that declares contracts and no artifact has packages to
// publish, one that declares neither has none (qits-4840).
func TestContractsAloneAreAskedToPublish(t *testing.T) {
	for yml, want := range map[string]bool{
		"archetype: cli\ncontracts:\n  application: qits-x\n  pacts:\n    qits-y: { packages: [maven] }\n": true,
		"archetype: cli\n": false,
	} {
		_, s, gh := releasing(t)
		gh.SetFile(repo, ".config/qits/release.yml", yml)
		p := &countingPublish{state: requests.PhasePassed, detail: "Published."}
		s.Committer, s.Publish = &committer{s: s, state: requests.PhasePassed, write: true}, p
		v := toReady(t, s, gh)
		pass(t, s)
		got := get(t, s, v.ID)
		if got.Release == nil || got.Version == nil {
			t.Fatalf("not released: %+v", got)
		}
		if (p.calls > 0) != want {
			t.Errorf("publish asked %d times for %q", p.calls, yml)
		}
	}
}

// Active release-commit and publish work must not sit behind the 30s
// releaseRetry due_at backoff: drive stops cleanly after one ask without
// setting due_at, and the next ReleasePass advances immediately when the
// underlying step/image completes (no forceDue required), while error/blocked
// states still retain due_at backoff.
func TestActivePublishAndCommitHaveNoRetryWait(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	c := &committer{s: s, state: requests.PhasePending, says: "The release commit step is queued."}
	p := &countingPublish{state: requests.PhasePending, detail: "image building"}
	s.Committer, s.Publish = c, p
	v := toReady(t, s, gh)

	var due *time.Time
	if err := s.DB.QueryRow(ctx, `select due_at from release_release where request_id = $1`, v.ID).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != nil {
		t.Fatalf("StageCutting pending set due_at = %v, want nil", *due)
	}
	if c.asked != 1 {
		t.Fatalf("CommitRelease called %d times on first pass, want 1", c.asked)
	}

	// Commit step finishes: next ReleasePass tags and enters PUBLISHING immediately (no forceDue).
	c.state, c.write = requests.PhasePassed, true
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StagePublishing {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	if p.calls != 1 {
		t.Fatalf("Publish called %d times on TAGGED->PUBLISHING pass, want 1", p.calls)
	}
	if err := s.DB.QueryRow(ctx, `select due_at from release_release where request_id = $1`, v.ID).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != nil {
		t.Fatalf("StagePublishing PhasePending set due_at = %v, want nil", *due)
	}

	// Blocked publish still sets due_at backoff.
	p.state, p.detail = requests.PhaseBlocked, "blocked"
	pass(t, s)
	if err := s.DB.QueryRow(ctx, `select due_at from release_release where request_id = $1`, v.ID).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due == nil {
		t.Fatal("PhaseBlocked cleared due_at, want retry backoff")
	}

	// Resuming to PhasePending clears due_at, and passing then finalizes without forceDue.
	forceDue(t, s, v.ID)
	p.state, p.detail = requests.PhasePending, "image building again"
	pass(t, s)
	if err := s.DB.QueryRow(ctx, `select due_at from release_release where request_id = $1`, v.ID).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != nil {
		t.Fatalf("resumed PhasePending kept due_at = %v, want nil", *due)
	}
	p.state, p.detail = requests.PhasePassed, "published"
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("after PhasePassed without forceDue: %s %+v", got.State, got.Release)
	}
}

// qits-5794 Path A (qdegs-rr-183): a READY request waiting behind a prior
// release becomes CONFLICTED when a branch joins, its planned release fails
// the READY gate check, then the conflicting branch moves away and the request
// refolds to the same commit and returns to READY. Once the prior release
// finalizes, it releases automatically without stamping the failed version
// twice.
func TestReadyRecoversAfterConflictedSameFold(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	fold := *v.MergedSha
	if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
		t.Fatal(err)
	}
	pass(t, s)
	held := get(t, s, v.ID)
	if held.State != requests.Ready || held.Release == nil || held.Release.Stage != requests.StagePlanned ||
		!strings.Contains(text(held.Detail), "Waiting for ci-rr-99") {
		t.Fatalf("expected held PLANNED release: %s %q %+v", held.State, text(held.Detail), held.Release)
	}
	failedVersion := held.Release.Version

	// A conflicting branch joins -> CONFLICTED keeping merged_sha = fold.
	bad := branch(gh, "ticket/qits-conflict")
	gh.Conflict(repo, bad, true)
	if _, err := s.Join(ctx, repo, v.ID, bad, "", system); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if conf := get(t, s, v.ID); conf.State != requests.Conflicted || text(conf.MergedSha) != fold {
		t.Fatalf("expected CONFLICTED at same fold %s: %s %q", fold, conf.State, text(conf.MergedSha))
	}

	// ReleasePass runs while CONFLICTED -> release_release becomes FAILED (GATE).
	forceDue(t, s, v.ID)
	pass(t, s)
	conf := get(t, s, v.ID)
	if conf.State != requests.Conflicted || conf.Retryable || conf.Release == nil || conf.Release.Stage != requests.StageFailed {
		t.Fatalf("expected CONFLICTED with FAILED release: %s retryable=%v %+v", conf.State, conf.Retryable, conf.Release)
	}

	// Conflicting branch moves away -> refolds to the exact same fold -> READY.
	if _, err := s.Move(ctx, repo, v.ID, bad, "unblock", system); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	back := evaluate(t, s, v)
	if back.State != requests.Ready || text(back.MergedSha) != fold || back.Retryable {
		t.Fatalf("expected READY at same fold %s: %s %q retryable=%v", fold, back.State, text(back.MergedSha), back.Retryable)
	}

	// While prior is still in flight, ReleasePass (without forceDue!) moves
	// the FAILED row back to PLANNED and restores the hold detail.
	pass(t, s)
	reheld := get(t, s, v.ID)
	if reheld.State != requests.Ready || reheld.Release.Stage != requests.StagePlanned ||
		!strings.Contains(text(reheld.Detail), "Waiting for ci-rr-99") {
		t.Fatalf("expected re-held PLANNED release: %s %q %+v", reheld.State, text(reheld.Detail), reheld.Release)
	}

	// Prior finalizes -> next pass releases automatically at a fresh version.
	if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
		t.Fatal(err)
	}
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.Version == nil || *got.Version == failedVersion {
		t.Fatalf("expected FINALIZED at fresh version (not %s): %s ver=%v %+v", failedVersion, got.State, got.Version, got.Release)
	}
	if all := tags(t, s); len(all) != 1 || all[*got.Version] != text(got.ReleasedSha) {
		t.Fatalf("expected single tag for %s: %v", *got.Version, all)
	}
}

// qits-5794 Path B (qdegs-rr-184): a READY request whose fold already contains
// the prior release's commit sees main move when the prior release finalizes,
// fails its release check ("main moved since the fold took it"), refolds to
// the exact same commit, returns to READY (clearing stale retryable), and
// releases automatically without stamping the failed version twice.
func TestReadyRecoversAfterMainMovedSameFold(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SkipContained(true)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	s.Releaser = &releaser{}

	// First request releases and waits for deployment (holding an implicit tag).
	rr1 := toReady(t, s, gh)
	pass(t, s)
	rr1 = get(t, s, rr1.ID)
	if rr1.State != requests.Released || rr1.Release.Stage != requests.StageDeploying {
		t.Fatalf("expected rr1 RELEASED/DEPLOYING: %s %+v", rr1.State, rr1.Release)
	}
	v1 := *rr1.Version

	// Second request opens while rr1 is RELEASED; its fold takes rr1's tag.
	rr2 := open(t, s, branch(gh, "ticket/qits-2")).Request
	fold2 := *rr2.MergedSha
	verdict(t, s, rr2, requests.VerdictGreen, "")
	rr2 = evaluate(t, s, rr2)
	pass(t, s)
	rr2 = get(t, s, rr2.ID)
	if rr2.State != requests.Ready || rr2.Release == nil || rr2.Release.Stage != requests.StagePlanned {
		t.Fatalf("expected rr2 READY/PLANNED waiting behind rr1: %s %+v", rr2.State, rr2.Release)
	}
	failedV2 := rr2.Release.Version

	// rr1 finalizes and moves main to rr1's release commit (which fold2 already contains).
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": v1})
	if got1 := get(t, s, rr1.ID); got1.State != requests.Finalized {
		t.Fatalf("expected rr1 FINALIZED: %s", got1.State)
	}

	// Before rr2 refolds, ReleasePass fails rr2 on main moving -> FAILED (retryable=true).
	forceDue(t, s, rr2.ID)
	pass(t, s)
	failed2 := get(t, s, rr2.ID)
	if failed2.State != requests.Failed || !failed2.Retryable || failed2.Release.Stage != requests.StageFailed ||
		!strings.Contains(text(failed2.Detail), "main moved since the fold took it") {
		t.Fatalf("expected rr2 FAILED/retryable on main moved: %s retryable=%v %q %+v", failed2.State, failed2.Retryable, text(failed2.Detail), failed2.Release)
	}

	// SCMBranchMoved owes a fold on rr2; rr2 refolds to the exact same commit
	// and stale retryable is cleared on FOLDED.
	if err := s.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fold(ctx, rr2.ID); err != nil {
		t.Fatal(err)
	}
	folded2 := get(t, s, rr2.ID)
	if folded2.State != requests.Folded || text(folded2.MergedSha) != fold2 || folded2.Retryable {
		t.Fatalf("expected rr2 FOLDED at same commit %s with retryable=false: %s %q retryable=%v", fold2, folded2.State, text(folded2.MergedSha), folded2.Retryable)
	}

	// Evaluate moves rr2 back to READY and clears due_at; ReleasePass releases
	// immediately (no forceDue!) without double-stamping failedV2.
	ready2 := evaluate(t, s, rr2)
	if ready2.State != requests.Ready || ready2.Retryable {
		t.Fatalf("expected rr2 READY with retryable=false: %s retryable=%v", ready2.State, ready2.Retryable)
	}
	pass(t, s)
	rel2 := get(t, s, rr2.ID)
	if rel2.State != requests.Released || rel2.Version == nil || *rel2.Version == failedV2 || *rel2.Version == v1 {
		t.Fatalf("expected rr2 RELEASED at fresh version (not %s): %s ver=%v %+v", failedV2, rel2.State, rel2.Version, rel2.Release)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": *rel2.Version})
	if fin2 := get(t, s, rr2.ID); fin2.State != requests.Finalized {
		t.Fatalf("expected rr2 FINALIZED: %s", fin2.State)
	}
	all := tags(t, s)
	if len(all) != 2 || all[v1] == "" || all[*rel2.Version] == "" || (failedV2 != v1 && all[failedV2] != "") {
		t.Fatalf("expected tags for %s and %s only (failed %s): %v", v1, *rel2.Version, failedV2, all)
	}
}

// qits-5794 AC 2: a green fold returning to READY after another transient
// non-READY detour (an unresolved review thread, an upstream-in-flight gate,
// or a pre-tag SUPERSEDED fold detour) releases once automatically without
// double-stamping.
func TestReadyRecoversAfterTransientDetoursSameFold(t *testing.T) {
	t.Run("unresolved review thread", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		fold := *v.MergedSha
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		failedVersion := get(t, s, v.ID).Release.Version

		// Opening a thread moves the READY request back to FOLDED; ReleasePass fails the release row.
		th, err := s.StartThread(ctx, repo, v.ID, "please check this", nil, alice)
		if err != nil {
			t.Fatal(err)
		}
		if cur := get(t, s, v.ID); cur.State != requests.Folded {
			t.Fatalf("expected FOLDED with open thread: %s", cur.State)
		}
		forceDue(t, s, v.ID)
		pass(t, s)
		if cur := get(t, s, v.ID); cur.Release.Stage != requests.StageFailed {
			t.Fatalf("expected FAILED release row: %+v", cur.Release)
		}

		// Prior finishes; resolving the thread returns the request to READY at the same fold.
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
			t.Fatal(err)
		}
		yes := true
		if _, err := s.SetResolved(ctx, repo, v.ID, th.ID, &yes, alice); err != nil {
			t.Fatal(err)
		}
		if cur := get(t, s, v.ID); cur.State != requests.Ready || text(cur.MergedSha) != fold {
			t.Fatalf("expected READY at %s: %s %q", fold, cur.State, text(cur.MergedSha))
		}
		// No forceDue needed: ClearRetryableReleaseDueAt cleared due_at on return to READY.
		pass(t, s)
		got := get(t, s, v.ID)
		if got.State != requests.Finalized || got.Version == nil || *got.Version == failedVersion {
			t.Fatalf("expected FINALIZED at fresh version (not %s): %s ver=%v %+v", failedVersion, got.State, got.Version, got.Release)
		}
		if all := tags(t, s); len(all) != 1 || all[*got.Version] != text(got.ReleasedSha) {
			t.Fatalf("tags %v", all)
		}
	})

	t.Run("upstream gate", func(t *testing.T) {
		env, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		fold := *v.MergedSha
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		failedVersion := get(t, s, v.ID).Release.Version

		// An upstream repository opens an in-flight request while v's build verdict
		// resets to WAITING (e.g. a QA rerun) -> Evaluate moves v to FOLDED on upstream gate.
		env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"})
		gh.Push("r2", "ticket/qits-up")
		up, err := s.Open(ctx, "r2", "ticket/qits-up", "", system)
		if err != nil {
			t.Fatal(err)
		}
		verdict(t, s, up.Request, requests.VerdictRunning, "")
		s.Downstream = layered{"r2": {{"qits-ci-service"}}, repo: {}}
		verdict(t, s, v, requests.VerdictWaiting, "")
		if cur := evaluate(t, s, v); cur.State != requests.Folded {
			t.Fatalf("expected FOLDED on upstream gate: %s", cur.State)
		}
		forceDue(t, s, v.ID)
		pass(t, s)
		if cur := get(t, s, v.ID); cur.Release.Stage != requests.StageFailed {
			t.Fatalf("expected FAILED release row: %+v", cur.Release)
		}

		// Prior finishes; overriding the upstream gate and passing the build returns v to READY at the same fold.
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Override(ctx, repo, v.ID, up.Request.ID, nil, alice); err != nil {
			t.Fatal(err)
		}
		verdict(t, s, v, requests.VerdictGreen, "")
		if cur := evaluate(t, s, v); cur.State != requests.Ready || text(cur.MergedSha) != fold {
			t.Fatalf("expected READY at %s: %s %q", fold, cur.State, text(cur.MergedSha))
		}
		pass(t, s)
		got := get(t, s, v.ID)
		if got.State != requests.Finalized || got.Version == nil || *got.Version == failedVersion {
			t.Fatalf("expected FINALIZED at fresh version (not %s): %s ver=%v %+v", failedVersion, got.State, got.Version, got.Release)
		}
		if all := tags(t, s); len(all) != 1 || all[*got.Version] != text(got.ReleasedSha) {
			t.Fatalf("tags %v", all)
		}
	})

	t.Run("pre-tag superseded fold detour", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		f1 := *v.MergedSha
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		v1 := get(t, s, v.ID).Release.Version

		// Another branch joins cleanly and folds to F2; ReleasePass marks rel(F1) SUPERSEDED (pre-tag).
		extra := branch(gh, "ticket/qits-extra")
		if _, err := s.Join(ctx, repo, v.ID, extra, "", system); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Fold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		if cur := get(t, s, v.ID); text(cur.MergedSha) == f1 {
			t.Fatalf("expected a new fold F2, still at %s", f1)
		}
		forceDue(t, s, v.ID)
		pass(t, s)
		var stage string
		if err := s.DB.QueryRow(ctx, `select stage from release_release where request_id = $1 and fold_sha = $2`, v.ID, f1).Scan(&stage); err != nil {
			t.Fatal(err)
		}
		if stage != requests.StageSuperseded {
			t.Fatalf("expected pre-tag SUPERSEDED for %s, got %s", f1, stage)
		}

		// The extra branch moves away -> refolds back to F1 -> READY; prior finishes.
		if _, err := s.Move(ctx, repo, v.ID, extra, "defer", system); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Fold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
			t.Fatal(err)
		}
		back := evaluate(t, s, v)
		if back.State != requests.Ready || text(back.MergedSha) != f1 {
			t.Fatalf("expected READY at %s: %s %q", f1, back.State, text(back.MergedSha))
		}
		// No forceDue needed: ClearRetryableReleaseDueAt cleared due_at on return to READY.
		pass(t, s)
		got := get(t, s, v.ID)
		if got.State != requests.Finalized || got.Version == nil || *got.Version == v1 {
			t.Fatalf("expected FINALIZED at fresh version (not %s): %s ver=%v %+v", v1, got.State, got.Version, got.Release)
		}
		if all := tags(t, s); len(all) != 1 || all[*got.Version] != text(got.ReleasedSha) {
			t.Fatalf("tags %v", all)
		}
	})
}

// qits-5794 AC 3: an adopted tag held back by an in-flight sibling reflects
// why in release_request.detail on a READY request (and Evaluate preserves it)
// until the holder finishes and the request releases.
func TestAdoptedTagHeldBackSurfacesDetailOnReady(t *testing.T) {
	_, s, gh := releasing(t)
	s.Releaser = &releaser{}
	s.Committer = &committer{s: s, state: requests.PhasePassed, write: true}
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	v := toReady(t, s, gh)
	pass(t, s)
	cutting := get(t, s, v.ID)
	commit := gh.Head(repo, "rel/ci-rr-1/fold")
	// Lost tag landed on the githost, while a prior sibling is now in flight.
	gh.Answer(testkit.WriteTag, 0, nil)
	gh.MoveTag(repo, cutting.Release.Version, commit)
	if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
		values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
		t.Fatal(err)
	}
	forceDue(t, s, v.ID)
	pass(t, s)
	held := get(t, s, v.ID)
	if held.State != requests.Ready || !strings.Contains(text(held.Detail), "The tag "+cutting.Release.Version+" of this release is out") ||
		!strings.Contains(text(held.Detail), "Waiting for ci-rr-99") {
		t.Fatalf("expected adopted-tag hold detail on READY: %s %q", held.State, text(held.Detail))
	}
	// Re-evaluating preserves the detail instead of wiping it to nil.
	if re := evaluate(t, s, v); re.State != requests.Ready || text(re.Detail) != text(held.Detail) {
		t.Fatalf("Evaluate clobbered detail: %q vs %q", text(re.Detail), text(held.Detail))
	}
	// Once prior finalizes, the tag is adopted and the request finalizes.
	if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
		t.Fatal(err)
	}
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || text(got.Version) != cutting.Release.Version || text(got.ReleasedSha) != commit {
		t.Fatalf("expected FINALIZED adopting %s at %s: %s ver=%v sha=%v", cutting.Release.Version, commit, got.State, got.Version, got.ReleasedSha)
	}
}

// The nodes' image builders are told of an image once it is published (qits-5760).
func TestAPublishedImageIsSaid(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x }\n")
	v := toReady(t, s, gh)
	version := get(t, s, v.ID).Release.Version
	said := []string{}
	s.ImagePublished = func(_ context.Context, name, version string) { said = append(said, name+":"+version) }
	s.Publish = publishing{state: requests.PhasePassed, detail: "published", published: []publish.Published{
		{ID: "a1", Type: "docker", Name: "qits/x", Version: version, Outcome: publish.OutcomePublished}}}
	forceDue(t, s, v.ID)
	pass(t, s)
	pass(t, s)
	if len(said) != 1 || said[0] != "qits/x:"+version {
		t.Errorf("said was %q", said)
	}
}
