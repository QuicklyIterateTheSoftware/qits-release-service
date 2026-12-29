package requests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Republisher runs a release's publish phase again from its start: the
// standing checkout does (checkout.Service.Republish).
type Republisher interface {
	Republish(ctx context.Context, requestID, version string) error
}

// ArtifactPublisher publishes a passed release's artifacts again where
// qits-artifacts lost them, or never got them (qits-5285;
// checkout.Service).
type ArtifactPublisher interface {
	// MissingArtifacts names the release's artifacts that qits-artifacts
	// does not hold; an error means it did not say.
	MissingArtifacts(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) ([]string, error)
	// PublishAgain is Republish for a phase that passed: the publish step
	// runs again too, where Republish takes its earlier success.
	PublishAgain(ctx context.Context, requestID, version string) error
}

// ImageForgetter drops a request's image builds that are not done yet, so
// they are asked again from the start (checkout.Service.ForgetImageBuilds):
// a rerun of the publish phase never waits for a build whose command was
// lost.
type ImageForgetter interface {
	ForgetImageBuilds(ctx context.Context, requestID string) error
}

// lockWait is how long a rerun waits for a release pass that drives the
// same request.
var lockWait = 10 * time.Second

// lockRelease takes the request's release lock, the one a release pass
// drives it under, waiting while a pass holds it.
func (s *Service) lockRelease(ctx context.Context, requestID string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		unlock, ok, err := pglock.For(s.DB).Try(ctx, "release:"+requestID)
		if err != nil || ok {
			return unlock, err
		}
		if time.Now().After(deadline) {
			return nil, &Problem{Status: http.StatusConflict, Message: "A release pass is driving this request; ask again in a moment."}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// rerunTarget reads the request and its release under the repository's
// lock and holds them to the rules both reruns share (Java
// ReleaseRequests.rerunPhase): the request released, and is still
// RELEASED.
func rerunTarget(ctx context.Context, q *store.Queries, id, phase string) (store.ReleaseRequest, store.ReleaseRelease, error) {
	r, err := q.GetRequest(ctx, id)
	if err != nil {
		return r, store.ReleaseRelease{}, err
	}
	rel, err := currentRelease(ctx, q, r)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && rel.ReleaseSha == nil || r.Version == nil {
		return r, rel, &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s has not released, so there is no version to %s: the %s phase begins at the tag.",
			r.QualifiedID, map[string]string{"DEPLOY": "deploy", "PUBLISH": "publish"}[phase], strings.ToLower(map[string]string{"DEPLOY": "deployment", "PUBLISH": "publish"}[phase]))}
	}
	if err != nil {
		return r, rel, err
	}
	if r.State != Released && !taggedFailed(r) {
		why := ""
		if r.State == Obsolete && r.Detail != nil {
			why = " " + *r.Detail
		}
		return r, rel, &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is %s, so its %s phase cannot be run again: only a RELEASED or failed tagged request is still waiting on it.%s",
			r.QualifiedID, r.State, strings.ToLower(phase), why)}
	}
	return r, rel, nil
}

// RerunDeploy has the released version of a failed deployment deployed again:
// the release waits for a new verdict (Java's DEPLOY rerun), and the next pass
// asks qits-deployments for the deployment (deployAgain, qits-5295). A verdict
// that is still pending is left as it is. It is refused when a later version
// of the repository is released, and while the image a deployment missed is
// still missing. It runs under the request's release lock and the repository's
// lock, and the write is conditional on the verdict it read.
func (s *Service) RerunDeploy(ctx context.Context, repoID, ref string, c Caller) (View, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), ruleRerun, r, ""); err != nil {
		return View{}, err
	}
	unlock, err := s.lockRelease(ctx, r.ID)
	if err != nil {
		return View{}, err
	}
	defer unlock()
	if err := s.imageStillMissing(ctx, r.ID); err != nil {
		return View{}, err
	}
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, rel, err := rerunTarget(ctx, q, r.ID, "DEPLOY")
		if err != nil {
			return err
		}
		if rel.Stage != StageDeploying || rel.Application == nil {
			return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s has no deployment: its tag %s declares none, or it is past it (%s).", r.QualifiedID, rel.Tag, rel.Stage)}
		}
		if text(rel.DeployState) != PhaseFailed {
			return nil
		}
		if err := laterRelease(ctx, q, r, rel, "DEPLOY"); err != nil {
			return err
		}
		detail := "Is to be deployed again: qits-deployments is asked to deploy " + *rel.Application + " " + rel.Tag + "."
		at := now()
		n, err := q.RearmReleaseDeploy(ctx, store.RearmReleaseDeployParams{ID: rel.ID, DeployDetail: &detail, UpdatedAt: at})
		if err != nil {
			return err
		}
		if n == 0 {
			return errMoved
		}
		if err := q.InsertRerun(ctx, store.InsertRerunParams{RequestID: r.ID, Phase: "DEPLOY", At: at}); err != nil {
			return err
		}
		if err := s.setRequestRelease(ctx, q, r, r.Version, false); err != nil {
			return err
		}
		if r.State == Failed {
			after := r
			after.State, after.Detail, after.Retryable = Released, nil, false
			return s.moveState(ctx, q, r, after, &box)
		}
		return nil
	})
	if errors.Is(err, errMoved) {
		err = &Problem{Status: http.StatusConflict, Message: "The release moved while it was read; ask again."}
	}
	if err != nil {
		return View{}, err
	}
	box.send(ctx)
	s.Kick()
	return s.view(ctx, r.ID)
}

// RerunPublish runs a failed publish phase again: the release's worktree
// is moved again, so every step of it runs anew, and the release waits in
// PUBLISHING. A phase that is still running or blocked is left as it is,
// but for its image builds that are not done: those are asked again.
//
// A phase that passed runs again only while the release waits for its
// deployment and qits-artifacts does not hold all it published
// (missingArtifacts, qits-5285): the release goes back to PUBLISHING at the
// same tag and version, and is deployed again after.
//
// A FAILED request whose release did not tag is tried again instead
// (retryRelease, qits-3966): the publish phase begins with the release
// commit and the tag, so that is where it runs again.
func (s *Service) RerunPublish(ctx context.Context, repoID, ref string, c Caller) (View, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), ruleRerun, r, ""); err != nil {
		return View{}, err
	}
	unlock, err := s.lockRelease(ctx, r.ID)
	if err != nil {
		return View{}, err
	}
	defer unlock()
	missing, err := s.missingArtifacts(ctx, r.ID)
	if err != nil {
		return View{}, err
	}
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.Version == nil {
			if cur.State == Failed {
				return s.retryRelease(ctx, q, cur, c, &box)
			}
			if cur.State == Ready && cur.MergedSha != nil {
				rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: cur.ID, FoldSha: *cur.MergedSha})
				if err == nil && rel.ReleaseSha == nil && rel.TaggedAt == nil &&
					(rel.Stage == StageFailed || rel.Stage == StageSuperseded) {
					return s.retryRelease(ctx, q, cur, c, &box)
				}
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
		}
		r, rel, err := rerunTarget(ctx, q, r.ID, "PUBLISH")
		if err != nil {
			return err
		}
		lost := len(missing) > 0 && rel.Stage == StageDeploying && !deploymentSettled(rel)
		if lost {
			// Again, now that no other release of the repository can tag.
			if err := laterRelease(ctx, q, r, rel, "PUBLISH"); err != nil {
				return err
			}
		}
		if rel.Stage != StagePublishing && rel.Stage != StageTagged && !lost {
			return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is past its publish phase (%s): there is nothing to publish again.", r.QualifiedID, rel.Stage)}
		}
		// Image builds not done yet are asked again from the start, also
		// while the phase waits for them: a build whose command was lost
		// is never waited for again (qits-3959).
		if f, ok := s.publishPhase().(ImageForgetter); ok {
			if err := f.ForgetImageBuilds(ctx, r.ID); err != nil {
				return err
			}
		}
		at, from, why := now(), rel.Stage, "Runs again."
		switch rp, again := s.publishPhase().(Republisher); {
		case lost:
			if err := s.publishPhase().(ArtifactPublisher).PublishAgain(ctx, r.ID, rel.Version); err != nil {
				return err
			}
			rel.Stage, rel.DeployState, rel.DeployDetail = StagePublishing, nil, ptr("Is deployed again once its artifacts are published.")
			why = clip("Runs again, for what qits-artifacts does not hold: " + strings.Join(missing, "; "))
		case text(rel.PublishState) != PhaseFailed:
			return nil
		case again:
			if err := rp.Republish(ctx, r.ID, rel.Version); err != nil {
				return err
			}
		}
		if err := q.InsertRerun(ctx, store.InsertRerunParams{RequestID: r.ID, Phase: "PUBLISH", At: at}); err != nil {
			return err
		}
		rel.PublishState, rel.PublishDetail, rel.Detail, rel.DueAt = ptr(PhasePending), ptr(why), nil, ptr(at)
		if err := s.saveRelease(ctx, q, from, rel); err != nil {
			return err
		}
		if lost {
			// After the old verdict is gone: with one, nothing is asked for.
			if err := q.SetReleaseRedeploy(ctx, store.SetReleaseRedeployParams{ID: rel.ID, Redeploy: true, UpdatedAt: at, DeployDetail: rel.DeployDetail, DueAt: rel.DueAt}); err != nil {
				return err
			}
		}
		if err := s.setRequestRelease(ctx, q, r, r.Version, false); err != nil {
			return err
		}
		if r.State == Failed {
			after := r
			after.State, after.Detail, after.Retryable = Released, nil, false
			return s.moveState(ctx, q, r, after, &box)
		}
		return nil
	})
	if errors.Is(err, errMoved) {
		err = &Problem{Status: http.StatusConflict, Message: "The release moved while it was read; ask again."}
	}
	if err != nil {
		return View{}, err
	}
	box.send(ctx)
	s.Kick()
	return s.view(ctx, r.ID)
}

// missingArtifacts names what qits-artifacts does not hold of a release
// that published and waits for its deployment, or whose deployment failed;
// nothing for any other release, whose rerun is decided without it. It is
// asked outside every transaction. A release the repository has a later one
// of is refused: its artifacts would deploy an older version over it.
func (s *Service) missingArtifacts(ctx context.Context, id string) ([]string, error) {
	q := s.queries()
	r, err := q.GetRequest(ctx, id)
	if err != nil || r.State != Released && !taggedFailed(r) {
		return nil, err
	}
	rel, err := currentRelease(ctx, q, r)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	p, ok := s.publishPhase().(ArtifactPublisher)
	if err != nil || !ok || rel.ReleaseSha == nil || rel.Stage != StageDeploying || deploymentSettled(rel) {
		return nil, err
	}
	if err := laterRelease(ctx, q, r, rel, "PUBLISH"); err != nil {
		return nil, err
	}
	missing, err := p.MissingArtifacts(ctx, r, rel)
	if err != nil {
		return nil, &Problem{Status: http.StatusServiceUnavailable, Message: clip(fmt.Sprintf("Release request %s is past its publish phase (%s), and whether qits-artifacts holds all it published is not known now, so nothing is published again; ask again later: %v", r.QualifiedID, rel.Stage, err))}
	}
	return missing, nil
}

// deployMissedImage is how the detail of a deployment starts that failed since
// the registry did not hold its image: the status of qits-deployments.
const deployMissedImage = "IMAGE_MISSING"

// imageStillMissing refuses to deploy a release again whose deployment missed
// its image while qits-artifacts still does not hold an image of the release:
// the deployment could only fail again, and the PUBLISH rerun, which publishes
// the image, deploys it too (qits-5285). The registry is asked for no other
// failure, and when it does not answer the deployment itself decides. It is
// asked outside every transaction. A later release is refused first: the
// PUBLISH rerun is refused then too.
func (s *Service) imageStillMissing(ctx context.Context, id string) error {
	q := s.queries()
	r, rel, err := rerunTarget(ctx, q, id, "DEPLOY")
	p, ok := s.publishPhase().(ArtifactPublisher)
	if err != nil || !ok || rel.Stage != StageDeploying || text(rel.DeployState) != PhaseFailed || !strings.HasPrefix(text(rel.DeployDetail), deployMissedImage) {
		return err
	}
	if err := laterRelease(ctx, q, r, rel, "DEPLOY"); err != nil {
		return err
	}
	missing, err := p.MissingArtifacts(ctx, r, rel)
	if err != nil {
		s.log().Info("whether an image is still missing is not known; the version is deployed again", "request", r.QualifiedID, "error", err)
		return nil
	}
	missing = slices.DeleteFunc(slices.Clone(missing), func(what string) bool { return !strings.HasPrefix(what, "docker ") })
	if len(missing) == 0 {
		return nil
	}
	return &Problem{Status: http.StatusConflict, Message: clip(fmt.Sprintf("Release request %s is not deployed again: qits-artifacts still does not hold %s, so its deployment would fail again. Rerun its PUBLISH phase: that publishes what is missing at %s and then deploys it.",
		r.QualifiedID, strings.Join(missing, "; "), rel.Version))}
}

// deployFailed says what can be done about a release whose deployment failed.
func deployFailed(rel ReleaseView) string {
	if strings.HasPrefix(text(rel.DeployDetail), deployMissedImage) {
		return "deploy failed, its image is missing. Rerun PUBLISH or open a successor to supersede it."
	}
	return "deploy failed. Rerun DEPLOY or open a successor to supersede it."
}

// laterRelease refuses to run phase of rel again, PUBLISH or DEPLOY, when its
// repository released a later version since.
func laterRelease(ctx context.Context, q *store.Queries, r store.ReleaseRequest, rel store.ReleaseRelease, phase string) error {
	later, err := q.GetLaterRelease(ctx, store.GetLaterReleaseParams{RepoID: r.RepoID, RequestID: r.ID, TaggedAt: rel.TaggedAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if phase == "DEPLOY" {
		return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is not deployed again: %s released %s after its %s, and the older version would take its place.",
			r.QualifiedID, later.QualifiedID, later.Version, rel.Version)}
	}
	return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is past its publish phase (%s), and %s released %s after its %s: the older version is not published and deployed again.",
		r.QualifiedID, rel.Stage, later.QualifiedID, later.Version, rel.Version)}
}

// retryRelease tries the release of a FAILED request again at once, at the
// same fold, when it failed before its tag (qits-3966: a release commit
// step a platform fault killed left no door but a new request). The
// request goes back to READY, where it stood before the release commit,
// and its release row is driven again: a FAILED row goes back to PLANNED.
// The gates are not decided again here; the release checks every one of
// them again under the lock before it tags, as the first attempt did.
//
// No version is minted twice: the row keeps the commit it was about to tag
// (tagging_sha), and a tag of its name that is out on exactly that commit
// is adopted at its version; else the next stamp is a version later than
// the one that failed, whose tag is not out.
func (s *Service) retryRelease(ctx context.Context, q *store.Queries, r store.ReleaseRequest, c Caller, box *outbox) error {
	refuse := func(why string) error {
		return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s has not released, so there is no version to publish, and its release cannot be tried again: %s.", r.QualifiedID, why)}
	}
	if r.MergedSha == nil {
		return refuse("nothing is folded")
	}
	rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: r.ID, FoldSha: *r.MergedSha})
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("its fold " + short(*r.MergedSha) + " has no release; it failed before its release was planned, so its fold or its gates are what to look at")
	}
	if err != nil {
		return err
	}
	if rel.ReleaseSha != nil || rel.TaggedAt != nil || !slices.Contains([]string{StagePlanned, StageCutting, StageFailed, StageSuperseded}, rel.Stage) {
		return refuse("its release is " + rel.Stage)
	}
	from := rel.Stage
	if rel.Stage == StageFailed || rel.Stage == StageSuperseded {
		rel.Stage = StagePlanned
	}
	rel.Failure, rel.DueAt = nil, nil
	rel.Detail = ptr(clip("Tried again, as " + c.Principal + " asked, after: " + text(rel.Detail)))
	if err := s.saveRelease(ctx, q, from, rel); err != nil {
		return err
	}
	if err := s.setRequestRelease(ctx, q, r, r.Version, false); err != nil {
		return err
	}
	if err := q.InsertRerun(ctx, store.InsertRerunParams{RequestID: r.ID, Phase: "RELEASE", At: now()}); err != nil {
		return err
	}
	after := r
	after.State, after.Detail, after.Retryable = Ready, nil, false
	return s.moveState(ctx, q, r, after, box)
}

// holdable says whether a request in state may change its deploy hold
// (Java ReleaseRequests.setDeployHold: PENDING, READY, REJECTED,
// CONFLICTED): an open request that has not released. Java's PENDING is
// QUEUED, PENDING and FOLDED here.
func holdable(r store.ReleaseRequest) bool { return isOpen(r) }

// SetDeployHold holds or releases the request's deploy (Java
// ReleaseRequests.setDeployHold): idempotent, and only before the request
// releases. The reason is one line of at most 120 characters. The delivery
// desk states one with every hold (qits-5515): a new desk learns from the
// request why it is held.
func (s *Service) SetDeployHold(ctx context.Context, repoID, ref string, hold *bool, reason string, c Caller) (View, error) {
	if hold == nil {
		return View{}, &Problem{Status: http.StatusBadRequest, Message: "hold is required: true holds the deploy, false releases it."}
	}
	reason = strings.TrimSpace(reason)
	if strings.ContainsAny(reason, "\r\n") || utf8.RuneCountInString(reason) > maxDeployHoldReason {
		return View{}, &Problem{Status: http.StatusBadRequest, Message: "The reason is one line of at most 120 characters."}
	}
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), ruleHold, r, ""); err != nil {
		return View{}, err
	}
	if *hold && reason == "" && c.desk() {
		return View{}, &Problem{Status: http.StatusBadRequest, Message: "The delivery desk states why it holds a deploy: send a reason, such as the id of the ticket that explains it."}
	}
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !holdable(r) {
			return &Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is already %s: a deploy hold must be set before the request releases.", r.QualifiedID, r.State)}
		}
		if r.DeployHold == *hold && (!*hold || text(r.DeployHoldReason) == reason) {
			return nil
		}
		var by, agent, why *string
		var at *time.Time
		if *hold {
			by, agent, at = ptr(c.Principal), c.agentID(), ptr(now())
			if reason != "" {
				why = &reason
			}
		}
		n, err := q.SetDeployHoldFrom(ctx, store.SetDeployHoldFromParams{ID: r.ID, DeployHold: *hold, DeployHoldBy: by, DeployHoldByAgentID: agent, DeployHoldAt: at,
			DeployHoldReason: why, FromState: r.State})
		if err == nil && n == 0 {
			err = errMoved
		}
		return err
	})
	if errors.Is(err, errMoved) {
		err = &Problem{Status: http.StatusConflict, Message: "The request moved while it was read; ask again."}
	}
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// ArtifactsView is Java's ReleaseArtifactsDto: what a request's release
// declares, at its version.
type ArtifactsView = apigen.ReleaseArtifactsDto

// ArtifactView is one artifact of ArtifactsView.
type ArtifactView = apigen.ReleaseArtifactDto

// Artifacts answers what the request's release declares (Java
// ReleaseRequests.artifacts): "Not released yet" before the tag; then the
// plan's artifacts at the version (a Go module at its Go version), and
// whether the tag deploys.
func (s *Service) Artifacts(ctx context.Context, repoID, ref string) (ArtifactsView, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return ArtifactsView{}, err
	}
	out := ArtifactsView{Artifacts: []ArtifactView{}, Version: nil, ReleasedSha: nil, Deployable: false, Detail: nil}
	rel, err := currentRelease(ctx, s.queries(), r)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (rel.ReleaseSha == nil || r.Version == nil) {
		out.Detail = ptr("Not released yet")
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Version, out.ReleasedSha, out.Deployable = &rel.Version, rel.ReleaseSha, rel.Application != nil
	for _, a := range planOf(rel).Artifacts {
		v := rel.Version
		if a.Type == "go" && rel.GoVersion != nil {
			v = *rel.GoVersion
		}
		out.Artifacts = append(out.Artifacts, ArtifactView{Type: a.Type, Name: a.Name, Version: v})
	}
	return out, nil
}

// RerunAutomations owes every FAILED automation of the request's current
// fold a run again, as Regenerate owes one kind (a QA rerun, qits-4060): a
// kind refused before any step ran (a dependency bump whose change list the
// service refuses) left no build to run again, and is asked again here. A
// row whose run step was owed a BuildKit builder (qits-3750) stays FAILED:
// running it again cannot help, the fold is waived instead. A waived fold
// is left as it is. The rows are written under the repository's lock; the
// gates are read again at once, so a REJECTED request waits for the
// automations again. It answers how many rows it asked again: none when no
// automation failed, which changes nothing.
func (s *Service) RerunAutomations(ctx context.Context, repoID, ref string, c Caller) (int, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return 0, err
	}
	if err := c.admitRequest(ctx, s.queries(), ruleRerun, r, ""); err != nil {
		return 0, err
	}
	var again []store.ReleaseAutomation
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		// The automations drive rows of a request in a gate state only; a
		// row asked again on another is superseded at once.
		if cur.MergedSha == nil || !slices.Contains(GateStates, cur.State) {
			return nil
		}
		sha := *cur.MergedSha
		if _, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: cur.ID, MergedSha: sha}); err == nil {
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: cur.ID, Sha: sha})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.State != automations.Failed || owedBuildkit(row.Failure) {
				continue
			}
			a, err := q.RequestAutomationAgain(ctx, store.RequestAutomationAgainParams{ID: row.ID, Detail: "asked again by " + c.name(), At: now()})
			if err != nil {
				return err
			}
			again = append(again, a)
		}
		return nil
	})
	if err != nil || len(again) == 0 {
		return 0, err
	}
	if s.KickAutomations != nil {
		s.KickAutomations()
	}
	if err := s.Evaluate(ctx, r.ID); err != nil && !errors.Is(err, ErrGithost) {
		return len(again), err
	}
	return len(again), nil
}
