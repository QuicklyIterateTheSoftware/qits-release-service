package requests_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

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
