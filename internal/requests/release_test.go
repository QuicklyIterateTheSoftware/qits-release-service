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
	if len(files) != 1 || files["pom.xml"] != strings.Replace(pomOnMain, "0-SNAPSHOT", version, 1) {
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
	if e.ProjectID != "qits" || e.Repository != repo || text(e.RepositoryName) != "qits-ci-service" || e.Branch != "rel/ci-rr-1/fold" ||
		e.Version != version || e.CommitSha != sha || e.ReleaseRequestID != v.ID || e.ReleaseRequestQualifiedID != "ci-rr-1" ||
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
	if e.Repository != repo || e.RepoID != repo || e.ProjectID != "qits" || text(e.RepoName) != "qits-ci-service" || e.Version != got.Release.Version ||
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
		if _, err := c.s.Releases.Commit(ctx, r.RepoID, githost.CommitFiles{Ref: "refs/heads/" + r.FoldBranch, Message: p.Message,
			Files: map[string]string{"pom.xml": strings.Replace(pomOnMain, "0-SNAPSHOT", p.Version, 1)}, Author: release.Author, ProjectID: r.ProjectID, Parent: rel.FoldSha, ExpectedOld: rel.FoldSha}); err != nil {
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
