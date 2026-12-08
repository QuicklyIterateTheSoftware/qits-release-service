package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The release of a READY request (feature qits-3379), with Java's states:
// RELEASED once the tag is cut (publish and deploy are gates on it),
// FINALIZED once main holds the tag, FAILED when the release did not
// happen (retryable: a later pass tries again; a new fold re-arms it), and
// OBSOLETE for a red release a later one superseded.
const (
	Released  = "RELEASED"
	Finalized = "FINALIZED"
	Failed    = "FAILED"
	Obsolete  = "OBSOLETE"
)

// The modes and stages of a release row (release_release).
const (
	ModeShadow = "SHADOW"
	ModeReal   = "REAL"

	StagePlanned    = "PLANNED"
	StageTagged     = "TAGGED"
	StagePublishing = "PUBLISHING"
	StageDeploying  = "DEPLOYING"
	StageMerging    = "MERGING"
	StageFinalized  = "FINALIZED"
	StageFailed     = "FAILED"
	StageSuperseded = "SUPERSEDED"
)

// The gate states of the publish and deploy gates on a released request.
const (
	PhasePending = "PENDING"
	PhasePassed  = "PASSED"
	PhaseFailed  = "FAILED"
)

// The release's githost author: the service's own name, as Java names
// qits-projects.
var releaseAuthor = githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}

// ReleaseGithost is what a release asks the githost beyond the fold's
// reads: the fold's tree and tags, the release commit and the tag.
// *githost.Client is one.
type ReleaseGithost interface {
	release.Githost
	Commit(ctx context.Context, repoID string, c githost.CommitFiles) (githost.Committed, error)
	CreateTag(ctx context.Context, repoID string, t githost.NewTag) (string, error)
}

// PublishPhase runs a tagged release's publish phase on the request's
// volume and says how it stands: PhasePending while it runs, PhasePassed
// when every artifact is published, PhaseFailed with the reason. It is
// asked again on every pass until it is no longer pending.
type PublishPhase interface {
	Publish(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, plan release.Plan) (state, detail string, err error)
}

// PublishOwed is the stand-in until the publish phase runs on the volume:
// a release with an artifact to publish waits, saying so.
type PublishOwed struct{}

// Publish is pending, naming what is not built.
func (PublishOwed) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (string, string, error) {
	return PhasePending, "The publish phase on the request's volume is not built yet: nothing is published, and the release waits here.", nil
}

// Release timing.
const (
	// releaseAttempts is how often a taken tag is stamped again (Java ATTEMPTS).
	releaseAttempts = 3
	// releaseRetry is the wait before a waiting release is driven again.
	releaseRetry = 30 * time.Second
)

// Shadow says whether r releases in shadow: the service runs in shadow
// (ShadowRun, the event prefix is set), or the shadow trigger opened r. A
// shadow release plans and stops before the release commit.
func (s *Service) shadow(ctx context.Context, q *store.Queries, r store.ReleaseRequest) (bool, error) {
	if s.ShadowRun {
		return true, nil
	}
	return q.IsShadowMirror(ctx, &r.ID)
}

func (s *Service) publishPhase() PublishPhase {
	if s.Publish != nil {
		return s.Publish
	}
	return PublishOwed{}
}

// ReleasePass drives every release one step: it plans the release of each
// READY fold that has none, and moves each live release on. A release
// whose githost does not answer waits for a later pass; only a database
// failure ends the pass.
func (s *Service) ReleasePass(ctx context.Context) error {
	if s.Releases == nil {
		return nil
	}
	q := s.queries()
	ready, err := q.ListReadyWithoutRelease(ctx)
	if err != nil {
		return err
	}
	for _, r := range ready {
		if err := s.planRelease(ctx, r); err != nil {
			return err
		}
	}
	live, err := q.ListLiveReleases(ctx, now())
	if err != nil {
		return err
	}
	retry, err := q.ListReleasesToRetry(ctx, now())
	if err != nil {
		return err
	}
	for _, rel := range append(live, retry...) {
		if err := s.drive(ctx, rel); err != nil {
			return err
		}
	}
	return nil
}

// drive moves a release on, stage after stage, until it waits: after an
// approval the release goes on at once.
func (s *Service) drive(ctx context.Context, rel store.ReleaseRelease) error {
	for range 8 {
		if err := s.advance(ctx, rel); err != nil {
			return err
		}
		next, err := s.queries().GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: rel.RequestID, FoldSha: rel.FoldSha})
		if err != nil {
			return err
		}
		if next.Stage == rel.Stage || next.Stage == StageFailed || next.DueAt != nil && next.DueAt.After(now()) {
			return nil
		}
		rel = next
	}
	return nil
}

// planRelease decides the release of r's fold and stores it. A shadow
// release ends there.
func (s *Service) planRelease(ctx context.Context, r store.ReleaseRequest) error {
	q := s.queries()
	shadow, err := s.shadow(ctx, q, r)
	if err != nil {
		return err
	}
	in := release.Input{RepoID: r.RepoID, QualifiedID: r.QualifiedID, FoldSha: *r.MergedSha, At: now()}
	p, err := release.Make(ctx, s.Releases, in)
	if errors.Is(err, release.ErrRead) {
		s.log().Warn("a release could not be planned; the next pass tries again", "request", r.QualifiedID, "error", err)
		return nil
	}
	mode, stage, detail := ModeReal, StagePlanned, ""
	if shadow {
		mode = ModeShadow
		detail = shadowDetail(p)
	}
	if err != nil {
		stage, detail = StageFailed, clip(err.Error())
	}
	raw, _ := json.Marshal(p)
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: *r.MergedSha, Mode: mode, Stage: stage,
		Version: p.Version, GoVersion: ptr(p.GoVersion), Tag: p.Tag, Plan: raw, CreatedAt: now()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if detail != "" {
		rel.Detail = ptr(detail)
		if err := s.saveRelease(ctx, q, rel); err != nil {
			return err
		}
	}
	if stage == StageFailed {
		return s.failRelease(ctx, rel, "The release is refused: "+detail, false)
	}
	return nil
}

// shadowDetail says what a shadow release would have done.
func shadowDetail(p release.Plan) string {
	publish := 0
	for _, a := range p.Artifacts {
		if a.WouldPublish {
			publish++
		}
	}
	return fmt.Sprintf("Shadow run: stopped before the release commit. It would release %s (tag %s), commit %d manifest file(s), and publish %d of %d artifact(s).",
		p.Version, p.Tag, len(p.Edits), publish, len(p.Artifacts))
}

// advance moves one release on by its stage.
func (s *Service) advance(ctx context.Context, rel store.ReleaseRelease) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, rel.RequestID)
	if err != nil {
		return err
	}
	if rel.Mode != ModeReal {
		return nil
	}
	switch rel.Stage {
	case StagePlanned, StageFailed:
		return s.tag(ctx, r, rel)
	case StageTagged, StagePublishing:
		return s.publish(ctx, r, rel)
	case StageDeploying:
		return s.deploying(ctx, r, rel)
	case StageMerging:
		return s.mergeToMain(ctx, r, rel)
	}
	return nil
}

// planOf reads a row's stored plan.
func planOf(rel store.ReleaseRelease) release.Plan {
	var p release.Plan
	_ = json.Unmarshal(rel.Plan, &p)
	return p
}

// tag makes the release commit and cuts the tag, under the repository's
// lock, after checking again in the same transaction that the request is
// READY at exactly this fold, that every gate passed on it, that main has
// not moved since the fold took it, and that no other release of the
// repository is in flight. The request is RELEASED once the tag is cut.
func (s *Service) tag(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	if rel.Stage == StageFailed && r.State != Failed {
		return nil
	}
	mainHead, err := s.Githost.Branch(ctx, r.RepoID, r.MainBranch)
	if err != nil {
		return s.waitRelease(ctx, rel, "The githost did not answer where main stands: "+err.Error())
	}
	var box outbox
	var released *store.ReleaseRequest
	var refusal string
	var retryable bool
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha {
			rel.Stage, rel.Detail = StageSuperseded, ptr("The request moved to another fold before the tag.")
			return s.saveRelease(ctx, q, rel)
		}
		if why, err := s.bound(ctx, q, cur, rel, mainHead.SHA); err != nil || why != "" {
			refusal, retryable = why, true
			return err
		}
		if wait, err := s.releaseInFlight(ctx, q, cur); err != nil || wait != "" {
			if wait != "" {
				rel.Detail, rel.DueAt = ptr(wait), ptr(now().Add(releaseRetry))
				return s.saveRelease(ctx, q, rel)
			}
			return err
		}
		sha, version, why, again, err := s.cut(ctx, cur, &rel)
		if err != nil || why != "" {
			refusal, retryable = why, again
			return err
		}
		after := cur
		after.State, after.Detail, after.Version, after.Retryable = Released, nil, &version, false
		if err := q.SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: cur.ID, Version: &version, Retryable: false}); err != nil {
			return err
		}
		if err := s.saveState(ctx, q, cur, after, &box); err != nil {
			return err
		}
		rel.Stage, rel.ReleaseSha, rel.TaggedAt, rel.Detail, rel.DueAt = StageTagged, &sha, ptr(now()), nil, nil
		if err := s.saveRelease(ctx, q, rel); err != nil {
			return err
		}
		released = &after
		return nil
	})
	if err != nil {
		return err
	}
	if refusal != "" {
		return s.failRelease(ctx, rel, refusal, retryable)
	}
	box.send(ctx)
	if released != nil {
		s.announceRelease(ctx, *released, rel)
	}
	return nil
}

// bound says why r may not release rel's fold now: it is not READY (or
// FAILED for a retry), a gate did not pass on the fold, or main moved
// since the fold took it. "" lets it. r is at rel's fold.
func (s *Service) bound(ctx context.Context, q *store.Queries, r store.ReleaseRequest, rel store.ReleaseRelease, mainHead string) (string, error) {
	if r.State != Ready && r.State != Failed {
		return "the request is " + r.State + ", not READY", nil
	}
	v, err := verdictAt(ctx, q, r.ID, rel.FoldSha)
	if err != nil {
		return "", err
	}
	if v == nil || v.State != VerdictGreen {
		return "the build verdict of " + short(rel.FoldSha) + " is not GREEN", nil
	}
	for _, kind := range []string{KindAutomations, KindUpstream, KindBuild, KindApproval} {
		g, err := q.GetGate(ctx, store.GetGateParams{RequestID: r.ID, Sha: rel.FoldSha, Kind: kind})
		if errors.Is(err, pgx.ErrNoRows) {
			return "the " + kind + " gate of " + short(rel.FoldSha) + " is not read", nil
		}
		if err != nil {
			return "", err
		}
		if g.State != GatePassed && !(kind == KindUpstream && g.State == GateUnknown) {
			return "the " + kind + " gate of " + short(rel.FoldSha) + " is " + g.State, nil
		}
	}
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return "", err
	}
	for _, src := range sources {
		if src.Branch == r.MainBranch && (src.HeadSha == nil || *src.HeadSha != mainHead) {
			return "main moved since the fold took it; the request folds again", nil
		}
	}
	return "", nil
}

// releaseInFlight says what r waits for: another release of the repository that
// is not finalized (Java inFlightReleasesOf). "" when none.
func (s *Service) releaseInFlight(ctx context.Context, q *store.Queries, r store.ReleaseRequest) (string, error) {
	others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: r.RepoID, ID: r.ID})
	if err != nil || len(others) == 0 {
		return "", err
	}
	return fmt.Sprintf("Waiting for %s (%s) to finalize", others[0].QualifiedID, text(others[0].Version)), nil
}

// cut writes the release commit onto the fold branch and the tag. A taken
// tag stamps a new version, up to releaseAttempts times. why says why it
// did not happen; again whether a later pass may try.
func (s *Service) cut(ctx context.Context, r store.ReleaseRequest, rel *store.ReleaseRelease) (sha, version, why string, again bool, err error) {
	for {
		p := planOf(*rel)
		in := release.Input{RepoID: r.RepoID, QualifiedID: r.QualifiedID, FoldSha: rel.FoldSha, At: now()}
		if rel.Attempts > 0 || rel.Stage == StageFailed {
			in.At = laterThan(rel.Version, now())
		}
		fresh, err := release.Make(ctx, s.Releases, in)
		switch {
		case errors.Is(err, release.ErrRead):
			return "", "", "the githost could not be read: " + err.Error(), true, nil
		case err != nil:
			return "", "", err.Error(), false, nil
		case !sameEdits(p, fresh) && rel.Attempts == 0 && rel.Stage == StagePlanned:
			return "", "", "the fold's manifests read differently than when the release was planned", false, nil
		}
		rel.Attempts++
		rel.Version, rel.Tag, rel.GoVersion = fresh.Version, fresh.Tag, ptr(fresh.GoVersion)
		rel.Plan, _ = json.Marshal(fresh)
		commit, why, again := s.commit(ctx, r, *rel, fresh)
		if why != "" {
			return "", "", why, again, nil
		}
		rel.ReleaseSha = &commit
		_, err = s.Releases.CreateTag(ctx, r.RepoID, githost.NewTag{Name: fresh.Tag, SHA: commit, Message: fresh.Message,
			Author: releaseAuthor, ProjectID: r.ProjectID, RepoName: text(r.RepoName)})
		switch {
		case err == nil:
			return commit, fresh.Version, "", false, nil
		case errors.Is(err, githost.ErrTagExists) && rel.Attempts < releaseAttempts:
			continue
		case errors.Is(err, githost.ErrTagExists):
			return "", "", fmt.Sprintf("every one of %d stamped versions was already tagged", releaseAttempts), true, nil
		}
		return "", "", "the githost did not cut the tag: " + err.Error(), true, nil
	}
}

// commit writes the release commit: the plan's edits onto the fold, as one
// commit whose parent is the fold, while the fold branch stands at the
// fold or at this release's own earlier commit. Then it proves it: the
// branch stands at the commit, the commit's one parent is the fold, and it
// changes exactly the planned paths. A fold with no edit is tagged itself.
func (s *Service) commit(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan) (sha, why string, again bool) {
	if len(p.Edits) == 0 {
		return rel.FoldSha, "", false
	}
	head, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	if err != nil {
		return "", "the githost did not answer where the fold branch stands: " + err.Error(), true
	}
	expected := rel.FoldSha
	if head.SHA != rel.FoldSha {
		if !ownCommit(head, rel.FoldSha) {
			return "", "the fold branch moved past the gated fold " + short(rel.FoldSha) + ", so it is not released; the request re-gates on the new fold", true
		}
		expected = head.SHA
	}
	c, err := s.Releases.Commit(ctx, r.RepoID, githost.CommitFiles{Ref: "refs/heads/" + r.FoldBranch, Message: p.Message, Files: p.Content(),
		Author: releaseAuthor, ProjectID: r.ProjectID, RepoName: text(r.RepoName), Parent: rel.FoldSha, ExpectedOld: expected})
	if err != nil {
		return "", "the githost did not write the release commit: " + err.Error(), true
	}
	if c.Parent != rel.FoldSha {
		return "", "the githost wrote the release commit onto " + short(c.Parent) + ", not the fold", false
	}
	after, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	if err != nil {
		return "", "the githost did not answer where the release commit stands: " + err.Error(), true
	}
	if after.SHA != c.SHA || !slices.Equal(after.Parents, []string{rel.FoldSha}) {
		return "", "the fold branch does not stand at the release commit " + short(c.SHA) + " on the fold", true
	}
	changes, err := s.Githost.Changes(ctx, r.RepoID, c.SHA, rel.FoldSha)
	if err != nil {
		return "", "the githost did not list the release commit's changes: " + err.Error(), true
	}
	var paths, want []string
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
	}
	for _, e := range p.Edits {
		want = append(want, e.Path)
	}
	slices.Sort(paths)
	if changes.Truncated || !slices.Equal(paths, want) {
		return "", fmt.Sprintf("the release commit %s changes %v, and the release planned %v", short(c.SHA), paths, want), false
	}
	return c.SHA, "", false
}

// ownCommit says whether head is an earlier release commit of this fold:
// one parent, the fold, and a release( subject.
func ownCommit(head githost.Branch, fold string) bool {
	return slices.Equal(head.Parents, []string{fold}) && strings.HasPrefix(head.Message, "release(")
}

// sameEdits says whether two plans change the same files the same way
// apart from the version they stamp.
func sameEdits(a, b release.Plan) bool {
	if len(a.Edits) != len(b.Edits) {
		return false
	}
	for i := range a.Edits {
		if a.Edits[i].Path != b.Edits[i].Path {
			return false
		}
	}
	return true
}

// laterThan is at, or the next second whose stamp is not version, so a
// taken tag is never stamped again.
func laterThan(version string, at time.Time) time.Time {
	for release.Stamp(at) == version {
		at = at.Add(time.Second)
	}
	return at
}

// announceRelease publishes SCMRelease for a tag just cut.
func (s *Service) announceRelease(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) {
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	priority, err := s.priorityOf(ctx, r.ID)
	if err != nil {
		priority = DefaultPriority
	}
	e := events.Release{ProjectID: project, Repository: r.RepoID, RepositoryName: r.RepoName, Branch: r.FoldBranch,
		Version: rel.Version, CommitSha: text(rel.ReleaseSha), ReleaseRequestID: r.ID, OccurredAt: events.Instant(*rel.TaggedAt),
		Priority: priority, ReleaseRequestQualifiedID: r.QualifiedID}
	if r.DeployHold {
		e.DeployHold = ptr(true)
	}
	_ = s.Events.Publish(ctx, events.NameRelease, *rel.TaggedAt, e)
}

// priorityOf is the highest priority of the request's sources.
func (s *Service) priorityOf(ctx context.Context, id string) (string, error) {
	sources, err := s.queries().ListSources(ctx, id)
	if err != nil {
		return "", err
	}
	return priorityOfSources(sources), nil
}

// publish asks the publish phase how the tagged release stands, and moves
// it to the deploy gate once every artifact is published.
func (s *Service) publish(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	p := planOf(rel)
	state, detail := PhasePassed, "Nothing to publish: release.yml declares no artifact."
	if len(p.Artifacts) > 0 {
		var err error
		if state, detail, err = s.publishPhase().Publish(ctx, r, rel, p); err != nil {
			return err
		}
	}
	rel.PublishState, rel.PublishDetail = &state, ptr(clip(detail))
	switch state {
	case PhasePassed:
		deployments, deploys, err := s.deploys(ctx, r, rel)
		if err != nil {
			rel.Detail, rel.DueAt = ptr(clip("The githost did not answer whether the tag deploys: "+err.Error())), ptr(now().Add(releaseRetry))
			return s.saveRelease(ctx, s.queries(), rel)
		}
		rel.Stage, rel.Detail, rel.DueAt = StageMerging, nil, nil
		if deploys {
			app := applicationOf(deployments, r)
			if err := s.queries().SetReleaseApplication(ctx, store.SetReleaseApplicationParams{ID: rel.ID, Application: &app}); err != nil {
				return err
			}
			rel.Stage, rel.DeployState, rel.DeployDetail = StageDeploying, ptr(PhasePending), ptr("Waits for the deployment of "+app+" "+rel.Tag+".")
		}
	case PhaseFailed:
		rel.Detail = ptr(clip("The publish phase failed: " + detail))
	default:
		rel.Stage, rel.DueAt = StagePublishing, ptr(now().Add(releaseRetry))
	}
	return s.saveRelease(ctx, s.queries(), rel)
}

// deploys says whether the tag declares a deployment (Java: the deploy gate
// applies when .config/qits/deployments.yml exists at the tag).
func (s *Service) deploys(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (string, bool, error) {
	content, err := s.Githost.File(ctx, r.RepoID, "refs/tags/"+rel.Tag, ".config/qits/deployments.yml")
	if errors.Is(err, githost.ErrNotFound) {
		return "", false, nil
	}
	return content, err == nil, err
}

// deploying moves a release whose deployment verdict came in: LIVE merges
// it into main; FAILED leaves it RELEASED with the reason, retryable by a
// DEPLOY rerun (Java).
func (s *Service) deploying(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	if rel.DeployState == nil || *rel.DeployState != PhasePassed {
		if rel.DeployState != nil && *rel.DeployState == PhaseFailed && !r.Retryable {
			// The request stays RELEASED with the reason; a DEPLOY rerun
			// is the way on (Java).
			return s.queries().SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: r.ID, Version: r.Version, Retryable: true})
		}
		return nil
	}
	rel.Stage = StageMerging
	if err := s.saveRelease(ctx, s.queries(), rel); err != nil {
		return err
	}
	return s.mergeToMain(ctx, r, rel)
}

// mergeToMain merges the tagged commit into main through the githost and
// finalizes the request (Java ReleaseFinalization.merge). A merge the
// githost does not make waits for a later pass.
func (s *Service) mergeToMain(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	var box outbox
	err := s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.State != Released || rel.ReleaseSha == nil {
			return nil
		}
		target := "refs/heads/" + cur.MainBranch
		m, err := s.Githost.Merge(ctx, cur.RepoID, githost.Merge{Target: target, Sources: []string{*rel.ReleaseSha},
			Message: "Release " + rel.Tag + " is deployed; finalizing " + target, Author: releaseAuthor,
			ProjectID: cur.ProjectID, RepoName: text(cur.RepoName)})
		if err != nil || m.SHA == "" {
			why := fmt.Sprintf("the githost did not merge %s into main (%s)", rel.Tag, m.Outcome)
			if err != nil {
				why = "the githost did not merge " + rel.Tag + " into main: " + err.Error()
			}
			rel.Detail, rel.DueAt = ptr(clip(why)), ptr(now().Add(releaseRetry))
			return s.saveRelease(ctx, q, rel)
		}
		rel.Stage, rel.MergedSha, rel.MergedAt, rel.Detail, rel.DueAt = StageFinalized, &m.SHA, ptr(now()), nil, nil
		if err := s.saveRelease(ctx, q, rel); err != nil {
			return err
		}
		after := cur
		after.State, after.Detail = Finalized, nil
		return s.saveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// waitRelease keeps a release where it is, saying why, until a later pass.
func (s *Service) waitRelease(ctx context.Context, rel store.ReleaseRelease, why string) error {
	rel.Detail, rel.DueAt = ptr(clip(why)), ptr(now().Add(releaseRetry))
	return s.saveRelease(ctx, s.queries(), rel)
}

// failRelease ends a release attempt that did not tag: the release row is
// FAILED and the request FAILED with the reason. retryable lets a later
// pass try again at the same fold; a new fold re-arms the request anyway.
func (s *Service) failRelease(ctx context.Context, rel store.ReleaseRelease, why string, retryable bool) error {
	var box outbox
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return err
	}
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		rel.Stage, rel.Detail = StageFailed, ptr(clip(why))
		rel.DueAt = nil
		if retryable {
			rel.DueAt = ptr(now().Add(releaseRetry))
		}
		if err := s.saveRelease(ctx, q, rel); err != nil {
			return err
		}
		if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha || (cur.State != Ready && cur.State != Failed) {
			return nil
		}
		if err := q.SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: cur.ID, Version: cur.Version, Retryable: retryable}); err != nil {
			return err
		}
		after := cur
		after.State, after.Detail = Failed, ptr(clip(why))
		return s.saveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

func (s *Service) saveRelease(ctx context.Context, q *store.Queries, rel store.ReleaseRelease) error {
	return q.SaveRelease(ctx, store.SaveReleaseParams{ID: rel.ID, Stage: rel.Stage, Version: rel.Version, GoVersion: rel.GoVersion,
		Tag: rel.Tag, Plan: rel.Plan, Attempts: rel.Attempts, ReleaseSha: rel.ReleaseSha, TaggedAt: rel.TaggedAt,
		PublishState: rel.PublishState, PublishDetail: rel.PublishDetail, DeployState: rel.DeployState, DeployDetail: rel.DeployDetail,
		MergedSha: rel.MergedSha, MergedAt: rel.MergedAt, Detail: rel.Detail, DueAt: rel.DueAt, UpdatedAt: now()})
}
