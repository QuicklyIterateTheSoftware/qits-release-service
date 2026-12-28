package requests_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

var sysCaller = requests.Caller{Principal: "t", Roles: []string{"qits:system"}}

func conflict(t *testing.T, err error, says string) {
	t.Helper()
	var p *requests.Problem
	if !errors.As(err, &p) || p.Status != 409 || !strings.Contains(p.Message, says) {
		t.Fatalf("%v", err)
	}
}

// The DEPLOY rerun re-arms a failed verdict under the request's release
// lock; one that is pending is left; a request that has not released or
// is past RELEASED is a 409.
func TestTheDeployRerun(t *testing.T) {
	_, s, gh := releasing(t)
	_, err := s.RerunDeploy(ctx, repo, "missing", sysCaller)
	if err == nil {
		t.Fatal("a missing request was rerun")
	}
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	_, err = s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "has not released")
	_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "has not released")
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)
	version := *get(t, s, v.ID).Version
	if got, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller); err != nil || text(got.Release.DeployState) != requests.PhasePending {
		t.Fatalf("%+v %v", got.Release, err)
	}
	_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "past its publish phase")
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED"})
	if failed := get(t, s, v.ID); failed.State != requests.Failed || !failed.Retryable || failed.AttemptFinishedAt == nil {
		t.Fatalf("deploy failed state: %s retryable=%v fin=%v", failed.State, failed.Retryable, failed.AttemptFinishedAt)
	}
	got, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	if err != nil || got.State != requests.Released || text(got.Release.DeployState) != requests.PhasePending || got.Retryable {
		t.Fatalf("%+v %v", got, err)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	_, err = s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "is FINALIZED")
	a, err := s.Artifacts(ctx, repo, v.ID)
	if err != nil || text(a.Version) != version || !a.Deployable || a.ReleasedSha == nil {
		t.Fatalf("%+v %v", a, err)
	}
}

// A DEPLOY rerun racing release passes: the rerun waits for the pass's
// lock, the pass skips while the rerun holds it, and the end is always the
// same: the verdict re-armed, the request not retryable.
func TestTheDeployRerunRacesAPass(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	version := *get(t, s, v.ID).Version
	for range 5 {
		deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED"})
		forceDue(t, s, v.ID)
		var wg sync.WaitGroup
		var rerunErr, passErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, rerunErr = s.RerunDeploy(ctx, repo, v.ID, sysCaller) }()
		go func() { defer wg.Done(); passErr = s.ReleasePass(ctx) }()
		wg.Wait()
		if rerunErr != nil || passErr != nil {
			t.Fatal(rerunErr, passErr)
		}
		if got := get(t, s, v.ID); text(got.Release.DeployState) != requests.PhasePending || got.Retryable || got.State != requests.Released {
			t.Fatalf("%s %v %+v", got.State, got.Retryable, got.Release)
		}
	}
}

// The deploy hold: required, one short line, only before the request
// releases, idempotent.
func TestTheDeployHold(t *testing.T) {
	_, s, gh := releasing(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	yes, no := true, false
	var p *requests.Problem
	if _, err := s.SetDeployHold(ctx, repo, v.ID, nil, "", sysCaller); !errors.As(err, &p) || p.Status != 400 {
		t.Fatal(err)
	}
	if _, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "a\nb", sysCaller); !errors.As(err, &p) || p.Status != 400 {
		t.Fatal(err)
	}
	if _, err := s.SetDeployHold(ctx, repo, "missing", &yes, "", sysCaller); err == nil {
		t.Fatal("a missing request was held")
	}
	for range 2 {
		got, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "wait for the window", sysCaller)
		if err != nil || !got.DeployHold || text(got.DeployHoldReason) != "wait for the window" || text(got.DeployHoldBy) != "t" {
			t.Fatalf("%+v %v", got, err)
		}
	}
	if got, err := s.SetDeployHold(ctx, repo, v.ID, &no, "", sysCaller); err != nil || got.DeployHold || got.DeployHoldReason != nil {
		t.Fatalf("%+v %v", got, err)
	}
	if a, err := s.Artifacts(ctx, repo, v.ID); err != nil || text(a.Detail) != "Not released yet" {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := s.Artifacts(ctx, repo, "missing"); err == nil {
		t.Fatal("a missing request answered")
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)
	_, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "", sysCaller)
	conflict(t, err, "a deploy hold must be set before the request releases")
}

// republishing is a publish phase that can be run again.
type republishing struct {
	publishing
	again []string
}

func (p *republishing) Publish(c context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, plan release.Plan) (requests.PublishOutcome, error) {
	return p.publishing.Publish(c, r, rel, plan)
}

func (p *republishing) Republish(_ context.Context, id, version string) error {
	p.again = append(p.again, id+"@"+version)
	return nil
}

// The PUBLISH rerun runs a failed publish phase again; one that is still
// pending is left. A pass holding the request's lock makes it wait, then
// refuse with a 409.
func TestThePublishRerun(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: go, name: qits-x, path: . }\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	p := &republishing{publishing: publishing{state: requests.PhaseFailed, detail: "the store refused"}}
	s.Publish = p
	v := toReady(t, s, gh)
	if failed := get(t, s, v.ID); failed.State != requests.Failed || failed.AttemptFinishedAt == nil {
		t.Fatalf("publish failed state: %s fin=%v", failed.State, failed.AttemptFinishedAt)
	}
	got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	if err != nil || got.State != requests.Released || len(p.again) != 1 || text(got.Release.PublishState) != requests.PhasePending {
		t.Fatalf("%s %+v %v %v", got.State, got.Release, err, p.again)
	}
	if _, err := s.RerunPublish(ctx, repo, v.ID, sysCaller); err != nil || len(p.again) != 1 {
		t.Fatal("a pending phase ran again", err)
	}
	a, err := s.Artifacts(ctx, repo, v.ID)
	if err != nil || len(a.Artifacts) != 2 || a.Artifacts[0].Version == a.Artifacts[1].Version || a.Deployable {
		t.Fatalf("%+v %v", a, err)
	}
	old := requests.SetLockWait(50 * time.Millisecond)
	defer requests.SetLockWait(old)
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "release:"+v.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer unlock()
	_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "A release pass is driving this request")
	_, err = s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "A release pass is driving this request")
	if _, err := s.RerunPublish(ctx, repo, "missing", sysCaller); err == nil {
		t.Fatal("a missing request was rerun")
	}
}

// A held deploy is announced with each artifact the release published.
func TestSoftwareReleaseCarriesTheHold(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	s.Publish = publishing{state: requests.PhasePassed, published: []publish.Published{{Type: "maven", Name: "eu.wohlben.qits:a", Outcome: publish.OutcomePresent}}}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	yes := true
	if _, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "", sysCaller); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)
	sw := env.Bus.Of(events.NameSoftwareRelease)
	if len(sw) != 1 || sw[0].Payload.(events.SoftwareRelease).DeployHold == nil {
		t.Fatalf("%+v", sw)
	}
}

// broken is a publish phase that cannot be read.
type broken struct{}

func (broken) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (requests.PublishOutcome, error) {
	return requests.PublishOutcome{}, errors.New("qits-system answered 400 when asked to create a lease")
}

// qits-3959: a publish phase that cannot be read is recorded on its own
// release, which waits and is asked again; the pass goes on and fails
// nothing else. Once it reads, the release publishes.
func TestAPublishThatCannotBeReadIsRecordedOnItsRequestAlone(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	v := toReady(t, s, gh)
	s.Publish = broken{}
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StagePublishing ||
		text(got.Release.PublishState) != requests.PhasePending ||
		!strings.Contains(text(got.Release.PublishDetail), "answered 400") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.Release.Stage == requests.StagePublishing {
		t.Fatalf("%+v", got.Release)
	}
}

// forgetting is a publish phase whose image builds a rerun drops.
type forgetting struct {
	publishing
	forgot []string
}

func (p *forgetting) ForgetImageBuilds(_ context.Context, id string) error {
	p.forgot = append(p.forgot, id)
	return nil
}

// qits-3959: a PUBLISH rerun drops the image builds that are not done, also
// while the phase is still pending on them, so a build whose command was
// lost is asked again rather than waited for.
func TestThePublishRerunDropsUnfinishedImageBuilds(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/a }\n")
	p := &forgetting{publishing: publishing{state: requests.PhasePending, detail: "the image qits/a is building"}}
	s.Publish = p
	v := toReady(t, s, gh)
	got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	if err != nil || len(p.forgot) != 1 || p.forgot[0] != v.ID || text(got.Release.PublishState) != requests.PhasePending {
		t.Fatalf("%+v %v %v", got.Release, err, p.forgot)
	}
}

// tags are the repository's tags at the githost, by name.
func tags(t *testing.T, s *requests.Service) map[string]string {
	t.Helper()
	list, err := s.Releases.TagList(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, tg := range list {
		out[tg.Name] = tg.CommitSha
	}
	return out
}

// A release commit step that failed before the tag (qits-3966:
// qlana-rr-49, killed while it fetched the fold) is tried again by the
// PUBLISH rerun, without a new request: the request is READY again, its
// release PLANNED, and the step runs anew; the release then tags once, at
// a version after the one that failed, whose tag never went out. The
// failure says how to retry.
func TestAFailedReleaseCommitIsTriedAgainByThePublishRerun(t *testing.T) {
	_, s, gh := releasing(t)
	c := &committer{s: s, state: requests.PhaseFailed, says: "checkout/release commit failed: qits-release: the fold branch could not be fetched from the githost: git fetch: signal: killed: fatal: early EOF"}
	s.Committer = c
	v := toReady(t, s, gh)
	failed := get(t, s, v.ID)
	if failed.State != requests.Failed || failed.Version != nil || !strings.Contains(text(failed.Detail), "rerun --request ci-rr-1 --phase PUBLISH") ||
		!strings.Contains(text(failed.Detail), "no version is out") || !strings.Contains(text(failed.Detail), "early EOF") {
		t.Fatalf("%s %s", failed.State, text(failed.Detail))
	}
	asked := c.asked
	got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	if err != nil || got.State != requests.Ready || got.Retryable || got.Detail != nil || got.Release.Stage != requests.StagePlanned ||
		!strings.Contains(text(got.Release.Detail), "Tried again, as t asked") {
		t.Fatalf("%+v %v", got, err)
	}
	c.state, c.write = requests.PhasePassed, true
	pass(t, s)
	got = get(t, s, v.ID)
	if got.State != requests.Finalized || c.asked == asked || text(got.Version) == failed.Release.Version {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	if all := tags(t, s); len(all) != 1 || all[*got.Version] != *got.ReleasedSha {
		t.Fatalf("tags %v", all)
	}
	// Past its tag, the rerun is the publish rerun again.
	_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "is FINALIZED")
}

// The automatic retry needs no door: a later pass stamps the release
// again while the request stays FAILED, and the step runs anew.
func TestAFailedReleaseCommitIsTriedAgainByItself(t *testing.T) {
	_, s, gh := releasing(t)
	c := &committer{s: s, state: requests.PhaseFailed, says: "checkout/release commit failed: killed"}
	s.Committer = c
	v := toReady(t, s, gh)
	if got := get(t, s, v.ID); got.State != requests.Failed || !got.Retryable {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	c.state, c.write = requests.PhasePassed, true
	forceDue(t, s, v.ID)
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Finalized || len(tags(t, s)) != 1 {
		t.Fatalf("%s %s %v", got.State, text(got.Detail), tags(t, s))
	}
}

// A release that failed after its tag went out (the tag call's answer was
// lost, then a gate refused) is never stamped again: the retry finds the
// tag of its name on exactly the commit it stored, adopts it, and the
// request is RELEASED at that version, with one tag.
func TestARetryAfterTheTagWentOutAdoptsIt(t *testing.T) {
	_, s, gh := releasing(t)
	s.Committer = &committer{s: s, state: requests.PhasePassed, write: true}
	gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
	v := toReady(t, s, gh)
	cutting := get(t, s, v.ID)
	if cutting.State != requests.Ready || cutting.Release.Stage != requests.StageCutting || !strings.Contains(text(cutting.Release.Detail), "did not answer the tag") {
		t.Fatalf("%s %+v", cutting.State, cutting.Release)
	}
	commit := gh.Head(repo, "rel/ci-rr-1/fold")
	// A gate refuses before the next tag call: the attempt FAILS.
	if _, err := s.DB.Exec(ctx, `update release_gate set state = 'PENDING' where request_id = $1 and kind = 'approval'`, v.ID); err != nil {
		t.Fatal(err)
	}
	gh.Answer(testkit.WriteTag, 0, nil)
	forceDue(t, s, v.ID)
	pass(t, s)
	failed := get(t, s, v.ID)
	if failed.State != requests.Failed || failed.Release.Stage != requests.StageFailed || len(tags(t, s)) != 0 {
		t.Fatalf("%s %s %+v", failed.State, text(failed.Detail), failed.Release)
	}
	// The lost tag call landed after all.
	gh.MoveTag(repo, cutting.Release.Version, commit)
	if _, err := s.DB.Exec(ctx, `update release_gate set state = 'PASSED' where request_id = $1 and kind = 'approval'`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RerunPublish(ctx, repo, v.ID, sysCaller); err != nil {
		t.Fatal(err)
	}
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized || text(got.Version) != cutting.Release.Version || text(got.ReleasedSha) != commit {
		t.Fatalf("%s %s %s %s %s %s", got.State, text(got.Detail), text(got.Version), cutting.Release.Version, text(got.ReleasedSha), commit)
	}
	if all := tags(t, s); len(all) != 1 || all[cutting.Release.Version] != commit {
		t.Fatalf("tags %v", all)
	}
}

// The retry refuses a FAILED request with no release of its fold.
func TestARetryNeedsARelease(t *testing.T) {
	_, s, gh := releasing(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictGreen, "")
	if _, err := s.DB.Exec(ctx, `update release_request set state = 'FAILED' where id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	_, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "has no release")
}

// repairing is a publish phase that is asked what qits-artifacts holds.
type repairing struct {
	republishing
	missing []string
	silent  error
	asked   int
	repairs []string
}

func (p *repairing) MissingArtifacts(context.Context, store.ReleaseRequest, store.ReleaseRelease) ([]string, error) {
	p.asked++
	return p.missing, p.silent
}

func (p *repairing) PublishAgain(_ context.Context, id, version string) error {
	p.repairs = append(p.repairs, id+"@"+version)
	return nil
}

// deployer is qits-deployments' door for a released version.
type deployer struct {
	err  error
	asks []requests.Redeployment
}

func (d *deployer) Deploy(_ context.Context, r requests.Redeployment) error {
	d.asks = append(d.asks, r)
	return d.err
}

// imageMissing is a release whose deployment failed since its image is not in
// the registry (qits-5285, as qidgs-rr-78).
func imageMissing(t *testing.T) (*requests.Service, *testkit.Githost, *repairing, *deployer, requests.View) {
	t.Helper()
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: go, name: qits-x, path: . }\n")
	p := &repairing{republishing: republishing{publishing: publishing{state: requests.PhasePassed}}, missing: []string{"docker qits/ci"}}
	d := &deployer{}
	s.Publish, s.Deployer = p, d
	v := toReady(t, s, gh)
	version := text(get(t, s, v.ID).Version)
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "IMAGE_MISSING"})
	v = get(t, s, v.ID)
	if v.State != requests.Failed || !v.Retryable || v.Release.Stage != requests.StageDeploying || len(d.asks) != 0 {
		t.Fatalf("%s %+v %v", v.State, v.Release, d.asks)
	}
	return s, gh, p, d, v
}

// qits-5285: a release whose artifacts are missing publishes them again at
// its version, and is deployed again after: qits-deployments is asked until
// it took the ask, then never again.
func TestAReleaseWithMissingArtifactsIsPublishedAndDeployedAgain(t *testing.T) {
	s, _, p, d, v := imageMissing(t)
	version := *v.Version
	p.state, d.err = requests.PhasePending, errors.New("connection refused")
	got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	if err != nil || got.State != requests.Released || got.Retryable || text(got.Version) != version || got.Release.Stage != requests.StagePublishing ||
		text(got.Release.PublishState) != requests.PhasePending || !strings.Contains(text(got.Release.PublishDetail), "docker qits/ci") || got.Release.DeployState != nil {
		t.Fatalf("%s %+v %v", got.State, got.Release, err)
	}
	if !slices.Equal(p.repairs, []string{v.ID + "@" + version}) || len(p.again) != 0 {
		t.Fatalf("%v %v", p.repairs, p.again)
	}
	// It runs: another rerun leaves it, and nothing is deployed yet.
	if _, err := s.RerunPublish(ctx, repo, v.ID, sysCaller); err != nil || len(p.repairs) != 1 {
		t.Fatal(p.repairs, err)
	}
	pass(t, s)
	if len(d.asks) != 0 {
		t.Fatalf("deployed before it published: %v", d.asks)
	}
	p.state = requests.PhasePassed
	pass(t, s)
	if got = get(t, s, v.ID); len(d.asks) != 1 || got.Release.Stage != requests.StageDeploying || text(got.Release.DeployState) != requests.PhasePending ||
		!strings.Contains(text(got.Release.DeployDetail), "asked again: connection refused") {
		t.Fatalf("%v %+v", d.asks, got.Release)
	}
	d.err = nil
	if _, err := s.DB.Exec(ctx, "update release_release set due_at = now()"); err != nil {
		t.Fatal(err)
	}
	pass(t, s)
	pass(t, s)
	want := requests.Redeployment{RepoID: v.RepoID, ProjectID: v.ProjectID, RepoName: text(v.RepoName), Application: "qits-ci", Version: version,
		Priority: requests.DefaultPriority, RequestQualifiedID: v.QualifiedID, IdempotencyKey: rerunKey(t, s, v, "PUBLISH")}
	if len(d.asks) != 2 || d.asks[0] != want || d.asks[1] != want {
		t.Fatalf("%+v, want %+v twice", d.asks, want)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	if got = get(t, s, v.ID); got.State != requests.Finalized || text(got.Version) != version {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "is FINALIZED")
}

// A deployment that is still waited for does not keep missing artifacts from
// being published; one qits-deployments refuses for good fails the release.
func TestARefusedDeploymentAfterPublishingAgainFails(t *testing.T) {
	s, _, p, d, v := imageMissing(t)
	p.silent = errors.New("the registry answered 503") // so it does not refuse the rerun
	if _, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller); err != nil {
		t.Fatal(err)
	}
	p.silent = nil
	d.err = fmt.Errorf("%w: Invalid application name", requests.ErrDeployRefused)
	if _, err := s.RerunPublish(ctx, repo, v.ID, sysCaller); err != nil || len(p.repairs) != 1 {
		t.Fatal(p.repairs, err)
	}
	pass(t, s)
	pass(t, s)
	got := get(t, s, v.ID)
	if len(d.asks) != 1 || got.State != requests.Failed || !got.Retryable || !strings.Contains(text(got.Detail), "Invalid application name") {
		t.Fatalf("%v %s %s", d.asks, got.State, text(got.Detail))
	}
}

// The refusals leave the release as it is.
func TestPublishingAgainIsRefused(t *testing.T) {
	s, gh, p, _, v := imageMissing(t)
	refused := func(status int, says string) {
		t.Helper()
		_, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		var pr *requests.Problem
		if !errors.As(err, &pr) || pr.Status != status || !strings.Contains(pr.Message, says) {
			t.Fatalf("%v, want %d %q", err, status, says)
		}
		if got := get(t, s, v.ID); got.State != requests.Failed || got.Release.Stage != requests.StageDeploying || len(p.repairs) != 0 {
			t.Fatalf("%s %+v %v", got.State, got.Release, p.repairs)
		}
	}
	missing := p.missing
	p.missing = nil
	refused(http.StatusConflict, "is past its publish phase (DEPLOYING): there is nothing to publish again.")
	p.silent = errors.New("the registry answered 503")
	refused(http.StatusServiceUnavailable, "the registry answered 503")
	p.missing, p.silent = missing, nil

	// Another request of the repository released since, and this one was not
	// superseded by it.
	asked := p.asked
	other := open(t, s, branch(gh, "ticket/qits-2")).Request
	if _, err := s.DB.Exec(ctx, `insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, tagged_at, created_at, updated_at)
		select $1, fold_sha, mode, 'DEPLOYING', '2099.101.1', '2099.101.1', plan, 1, tagged_at + interval '1 hour', created_at, updated_at
		from release_release where request_id = $2`, other.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_request set state = 'FAILED', superseded_by = null where id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_release set stage = 'DEPLOYING' where request_id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	refused(http.StatusConflict, other.QualifiedID+" released 2099.101.1 after its "+*v.Version)
	if p.asked != asked {
		t.Fatal("the registry was asked for a release that is not published again")
	}
}

// The release that took its place is named.
func TestASupersededReleaseIsNotPublishedAgain(t *testing.T) {
	s, gh, p, _, v := imageMissing(t)
	next := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, next, requests.VerdictGreen, "")
	evaluate(t, s, next)
	if got := get(t, s, v.ID); got.State != requests.Obsolete {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	_, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "Superseded by release request "+next.QualifiedID)
	if len(p.repairs) != 0 {
		t.Fatal(p.repairs)
	}
}

// redeploying is a release of qits-ci whose deployment failed, with a
// qits-deployments that lists that deployment and takes asks.
func redeploying(t *testing.T) (*requests.Service, *testkit.Githost, *stubDeployments, *deployer, requests.View) {
	t.Helper()
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	v = get(t, s, v.ID)
	list, d := &stubDeployments{rows: []requests.DeploymentRequestView{deploymentRow("old", "FAILED", -time.Minute)}}, &deployer{}
	deployed(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", -time.Minute))
	s.Deployments, s.Deployer = list, d
	if v = get(t, s, v.ID); v.State != requests.Failed || text(v.Release.DeployState) != requests.PhaseFailed {
		t.Fatalf("%s %+v", v.State, v.Release)
	}
	return s, gh, list, d, v
}

// deploymentRow is a deployment request that qits-deployments created after now by
// age, with its deployment's status; "" is none yet.
func deploymentRow(id, status string, age time.Duration) requests.DeploymentRequestView {
	at := time.Now().Add(age).UTC().Format(time.RFC3339Nano)
	d := requests.DeploymentRequestView{ID: id, CreatedAt: &at}
	if status != "" {
		d.DeploymentStatus = &status
	}
	return d
}

// ended is the verdict of a deployment of v that ended after now by age.
func ended(v requests.View, status string, age time.Duration) map[string]any {
	return map[string]any{"applicationName": "qits-ci", "version": *v.Version, "status": status, "detail": "its health check failed",
		"finishedAt": time.Now().Add(age).UTC().Format(time.RFC3339Nano)}
}

func rerunDeploy(t *testing.T, s *requests.Service, v requests.View) requests.View {
	t.Helper()
	got, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// waits holds the release to a pending verdict and a detail.
func waits(t *testing.T, s *requests.Service, v requests.View, says string) {
	t.Helper()
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StageDeploying || text(got.Release.DeployState) != requests.PhasePending ||
		!strings.Contains(text(got.Release.DeployDetail), says) {
		t.Fatalf("%s %s %s, want %q", got.State, text(got.Release.DeployState), text(got.Release.DeployDetail), says)
	}
}

// qits-5295: a DEPLOY rerun has qits-deployments deploy the version once
// more, and the verdict of that deployment settles the release: one of the
// deployment before does not, nor does what is listed of it.
func TestADeployRerunDeploysTheVersionAgain(t *testing.T) {
	s, gh, list, d, v := redeploying(t)
	got := rerunDeploy(t, s, v)
	if got.State != requests.Released || !strings.Contains(text(got.Release.DeployDetail), "is asked to deploy qits-ci "+*v.Version) {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	deployed(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", -time.Minute))
	pass(t, s)
	pass(t, s)
	forceDue(t, s, v.ID)
	pass(t, s)
	want := requests.Redeployment{RepoID: v.RepoID, ProjectID: v.ProjectID, RepoName: text(v.RepoName), Application: "qits-ci", Version: *v.Version,
		Priority: requests.DefaultPriority, RequestQualifiedID: v.QualifiedID, IdempotencyKey: rerunKey(t, s, v, "DEPLOY")}
	if len(d.asks) != 1 || d.asks[0] != want {
		t.Fatalf("%+v, want %+v once", d.asks, want)
	}
	waits(t, s, v, "asked for again")

	// Not on record yet: what is listed is still the deployment before, which
	// neither fails the release nor lets a successor supersede it.
	deployed(t, s, requests.NameDeploymentFailed, ended(v, "ROLLED_BACK", -time.Minute))
	waits(t, s, v, "asked for again")
	if p := phaseOf(t, get(t, s, v.ID), requests.PhaseDeploy); p.State != requests.PipelineRunning || p.RunID != nil {
		t.Fatalf("%+v", p)
	}
	next := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, next, requests.VerdictGreen, "")
	evaluate(t, s, next)
	waits(t, s, v, "asked for again")

	list.rows = append([]requests.DeploymentRequestView{deploymentRow("new", "STARTING", time.Minute)}, list.rows...)
	if p := phaseOf(t, get(t, s, v.ID), requests.PhaseDeploy); text(p.RunID) != "new" {
		t.Fatalf("%+v", p)
	}
	deployed(t, s, requests.NameDeploymentActive, ended(v, "ACTIVE", time.Minute))
	if got := get(t, s, v.ID); got.State != requests.Finalized || len(d.asks) != 1 {
		t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
	}
}

// The new deployment may fail too, which fails the release again; a rerun of
// that asks once more.
func TestADeployRerunFailsWithItsOwnDeployment(t *testing.T) {
	s, _, list, d, v := redeploying(t)
	rerunDeploy(t, s, v)
	pass(t, s)
	list.rows = []requests.DeploymentRequestView{deploymentRow("new", "FAILED", 0)}
	deployed(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", 0))
	if got := get(t, s, v.ID); got.State != requests.Failed || !got.Retryable || len(d.asks) != 1 {
		t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
	}
	rerunDeploy(t, s, v)
	pass(t, s)
	if len(d.asks) != 2 {
		t.Fatal(d.asks)
	}
}

// While qits-deployments is away the ask waits; it is made once it is back,
// also when only the list answers, and an ask whose answer was lost is not
// repeated once its deployment is on record.
func TestADeployRerunWaitsForQitsDeployments(t *testing.T) {
	for name, lost := range map[string]bool{"never took it": false, "its answer was lost": true} {
		t.Run(name, func(t *testing.T) {
			s, _, list, d, v := redeploying(t)
			list.err = errors.New("connection refused")
			rerunDeploy(t, s, v)
			pass(t, s)
			waits(t, s, v, "is asked again: connection refused")
			if len(d.asks) != 0 {
				t.Fatal("asked without knowing what is under way", d.asks)
			}
			list.err, d.err = nil, errors.New("timeout")
			forceDue(t, s, v.ID)
			pass(t, s)
			waits(t, s, v, "is asked again: timeout")
			d.err = nil
			want := 2
			if lost {
				// Its deployment ended already, and the verdict is on its way.
				list.rows, want = []requests.DeploymentRequestView{deploymentRow("new", "FAILED", 0)}, 1
			}
			forceDue(t, s, v.ID)
			pass(t, s)
			forceDue(t, s, v.ID)
			pass(t, s)
			if len(d.asks) != want {
				t.Fatalf("%d asks, want %d", len(d.asks), want)
			}
			deployed(t, s, requests.NameDeploymentActive, ended(v, "ACTIVE", time.Minute))
			if got := get(t, s, v.ID); got.State != requests.Finalized {
				t.Fatalf("%s %+v", got.State, got.Release)
			}
		})
	}
}

// rerunKey is the idempotency key of v's newest rerun, which is one of phase.
func rerunKey(t *testing.T, s *requests.Service, v requests.View, phase string) string {
	t.Helper()
	var id int64
	var newest string
	if err := s.DB.QueryRow(ctx, "select id, phase from release_rerun where request_id = $1 order by id desc limit 1", v.ID).Scan(&id, &newest); err != nil || newest != phase {
		t.Fatalf("the newest rerun is %q, want %q: %v", newest, phase, err)
	}
	return fmt.Sprintf("%s/%s/%d", v.QualifiedID, phase, id)
}

// qits-5297: an ask whose answer was lost, and whose deployment is not on
// record yet, is made again with the same key, so that qits-deployments
// starts one deployment for both; the next rerun has a key of its own.
func TestADeployRerunAsksWithOneKey(t *testing.T) {
	s, _, _, d, v := redeploying(t)
	d.err = errors.New("timeout") // the ask is taken, its answer is lost
	rerunDeploy(t, s, v)
	first := rerunKey(t, s, v, "DEPLOY")
	pass(t, s)
	d.err = nil
	forceDue(t, s, v.ID)
	pass(t, s)
	if len(d.asks) != 2 || d.asks[0].IdempotencyKey != first || d.asks[1].IdempotencyKey != first {
		t.Fatalf("%+v, want two asks with %s", d.asks, first)
	}
	deployed(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", 0))
	rerunDeploy(t, s, v)
	second := rerunKey(t, s, v, "DEPLOY")
	pass(t, s)
	if len(d.asks) != 3 || d.asks[2].IdempotencyKey != second || second == first {
		t.Fatalf("%+v, want a third ask with %s, not %s", d.asks, second, first)
	}
}

// qits-5297: while the rerun cannot be read nothing is asked, since the ask
// would have no key; also when qits-deployments lists no deployment.
func TestADeployRerunThatCannotBeReadAsksNothing(t *testing.T) {
	for name, listed := range map[string]bool{"a failed deployment is listed": true, "none is listed": false} {
		t.Run(name, func(t *testing.T) {
			s, _, list, d, v := redeploying(t)
			if !listed {
				list.rows = nil
			}
			rerunDeploy(t, s, v)
			rename := func(from, to string) {
				t.Helper()
				if _, err := s.DB.Exec(ctx, "alter table release_rerun rename column "+from+" to "+to); err != nil {
					t.Fatal(err)
				}
			}
			rename("phase", "gone")
			pass(t, s)
			if len(d.asks) != 0 {
				t.Fatalf("asked without the rerun: %+v", d.asks)
			}
			rename("gone", "phase")
			waits(t, s, v, "is asked again: its newest rerun could not be read")
			forceDue(t, s, v.ID)
			pass(t, s)
			if key := rerunKey(t, s, v, "DEPLOY"); len(d.asks) != 1 || d.asks[0].IdempotencyKey != key {
				t.Fatalf("%+v, want one ask with %s", d.asks, key)
			}
		})
	}
}

// A deployment qits-deployments refuses for good fails the release again.
func TestARefusedDeployRerunFails(t *testing.T) {
	s, _, _, d, v := redeploying(t)
	d.err = fmt.Errorf("%w: Invalid application name", requests.ErrDeployRefused)
	rerunDeploy(t, s, v)
	pass(t, s)
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Failed || !got.Retryable || !strings.Contains(text(got.Detail), "Invalid application name") || len(d.asks) != 1 {
		t.Fatalf("%s %s %v", got.State, text(got.Detail), d.asks)
	}
}

// A deployment of the version that stands already is waited for and no second
// one is started; its verdict settles the release, also its failure.
func TestADeployRerunTakesTheDeploymentThatStands(t *testing.T) {
	held := goldenRow(t, "a-deployment-request-held-for-approval/getDeploymentRequest", -time.Second)
	for name, c := range map[string]struct {
		row  requests.DeploymentRequestView
		says string
	}{
		"queued":                   {deploymentRow("other", "QUEUED", -time.Second), "under way already"},
		"starting":                 {deploymentRow("other", "STARTING", -time.Second), "under way already"},
		"held":                     {held, "held for a manual start"},
		"started by its criterion": {goldenRow(t, "a-deployment-request-started-by-its-criterion/getDeploymentRequest", -time.Second), "under way already"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, list, d, v := redeploying(t)
			list.rows = append([]requests.DeploymentRequestView{c.row}, list.rows...)
			rerunDeploy(t, s, v)
			pass(t, s)
			waits(t, s, v, c.says)
			forceDue(t, s, v.ID)
			pass(t, s)
			if len(d.asks) != 0 {
				t.Fatal(d.asks)
			}
			deployed(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", time.Minute))
			if got := get(t, s, v.ID); got.State != requests.Failed || len(d.asks) != 0 {
				t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
			}
		})
	}
	t.Run("ended before the pass", func(t *testing.T) {
		s, _, _, d, v := redeploying(t)
		rerunDeploy(t, s, v)
		heard(t, s, requests.NameDeploymentFailed, ended(v, "FAILED", time.Minute))
		pass(t, s)
		if got := get(t, s, v.ID); got.State != requests.Failed || len(d.asks) != 0 {
			t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
		}
	})
	t.Run("live", func(t *testing.T) {
		s, _, list, d, v := redeploying(t)
		list.rows = append([]requests.DeploymentRequestView{deploymentRow("other", "ACTIVE", -time.Second)}, list.rows...)
		rerunDeploy(t, s, v)
		pass(t, s)
		pass(t, s)
		if got := get(t, s, v.ID); got.State != requests.Finalized || len(d.asks) != 0 {
			t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
		}
	})
}

// A declined deployment is over: the rerun asks for another. One declined
// after it is the answer to it, so a successor may supersede the release.
func TestADeployRerunAfterADecline(t *testing.T) {
	s, gh, list, d, v := redeploying(t)
	declined := goldenRow(t, "a-deployment-request-held-for-decline/declineDeploymentRequest", -time.Second)
	if declined.GateSettledAt == nil || text(declined.QualityGate) != "UNMET" {
		t.Fatalf("a declined request is settled and UNMET: %+v", declined)
	}
	list.rows = []requests.DeploymentRequestView{declined}
	rerunDeploy(t, s, v)
	pass(t, s)
	if len(d.asks) != 1 {
		t.Fatal(d.asks)
	}
	waits(t, s, v, "asked for again")
	list.rows[0].DeclinedAt = ptr(time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
	list.rows[0].GateSettledAt = list.rows[0].DeclinedAt
	next := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, next, requests.VerdictGreen, "")
	evaluate(t, s, next)
	if got := get(t, s, v.ID); got.State != requests.Obsolete {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// goldenRow is the deployment request in a golden master of qits-deployments,
// <state>/<operation>, with the instants it has moved to now and age.
func goldenRow(t *testing.T, master string, age time.Duration) requests.DeploymentRequestView {
	t.Helper()
	raw, err := deploymentsgoldenmasters.FS.ReadFile("golden-masters/" + master + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		DeploymentRequest requests.DeploymentRequestView `json:"deploymentRequest"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatal(err)
	}
	d := answer.DeploymentRequest
	if d.ID == "" || d.CreatedAt == nil || d.QualityGate == nil {
		t.Fatalf("%s holds no deployment request: %+v", master, d)
	}
	at := time.Now().Add(age).UTC().Format(time.RFC3339Nano)
	d.CreatedAt = &at
	if d.GateSettledAt != nil {
		d.GateSettledAt = &at
	}
	if d.DeclinedAt != nil {
		d.DeclinedAt = &at
	}
	return d
}

const refusedWhy = "[deployment spec unreadable: no .config/qits/deployments.yml]"

// refusedRow is a request that qits-deployments refused, or skipped, after now
// by age. No golden master holds one: it is the held one, settled, as
// Engine.refuseRelease and recordSkipped of qits-deployments write it.
func refusedRow(t *testing.T, hold bool, age time.Duration) requests.DeploymentRequestView {
	t.Helper()
	d := goldenRow(t, "a-deployment-request-held-for-approval/getDeploymentRequest", age)
	d.GateSettledAt, d.GateDetail, d.DeployHold = d.CreatedAt, ptr(refusedWhy), &hold
	return d
}

// qits-5550: a version refused before the rerun is handed over again, once and
// with the rerun's key; a second refusal fails the release again, and the next
// rerun asks with a key of its own.
func TestADeployRerunAfterARefusal(t *testing.T) {
	for name, hold := range map[string]bool{"without a deploy hold": false, "with a deploy hold": true} {
		t.Run(name, func(t *testing.T) {
			s, _, list, d, v := redeploying(t)
			list.rows = []requests.DeploymentRequestView{refusedRow(t, hold, -time.Second)}
			rerunDeploy(t, s, v)
			first := rerunKey(t, s, v, "DEPLOY")
			pass(t, s)
			pass(t, s)
			if len(d.asks) != 1 || d.asks[0].IdempotencyKey != first {
				t.Fatalf("%+v, want one ask with %s", d.asks, first)
			}
			waits(t, s, v, "asked for again")
			// The refusal before the rerun is not shown as the answer to it.
			if p := phaseOf(t, get(t, s, v.ID), requests.PhaseDeploy); p.State != requests.PipelineRunning || p.RunID != nil {
				t.Fatalf("%+v", p)
			}

			list.rows = append([]requests.DeploymentRequestView{refusedRow(t, hold, 0)}, list.rows...)
			deployed(t, s, requests.NameDeploymentFailed, ended(v, "DECLARATION_REFUSED", 0))
			if got := get(t, s, v.ID); got.State != requests.Failed || !got.Retryable || len(d.asks) != 1 {
				t.Fatalf("%s %+v %v", got.State, got.Release, d.asks)
			}
			rerunDeploy(t, s, v)
			second := rerunKey(t, s, v, "DEPLOY")
			pass(t, s)
			if len(d.asks) != 2 || d.asks[1].IdempotencyKey != second || second == first {
				t.Fatalf("%+v, want a second ask with %s, not %s", d.asks, second, first)
			}
		})
	}
}

// A refusal, or a skip, after the rerun is the answer to it, whose verdict is
// on its way: nothing is asked, and it is not called held.
func TestADeployRerunThatIsRefusedWaitsForItsVerdict(t *testing.T) {
	for event, want := range map[string]string{requests.NameDeploymentFailed: requests.Failed, requests.NameDeploymentSkipped: requests.Finalized} {
		t.Run(event, func(t *testing.T) {
			s, _, list, d, v := redeploying(t)
			d.err = errors.New("timeout") // the ask is taken, its answer is lost
			rerunDeploy(t, s, v)
			pass(t, s)
			list.rows = append([]requests.DeploymentRequestView{refusedRow(t, false, 0)}, list.rows...)
			forceDue(t, s, v.ID)
			pass(t, s)
			waits(t, s, v, "which qits-deployments refused: "+refusedWhy)
			if len(d.asks) != 1 {
				t.Fatalf("%+v, want the one ask", d.asks)
			}
			deployed(t, s, event, ended(v, "DECLARATION_REFUSED", 0))
			if got := get(t, s, v.ID); got.State != want || len(d.asks) != 1 {
				t.Fatalf("%s %+v %v, want %s", got.State, got.Release, d.asks, want)
			}
		})
	}
}

// qits-deployments answers an accepted request without its status when it
// cannot read that. It is settled as a refused one is, but MET: deploying it
// again would deploy it twice, so its status is asked for again.
func TestADeployRerunDoesNotRepeatAnAcceptedDeploymentWithoutAStatus(t *testing.T) {
	s, _, list, d, v := redeploying(t)
	accepted := goldenRow(t, "a-deployment-request-held-for-approval/approveDeploymentRequest", -time.Second)
	status := accepted.DeploymentStatus
	if status == nil || accepted.GateSettledAt == nil || text(accepted.QualityGate) != "MET" {
		t.Fatalf("an accepted request is settled and MET: %+v", accepted)
	}
	accepted.DeploymentStatus = nil
	list.rows = []requests.DeploymentRequestView{accepted}
	rerunDeploy(t, s, v)
	for range 2 {
		forceDue(t, s, v.ID)
		pass(t, s)
		waits(t, s, v, "is asked again: it accepted a deployment and names no status of it")
	}
	list.rows[0].DeploymentStatus = status
	forceDue(t, s, v.ID)
	pass(t, s)
	waits(t, s, v, "under way already")
	if len(d.asks) != 0 {
		t.Fatalf("deployed twice: %+v", d.asks)
	}
}

// While the verdict is pending a rerun changes nothing and asks nothing.
func TestADeployRerunOfAPendingDeploymentDoesNothing(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	d := &deployer{}
	s.Deployer = d
	v := toReady(t, s, gh)
	before := get(t, s, v.ID)
	got := rerunDeploy(t, s, v)
	pass(t, s)
	if len(d.asks) != 0 || text(got.Release.DeployDetail) != text(before.Release.DeployDetail) || string(got.UpdatedAt) != string(before.UpdatedAt) {
		t.Fatalf("%v %+v", d.asks, got.Release)
	}
}

// The deploy hold goes with the ask.
func TestAHeldDeployIsHeldAgain(t *testing.T) {
	s, _, _, d, v := redeploying(t)
	if _, err := s.DB.Exec(ctx, "update release_request set deploy_hold = true, deploy_hold_by = 't', deploy_hold_at = now() where id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	rerunDeploy(t, s, v)
	pass(t, s)
	if len(d.asks) != 1 || !d.asks[0].DeployHold {
		t.Fatalf("%+v", d.asks)
	}
	waits(t, s, v, "held for a manual start")
}

// A later release of the repository is named, and the older version is not
// deployed over it.
func TestADeployRerunIsRefusedAfterALaterRelease(t *testing.T) {
	s, gh, _, d, v := redeploying(t)
	other := open(t, s, branch(gh, "ticket/qits-2")).Request
	if _, err := s.DB.Exec(ctx, `insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, tagged_at, created_at, updated_at)
		select $1, fold_sha, mode, 'DEPLOYING', '2099.101.1', '2099.101.1', plan, 1, tagged_at + interval '1 hour', created_at, updated_at
		from release_release where request_id = $2`, other.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_request set state = 'FAILED', superseded_by = null where id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_release set stage = 'DEPLOYING' where request_id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	_, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "is not deployed again: "+other.QualifiedID+" released 2099.101.1 after its "+*v.Version)
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Failed || len(d.asks) != 0 {
		t.Fatalf("%s %v", got.State, d.asks)
	}
}

// A deployment that missed its image is not repeated while the image is still
// missing: the refusal names the PUBLISH rerun. Another artifact that is
// missing, or a registry that does not answer, does not keep it back.
func TestADeployRerunWithoutItsImageIsRefused(t *testing.T) {
	s, _, p, d, v := imageMissing(t)
	_, err := s.RerunDeploy(ctx, repo, v.ID, sysCaller)
	conflict(t, err, "still does not hold docker qits/ci, so its deployment would fail again. Rerun its PUBLISH phase")
	if got := get(t, s, v.ID); got.State != requests.Failed || len(d.asks) != 0 {
		t.Fatalf("%s %v", got.State, d.asks)
	}
	p.missing = []string{"the SBOM of docker qits/ci"}
	rerunDeploy(t, s, v)
	pass(t, s)
	if len(d.asks) != 1 {
		t.Fatal(d.asks)
	}
}

// qits-5794 AC 4: `rerun --phase PUBLISH` retries a pre-tag failed or
// superseded release on a READY request (for both REFUSED — including an
// initial planRelease refusal with empty Plan — and GATE failures, and
// adopting an already-cut tag at TaggingSha without double-stamping), while
// continuing to return 409 on a healthy READY request.
func TestPublishRerunOnReadyPreTagFailedRelease(t *testing.T) {
	t.Run("READY with REFUSED from planRelease", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		gh.SetFile(repo, "pom.xml", "<project><version>1</version></project>")
		v := toReady(t, s, gh)
		pass(t, s)
		// Move back to READY at the same fold (refused release row stays FAILED/REFUSED with partial/empty Plan).
		if err := store.Open(s.DB).OweFold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Fold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		ready := evaluate(t, s, v)
		if ready.State != requests.Ready || ready.Release == nil || ready.Release.Stage != requests.StageFailed {
			t.Fatalf("expected READY with FAILED/REFUSED release: %s %+v", ready.State, ready.Release)
		}
		// Repair manifest on githost and rerun PUBLISH on the READY request.
		gh.SetFile(repo, "pom.xml", pomOnMain)
		got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		if err != nil || got.State != requests.Ready || got.Detail != nil || got.Retryable || got.Release.Stage != requests.StagePlanned {
			t.Fatalf("RerunPublish on READY/REFUSED: %s %q %+v err=%v", got.State, text(got.Detail), got.Release, err)
		}
		pass(t, s)
		fin := get(t, s, v.ID)
		if fin.State != requests.Finalized || fin.Version == nil || len(tags(t, s)) != 1 {
			t.Fatalf("expected FINALIZED with 1 tag: %s %q %v", fin.State, text(fin.Detail), tags(t, s))
		}
	})

	t.Run("READY with pre-tag GATE failure", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		// Force FAILED/GATE with future due_at while request stays READY.
		if _, err := s.DB.Exec(ctx, `update release_release set stage = 'FAILED', failure = 'GATE', due_at = now() + interval '1 hour', detail = 'gate failed' where request_id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
			t.Fatal(err)
		}
		got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		if err != nil || got.State != requests.Ready || got.Release.Stage != requests.StagePlanned {
			t.Fatalf("RerunPublish on READY/GATE: %s %+v err=%v", got.State, got.Release, err)
		}
		pass(t, s)
		if fin := get(t, s, v.ID); fin.State != requests.Finalized || len(tags(t, s)) != 1 {
			t.Fatalf("expected FINALIZED with 1 tag: %s %v", fin.State, tags(t, s))
		}
	})

	t.Run("READY with pre-tag SUPERSEDED", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		if _, err := s.DB.Exec(ctx, `update release_release set stage = 'SUPERSEDED', detail = 'The request moved to another fold before the tag.' where request_id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'FINALIZED' where id = 'prior'`); err != nil {
			t.Fatal(err)
		}
		got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		if err != nil || got.State != requests.Ready || got.Release.Stage != requests.StagePlanned {
			t.Fatalf("RerunPublish on READY/SUPERSEDED: %s %+v err=%v", got.State, got.Release, err)
		}
		pass(t, s)
		if fin := get(t, s, v.ID); fin.State != requests.Finalized || len(tags(t, s)) != 1 {
			t.Fatalf("expected FINALIZED with 1 tag: %s %v", fin.State, tags(t, s))
		}
	})

	t.Run("READY with TaggingSha adopts already-cut tag without double-stamping", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		s.Committer = &committer{s: s, state: requests.PhasePassed, write: true}
		gh.Answer(testkit.WriteTag, http.StatusServiceUnavailable, map[string]string{})
		v := toReady(t, s, gh)
		pass(t, s)
		cutting := get(t, s, v.ID)
		commit := gh.Head(repo, "rel/ci-rr-1/fold")
		// Mark release FAILED (REFUSED so automatic retry won't touch it) while request is READY and tag landed.
		if _, err := s.DB.Exec(ctx, `update release_release set stage = 'FAILED', failure = 'REFUSED', detail = 'refused after tag attempt' where request_id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		gh.Answer(testkit.WriteTag, 0, nil)
		gh.MoveTag(repo, cutting.Release.Version, commit)
		got, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		if err != nil || got.State != requests.Ready || got.Release.Stage != requests.StagePlanned {
			t.Fatalf("RerunPublish on READY/TaggingSha: %s %+v err=%v", got.State, got.Release, err)
		}
		pass(t, s)
		fin := get(t, s, v.ID)
		if fin.State != requests.Finalized || text(fin.Version) != cutting.Release.Version || text(fin.ReleasedSha) != commit {
			t.Fatalf("expected adopted tag %s at %s: %s ver=%v sha=%v", cutting.Release.Version, commit, fin.State, fin.Version, fin.ReleasedSha)
		}
		if all := tags(t, s); len(all) != 1 || all[cutting.Release.Version] != commit {
			t.Fatalf("expected single tag %s: %v", cutting.Release.Version, all)
		}
	})

	t.Run("healthy READY still returns 409", func(t *testing.T) {
		_, s, gh := releasing(t)
		s.Releaser = &releaser{}
		v := toReady(t, s, gh)
		// No release row yet -> 409.
		_, err := s.RerunPublish(ctx, repo, v.ID, sysCaller)
		conflict(t, err, "has not released, so there is no version to publish")
		// Live PLANNED release (held behind prior) -> 409.
		if _, err := s.DB.Exec(ctx, `insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, version, created_at, updated_at)
			values ('prior', $1, 'p1', 'ci', 99, 'ci-rr-99', 'rel/ci-rr-99/fold', 'main', 'RELEASED', '2026.1.1', now(), now())`, repo); err != nil {
			t.Fatal(err)
		}
		pass(t, s)
		if got := get(t, s, v.ID); got.Release.Stage != requests.StagePlanned {
			t.Fatalf("expected PLANNED: %+v", got.Release)
		}
		_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
		conflict(t, err, "has not released, so there is no version to publish")
		// Live CUTTING release -> 409.
		if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING' where request_id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		_, err = s.RerunPublish(ctx, repo, v.ID, sysCaller)
		conflict(t, err, "has not released, so there is no version to publish")
	})
}
