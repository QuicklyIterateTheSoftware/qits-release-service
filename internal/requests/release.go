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
	"qits.wohlben.eu/qits-release-service/internal/pglock"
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
	StageCutting    = "CUTTING"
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
	TagList(ctx context.Context, repoID string) ([]githost.Tag, error)
	Log(ctx context.Context, repoID, tip, base string) (githost.Log, error)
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

// errMoved means a release row or its request is no longer where the
// writer read it: another driver moved it. The write is not made, and the
// writer does nothing more.
var errMoved = errors.New("the release moved under its driver")

// ReleasePass drives every release one step: it plans the release of each
// READY fold that has none, and moves each live release on. One pass runs
// at a time across replicas (an advisory lock); a pass that finds one
// running leaves the work to it. A release whose githost does not answer
// waits for a later pass; only a database failure ends the pass.
func (s *Service) ReleasePass(ctx context.Context) error {
	if s.Releases == nil {
		return nil
	}
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "release-pass")
	if err != nil || !ok {
		return err
	}
	defer unlock()
	q := s.queries()
	ready, err := q.ListReadyWithoutRelease(ctx)
	if err != nil {
		return err
	}
	for _, r := range ready {
		if err := s.planRelease(ctx, r); err != nil && !errors.Is(err, errMoved) {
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
		if err := s.drive(ctx, rel.RequestID, rel.FoldSha); err != nil {
			return err
		}
	}
	return nil
}

// drive moves the release of a request's fold on, stage after stage, until
// it waits: after an approval the release goes on at once. One driver per
// request at a time, across replicas: a release another driver holds is
// left to it. The row is read again under the lock, never trusted from a
// listing.
func (s *Service) drive(ctx context.Context, requestID, fold string) error {
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "release:"+requestID)
	if err != nil || !ok {
		return err
	}
	defer unlock()
	q := s.queries()
	rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: requestID, FoldSha: fold})
	if err != nil {
		return err
	}
	for range 8 {
		err := s.advance(ctx, rel)
		if errors.Is(err, errMoved) {
			s.log().Info("a release moved under its driver; it is left where it is", "request", requestID)
			return nil
		}
		if err != nil {
			return err
		}
		next, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: requestID, FoldSha: fold})
		if err != nil {
			return err
		}
		if next.Stage == rel.Stage && next.Attempts == rel.Attempts || next.Stage == StageFailed || next.DueAt != nil && next.DueAt.After(now()) {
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
		if err := s.saveRelease(ctx, q, stage, rel); err != nil {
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
	case StagePlanned, StageCutting, StageFailed:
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

// What the githost holds under a release's tag name.
const (
	tagAbsent = iota
	tagOurs
	tagForeign
)

// tag makes the release commit and cuts the tag in two steps, each under
// the repository's lock and with every check made again in its own
// transaction: that the request is READY (or FAILED, for a retry) at
// exactly this fold, that every gate passed on it, that main has not moved
// since the fold took it, and that no other release of the repository is
// under way.
//
// First the version is stamped and stored (CUTTING), before anything
// leaves the service. Then the commit and the tag are made and the request
// is RELEASED. A driver that stopped between the two finds the stored
// version: a tag of that name on this release's own commit is adopted, as
// the release it is (Java: once the tag exists, nothing after it may
// pretend it does not); a tag on another commit is never moved, and a new
// version is stamped instead.
func (s *Service) tag(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	if rel.Stage == StageFailed && r.State != Failed {
		return nil
	}
	restamp := false
	if rel.Attempts > 0 {
		held, sha, err := s.ownTag(ctx, r, rel)
		switch {
		case err != nil:
			return s.waitRelease(ctx, rel, "The githost did not answer whether the tag "+rel.Tag+" is out: "+err.Error())
		case held == tagOurs:
			return s.tagged(ctx, rel, sha)
		case held == tagForeign:
			restamp = true
		}
	}
	mainHead, err := s.Githost.Branch(ctx, r.RepoID, r.MainBranch)
	if err != nil {
		return s.waitRelease(ctx, rel, "The githost did not answer where main stands: "+err.Error())
	}
	for stamps := 0; ; {
		if rel.Stage != StageCutting || restamp {
			if stamps == releaseAttempts {
				return s.failRelease(ctx, rel, fmt.Sprintf("every one of %d stamped versions was already tagged", releaseAttempts), true)
			}
			stamps++
			refusal, retryable, err := s.stamp(ctx, &rel, mainHead.SHA)
			if err != nil || refusal != "" {
				if err == nil {
					err = s.failRelease(ctx, rel, refusal, retryable)
				}
				return err
			}
			if rel.Stage != StageCutting {
				return nil
			}
		}
		// A name another commit holds: someone released this second. A
		// new version is stamped (at most releaseAttempts); the tag that
		// is out is never moved.
		taken, err := s.cut(ctx, rel, mainHead.SHA)
		if err != nil || !taken {
			return err
		}
		restamp = true
	}
}

// stamp checks that rel may release now and stores its version, CUTTING.
// A release that waits or was superseded is saved as such, with no
// refusal.
func (s *Service) stamp(ctx context.Context, rel *store.ReleaseRelease, mainHead string) (refusal string, retryable bool, err error) {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return "", false, err
	}
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, why, err := s.checked(ctx, q, rel, mainHead)
		if err != nil || why != "" {
			refusal, retryable = why, true
			return err
		}
		if wait, err := s.releaseInFlight(ctx, q, cur); err != nil || wait != "" {
			if wait != "" {
				from := rel.Stage
				rel.Detail, rel.DueAt = ptr(wait), ptr(now().Add(releaseRetry))
				return s.saveRelease(ctx, q, from, *rel)
			}
			return err
		}
		in := release.Input{RepoID: cur.RepoID, QualifiedID: cur.QualifiedID, FoldSha: rel.FoldSha, At: now()}
		if rel.Attempts > 0 || rel.Stage == StageFailed {
			in.At = laterThan(rel.Version, now())
		}
		fresh, err := release.Make(ctx, s.Releases, in)
		switch {
		case errors.Is(err, release.ErrRead):
			refusal, retryable = "the githost could not be read: "+err.Error(), true
			return nil
		case err != nil:
			refusal = err.Error()
			return nil
		case !sameEdits(planOf(*rel), fresh) && rel.Attempts == 0 && rel.Stage == StagePlanned:
			refusal = "the fold's manifests read differently than when the release was planned"
			return nil
		}
		from := rel.Stage
		rel.Stage, rel.Attempts, rel.Detail, rel.DueAt = StageCutting, rel.Attempts+1, nil, nil
		rel.Version, rel.Tag, rel.GoVersion = fresh.Version, fresh.Tag, ptr(fresh.GoVersion)
		rel.Plan, _ = json.Marshal(fresh)
		return s.saveRelease(ctx, q, from, *rel)
	})
	return refusal, retryable, err
}

// checked reads the request in q and says why rel may not release now; ""
// lets it. A request that moved to another fold supersedes rel (saved).
func (s *Service) checked(ctx context.Context, q *store.Queries, rel *store.ReleaseRelease, mainHead string) (store.ReleaseRequest, string, error) {
	cur, err := q.GetRequest(ctx, rel.RequestID)
	if err != nil {
		return cur, "", err
	}
	if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha {
		from := rel.Stage
		rel.Stage, rel.Detail = StageSuperseded, ptr("The request moved to another fold before the tag.")
		return cur, "", s.saveRelease(ctx, q, from, *rel)
	}
	why, err := s.bound(ctx, q, cur, *rel, mainHead)
	return cur, why, err
}

// cut writes the release commit and the tag of a CUTTING release, after
// checking again, and makes the request RELEASED. taken: another commit
// holds the tag's name, and nothing was recorded.
func (s *Service) cut(ctx context.Context, rel store.ReleaseRelease, mainHead string) (taken bool, err error) {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return false, err
	}
	var box outbox
	var refusal string
	var retryable, released bool
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, why, err := s.checked(ctx, q, &rel, mainHead)
		if err != nil || why != "" || rel.Stage == StageSuperseded {
			refusal, retryable = why, true
			return err
		}
		p, why, again := s.stamped(ctx, cur, rel)
		if why != "" {
			refusal, retryable = why, again
			return nil
		}
		commit, why, again := s.commit(ctx, cur, rel, p)
		if why != "" {
			refusal, retryable = why, again
			return nil
		}
		_, err = s.Releases.CreateTag(ctx, cur.RepoID, githost.NewTag{Name: rel.Tag, SHA: commit, Message: p.Message,
			Author: releaseAuthor, ProjectID: cur.ProjectID, RepoName: text(cur.RepoName)})
		if errors.Is(err, githost.ErrTagExists) {
			held, sha, rerr := s.ownTag(ctx, cur, rel)
			switch {
			case rerr != nil:
				refusal, retryable = "the githost did not answer whose the tag "+rel.Tag+" is: "+rerr.Error(), true
				return nil
			case held != tagOurs:
				taken = true
				return nil
			}
			commit, err = sha, nil
		}
		if err != nil {
			refusal, retryable = "the githost did not cut the tag: "+err.Error(), true
			return nil
		}
		released = true
		return s.release(ctx, q, cur, rel, commit, &box)
	})
	if err != nil || taken {
		return taken, err
	}
	if refusal != "" {
		return false, s.failRelease(ctx, rel, refusal, retryable)
	}
	box.send(ctx)
	if released {
		s.announceTagged(ctx, rel.RequestID, rel.FoldSha)
	}
	return false, nil
}

// stamped is the plan rel stored its version for, made again from the
// fold at the moment the version names, with the content to commit (the
// stored plan keeps only each edit's size and hash). It must be the stored
// plan exactly; why says why not, again whether a later pass may try.
func (s *Service) stamped(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (release.Plan, string, bool) {
	at, ok := release.TimeOf(rel.Version)
	if !ok {
		return release.Plan{}, "the stored version " + rel.Version + " is no release version", false
	}
	p, err := release.Make(ctx, s.Releases, release.Input{RepoID: r.RepoID, QualifiedID: r.QualifiedID, FoldSha: rel.FoldSha, At: at})
	switch {
	case errors.Is(err, release.ErrRead):
		return p, "the githost could not be read: " + err.Error(), true
	case err != nil:
		return p, err.Error(), false
	case p.Version != rel.Version || p.Tag != rel.Tag || !slices.Equal(p.Edits, planOf(rel).Edits):
		return p, "the fold's manifests read differently than when the version " + rel.Version + " was stamped", false
	}
	return p, "", false
}

// release records in q that cur's release rel is out at commit: the
// request RELEASED with the version, the row TAGGED.
func (s *Service) release(ctx context.Context, q *store.Queries, cur store.ReleaseRequest, rel store.ReleaseRelease, commit string, box *outbox) error {
	if cur.State != Ready && cur.State != Failed {
		return errMoved
	}
	if err := s.setRequestRelease(ctx, q, cur, &rel.Version, false); err != nil {
		return err
	}
	after := cur
	after.State, after.Detail, after.Version, after.Retryable = Released, nil, &rel.Version, false
	if err := s.moveState(ctx, q, cur, after, box); err != nil {
		return err
	}
	from := rel.Stage
	rel.Stage, rel.ReleaseSha, rel.TaggedAt, rel.Detail, rel.DueAt = StageTagged, &commit, ptr(now()), nil, nil
	return s.saveRelease(ctx, q, from, rel)
}

// tagged adopts the tag this release already cut, found by a driver that
// stopped before it recorded it.
func (s *Service) tagged(ctx context.Context, rel store.ReleaseRelease, commit string) error {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return err
	}
	var box outbox
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha {
			// The tag is out and the request moved on: it is not undone,
			// and not taken for the new fold. A person decides.
			from := rel.Stage
			rel.Detail = ptr("The tag " + rel.Tag + " of this release is out, and the request moved to another fold since.")
			return s.saveRelease(ctx, q, from, rel)
		}
		return s.release(ctx, q, cur, rel, commit, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	s.announceTagged(ctx, rel.RequestID, rel.FoldSha)
	return nil
}

// ownTag says what the githost holds under rel's tag name: nothing, this
// release's own commit (its SHA), or another commit. Its own commit is the
// fold itself when the plan edits nothing, else the one commit on the fold
// whose message and files are exactly the plan's, read back from the
// githost.
func (s *Service) ownTag(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (int, string, error) {
	tags, err := s.Releases.TagList(ctx, r.RepoID)
	if err != nil {
		return 0, "", err
	}
	i := slices.IndexFunc(tags, func(t githost.Tag) bool { return t.Name == rel.Tag })
	if i < 0 {
		return tagAbsent, "", nil
	}
	sha := tags[i].CommitSha
	p, why, _ := s.stamped(ctx, r, rel)
	if why != "" {
		return 0, "", errors.New(why)
	}
	ours, err := s.isOwnCommit(ctx, r, rel, p, sha)
	if err != nil {
		return 0, "", err
	}
	if ours {
		return tagOurs, sha, nil
	}
	return tagForeign, "", nil
}

// isOwnCommit says whether sha is the release commit of plan p on rel's
// fold: the fold when p edits nothing; else one commit whose one parent is
// the fold, whose message is p's, and whose changed files are p's, with
// p's content.
func (s *Service) isOwnCommit(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan, sha string) (bool, error) {
	if len(p.Edits) == 0 {
		return sha == rel.FoldSha, nil
	}
	log, err := s.Releases.Log(ctx, r.RepoID, sha, rel.FoldSha)
	if err != nil {
		return false, err
	}
	if log.Truncated || len(log.Commits) != 1 || log.Commits[0].Hash != sha ||
		!slices.Equal(log.Commits[0].Parents, []string{rel.FoldSha}) || strings.TrimSpace(log.Commits[0].Message) != strings.TrimSpace(p.Message) {
		return false, nil
	}
	changes, err := s.Githost.Changes(ctx, r.RepoID, sha, rel.FoldSha)
	if err != nil {
		return false, err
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
		return false, nil
	}
	for path, content := range p.Content() {
		got, err := s.Githost.File(ctx, r.RepoID, sha, path)
		if err != nil {
			return false, err
		}
		if got != content {
			return false, nil
		}
	}
	return true, nil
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

// releaseInFlight says what r waits for: another release of the
// repository that is cutting its tag or not finalized (Java
// inFlightReleasesOf). "" when none.
func (s *Service) releaseInFlight(ctx context.Context, q *store.Queries, r store.ReleaseRequest) (string, error) {
	others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: r.RepoID, ID: r.ID})
	if err != nil || len(others) == 0 {
		return "", err
	}
	return fmt.Sprintf("Waiting for %s (%s) to finalize", others[0].QualifiedID, text(others[0].Version)), nil
}

// commit writes the release commit: the plan's edits onto the fold, as one
// commit whose parent is the fold, while the fold branch stands at the
// fold or at this release's own earlier commit. A branch that already
// stands at this plan's own commit (a driver stopped after writing it) is
// taken as it is. Then it proves it: the branch stands at the commit, the
// commit's one parent is the fold, and it changes exactly the planned
// paths. A fold with no edit is tagged itself.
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
		ours, err := s.isOwnCommit(ctx, r, rel, p, head.SHA)
		if err != nil {
			return "", "the githost did not answer what the fold branch holds: " + err.Error(), true
		}
		if ours {
			return head.SHA, "", false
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

// announceTagged publishes SCMRelease for the tag a release just cut, as
// recorded.
func (s *Service) announceTagged(ctx context.Context, requestID, fold string) {
	q := s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return
	}
	rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: requestID, FoldSha: fold})
	if err != nil || rel.TaggedAt == nil {
		return
	}
	s.announceRelease(ctx, r, rel)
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
// it to the deploy gate once every artifact is published. A failed publish
// keeps the release TAGGED and the request RELEASED: the tag is out, so
// the release only goes forward (a PUBLISH rerun).
func (s *Service) publish(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	from := rel.Stage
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
			return s.saveRelease(ctx, s.queries(), from, rel)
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
	return s.saveRelease(ctx, s.queries(), from, rel)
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
		if rel.DeployState != nil && *rel.DeployState == PhaseFailed && !r.Retryable && r.State == Released {
			// The request stays RELEASED with the reason; a DEPLOY rerun
			// is the way on (Java).
			return s.setRequestRelease(ctx, s.queries(), r, r.Version, true)
		}
		return nil
	}
	from := rel.Stage
	rel.Stage = StageMerging
	if err := s.saveRelease(ctx, s.queries(), from, rel); err != nil {
		return err
	}
	return s.mergeToMain(ctx, r, rel)
}

// mergeToMain merges the tagged commit into main through the githost and
// finalizes the request (Java ReleaseFinalization.merge). A merge the
// githost does not make waits for a later pass. The merge is safe to ask
// twice: a commit main already holds merges as unchanged.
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
		from := rel.Stage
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
			return s.saveRelease(ctx, q, from, rel)
		}
		rel.Stage, rel.MergedSha, rel.MergedAt, rel.Detail, rel.DueAt = StageFinalized, &m.SHA, ptr(now()), nil, nil
		if err := s.saveRelease(ctx, q, from, rel); err != nil {
			return err
		}
		after := cur
		after.State, after.Detail = Finalized, nil
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// waitRelease keeps a release where it is, saying why, until a later pass.
func (s *Service) waitRelease(ctx context.Context, rel store.ReleaseRelease, why string) error {
	from := rel.Stage
	rel.Detail, rel.DueAt = ptr(clip(why)), ptr(now().Add(releaseRetry))
	return s.saveRelease(ctx, s.queries(), from, rel)
}

// failRelease ends a release attempt that did not tag: the release row is
// FAILED and the request FAILED with the reason. retryable lets a later
// pass try again at the same fold; a new fold re-arms the request anyway.
// A row that reached its tag never goes back: it is left as it is.
func (s *Service) failRelease(ctx context.Context, rel store.ReleaseRelease, why string, retryable bool) error {
	if rel.TaggedAt != nil || rel.ReleaseSha != nil || !slices.Contains([]string{StagePlanned, StageCutting, StageFailed}, rel.Stage) {
		s.log().Error("a release past its tag is not failed", "release", rel.ID, "stage", rel.Stage, "reason", why)
		return nil
	}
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
		from := rel.Stage
		rel.Stage, rel.Detail = StageFailed, ptr(clip(why))
		rel.DueAt = nil
		if retryable {
			rel.DueAt = ptr(now().Add(releaseRetry))
		}
		if err := s.saveRelease(ctx, q, from, rel); err != nil {
			return err
		}
		if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha || (cur.State != Ready && cur.State != Failed) {
			return nil
		}
		if err := s.setRequestRelease(ctx, q, cur, cur.Version, retryable); err != nil {
			return err
		}
		after := cur
		after.State, after.Detail = Failed, ptr(clip(why))
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// saveRelease writes rel while its row stands at stage from; errMoved when
// another driver moved it.
func (s *Service) saveRelease(ctx context.Context, q *store.Queries, from string, rel store.ReleaseRelease) error {
	n, err := q.SaveRelease(ctx, store.SaveReleaseParams{ID: rel.ID, Stage: rel.Stage, Version: rel.Version, GoVersion: rel.GoVersion,
		Tag: rel.Tag, Plan: rel.Plan, Attempts: rel.Attempts, ReleaseSha: rel.ReleaseSha, TaggedAt: rel.TaggedAt,
		PublishState: rel.PublishState, PublishDetail: rel.PublishDetail, DeployState: rel.DeployState, DeployDetail: rel.DeployDetail,
		MergedSha: rel.MergedSha, MergedAt: rel.MergedAt, Detail: rel.Detail, DueAt: rel.DueAt, UpdatedAt: now(), FromStage: from})
	if err == nil && n == 0 {
		err = errMoved
	}
	return err
}

// setRequestRelease writes the request's version and retryable while it
// stands in the state r was read in; errMoved when it moved.
func (s *Service) setRequestRelease(ctx context.Context, q *store.Queries, r store.ReleaseRequest, version *string, retryable bool) error {
	n, err := q.SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: r.ID, Version: version, Retryable: retryable, State: r.State})
	if err == nil && n == 0 {
		err = errMoved
	}
	return err
}

// moveState is saveState for the release: the request moves only from the
// state before was read in; errMoved when it moved.
func (s *Service) moveState(ctx context.Context, q *store.Queries, before, after store.ReleaseRequest, box *outbox) error {
	if before.State == after.State && text(before.Detail) == text(after.Detail) {
		return nil
	}
	after.UpdatedAt = now()
	n, err := q.SetRequestStateFrom(ctx, store.SetRequestStateFromParams{ID: after.ID, State: after.State, Detail: after.Detail,
		UpdatedAt: after.UpdatedAt, FromState: before.State})
	if err != nil {
		return err
	}
	if n == 0 {
		return errMoved
	}
	if before.State == after.State {
		return nil
	}
	return s.announceState(ctx, q, after, before.State, box)
}
