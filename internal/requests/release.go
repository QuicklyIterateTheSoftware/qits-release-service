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
	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/publish"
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

// The mode and stages of a release row (release_release).
const (
	ModeReal = "REAL"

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
	// PhaseBlocked: the publish phase cannot run what the release declares
	// (an image, a link: entry); the reason is on the request.
	PhaseBlocked = "BLOCKED"
	// PhaseSkipped: the release is not deployed on purpose; the reason is its
	// deploy detail. Only a deployment is skipped.
	PhaseSkipped = "SKIPPED"
)

// The release's githost author: the service's own name, as Java names
// qits-projects.
var releaseAuthor = release.Author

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
// when every artifact is published (with what it published), PhaseFailed
// or PhaseBlocked with the reason. It is asked again on every pass until
// it passed or failed.
type PublishPhase interface {
	Publish(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, plan release.Plan) (PublishOutcome, error)
}

// PublishOutcome is how a release's publish phase stands.
type PublishOutcome struct {
	State, Detail string
	// Published are the release's artifacts once it passed.
	Published []publish.Published
}

// ReleaseCommitter makes a CUTTING release's commit in the request's
// object store and pushes it to the fold branch (qits-3545, the pipeline
// runner): PhasePending while it runs, PhasePassed once the fold branch
// should stand at it, PhaseFailed with the reason. It is asked again on
// every pass until it passed or failed. Without one, the githost's commits
// API writes the commit.
type ReleaseCommitter interface {
	CommitRelease(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (CommitOutcome, error)
}

// CommitOutcome is how a release commit step stands.
type CommitOutcome struct {
	State, Detail string
}

// PublishOwed is the stand-in when no publish phase runs (a service with no
// standing checkout): a release with an artifact to publish waits, saying so.
type PublishOwed struct{}

// Publish is pending, naming what is not there.
func (PublishOwed) Publish(context.Context, store.ReleaseRequest, store.ReleaseRelease, release.Plan) (PublishOutcome, error) {
	return PublishOutcome{State: PhasePending, Detail: "No publish phase runs in this service: nothing is published, and the release waits here."}, nil
}

// Release timing.
const (
	// releaseAttempts is how often a taken tag is stamped again (Java ATTEMPTS).
	releaseAttempts = 3
	// releaseRetry is the wait before a waiting release is driven again.
	releaseRetry = 30 * time.Second
)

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
	// One request's failure never stops the pass for the others: it is
	// logged with the request, and the next pass tries it again.
	var errs []error
	for _, r := range ready {
		if err := s.planRelease(ctx, r); err != nil && !errors.Is(err, errMoved) {
			if ctx.Err() != nil {
				return err
			}
			s.log().Error("a release could not be planned; the next pass tries again", "request", r.QualifiedID, "error", err)
			errs = append(errs, err)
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
			if ctx.Err() != nil {
				return err
			}
			s.log().Error("a release could not be driven; the next pass tries again", "request", rel.RequestID, "error", err)
			errs = append(errs, err)
		}
	}
	stopped, err := q.ListReadyWithStoppedRelease(ctx)
	if err != nil {
		return err
	}
	for _, r := range stopped {
		if err := s.noteStoppedRelease(ctx, r); err != nil && !errors.Is(err, errMoved) {
			if ctx.Err() != nil {
				return err
			}
			s.log().Error("a stopped release's detail could not be recorded; the next pass tries again", "request", r.QualifiedID, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isStoppedRelease reports whether rel is in a terminal or refused stage that
// neither ListLiveReleases nor ListReleasesToRetry will drive again for a
// READY request at rel.FoldSha (qits-5794).
func isStoppedRelease(rel store.ReleaseRelease) bool {
	postTag := rel.ReleaseSha != nil || rel.TaggedAt != nil
	switch rel.Stage {
	case StageFailed:
		return text(rel.Failure) == FailureRefused || postTag
	case StageSuperseded, StageFinalized:
		return postTag
	default:
		return false
	}
}

// stoppedReleaseDetail is the reason a stopped release row gives for not
// going on.
func stoppedReleaseDetail(rel store.ReleaseRelease) string {
	for _, d := range []*string{rel.Detail, rel.PublishDetail, rel.DeployDetail} {
		if d != nil && *d != "" {
			return clip(*d)
		}
	}
	return fmt.Sprintf("The release of %s stopped (%s) and will not run automatically.", short(rel.FoldSha), rel.Stage)
}

// noteStoppedRelease ensures a READY request whose current fold's release
// cannot go on records why in release_request.detail (qits-5794).
func (s *Service) noteStoppedRelease(ctx context.Context, r store.ReleaseRequest) error {
	var box outbox
	err := s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.State != Ready || cur.MergedSha == nil {
			return nil
		}
		rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: cur.ID, FoldSha: *cur.MergedSha})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isStoppedRelease(rel) {
			return nil
		}
		after := cur
		after.Detail = ptr(stoppedReleaseDetail(rel))
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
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
		if next.Stage == rel.Stage && next.Attempts == rel.Attempts || next.Stage == StageFailed ||
			next.Stage == StageCutting && next.TaggingSha == nil && text(next.Detail) != "" ||
			next.Stage == StagePublishing && text(next.PublishState) == PhasePending ||
			next.DueAt != nil && next.DueAt.After(now()) {
			return nil
		}
		rel = next
	}
	return nil
}

// planRelease decides the release of r's fold and stores it.
func (s *Service) planRelease(ctx context.Context, r store.ReleaseRequest) error {
	q := s.queries()
	in := release.Input{RepoID: r.RepoID, RepoName: repoName(r), QualifiedID: r.QualifiedID, FoldSha: *r.MergedSha, At: s.stampedAt()}
	p, err := release.Make(ctx, s.Releases, in)
	if errors.Is(err, release.ErrRead) {
		s.log().Warn("a release could not be planned; the next pass tries again", "request", r.QualifiedID, "error", err)
		return nil
	}
	stage, detail := StagePlanned, ""
	if err != nil {
		stage, detail = StageFailed, clip(err.Error())
	}
	raw, _ := json.Marshal(p)
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: *r.MergedSha, Mode: ModeReal, Stage: stage,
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
		return s.failRelease(ctx, rel, halt{"The release is refused: " + detail, false, FailureRefused})
	}
	return nil
}

// advance moves one release on by its stage.
func (s *Service) advance(ctx context.Context, rel store.ReleaseRelease) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, rel.RequestID)
	if err != nil {
		return err
	}
	switch rel.Stage {
	case StagePlanned, StageCutting, StageFailed:
		return s.tag(ctx, r, rel)
	case StageSuperseded:
		if r.State == Ready && rel.ReleaseSha == nil && rel.TaggedAt == nil {
			return s.tag(ctx, r, rel)
		}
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

// Why a release row FAILED (release_release.failure).
const (
	FailureGate    = "GATE"
	FailureGithost = "GITHOST"
	FailureRefused = "REFUSED"
	FailureTaken   = "TAKEN"
)

// halt is why a release attempt stops: the reason, whether a later pass
// may try again, and its kind (Failure*).
type halt struct {
	why       string
	retryable bool
	kind      string
}

// githostOr is a githost halt when again, else a refusal for good.
func githostOr(why string, again bool) *halt {
	if again {
		return &halt{why, true, FailureGithost}
	}
	return &halt{why, false, FailureRefused}
}

// tag makes the release commit and cuts the tag, with every check made
// again under the repository's lock: that the request is READY (or FAILED,
// for a retry) at exactly this fold, that every gate passed on it, that
// main has not moved since the fold took it, and that no other release of
// the repository is under way.
//
// First the version is stamped and stored (CUTTING), before anything
// leaves the service. Then the release commit is written and its SHA is
// stored (tagging_sha), before the tag call leaves the service. Then, in
// one transaction with the checks, the tag is cut at exactly that SHA and
// the request is RELEASED.
//
// Adoption: a driver that finds a row with a stored SHA (CUTTING, or
// FAILED or PLANNED again after a failure, qits-3966), and a tag of the
// row's name on exactly that SHA, takes the tag as its own (the tag call
// left the service and its answer was lost): the request is RELEASED at
// that version, and no second version is stamped. Nothing else is adopted:
// a tag on any other commit, or a tag whose content only looks like the
// release's. A tag of the name on another commit is never moved; a new
// version is stamped instead.
func (s *Service) tag(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	switch rel.Stage {
	case StageFailed:
		if rel.ReleaseSha != nil || rel.TaggedAt != nil {
			return nil
		}
		if r.State != Failed && !(r.State == Ready && text(rel.Failure) != FailureRefused) {
			return nil
		}
	case StageSuperseded:
		if r.State != Ready || rel.ReleaseSha != nil || rel.TaggedAt != nil {
			return nil
		}
	}
	restamp := false
	if rel.Stage == StageCutting || rel.TaggingSha != nil {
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
				return s.failRelease(ctx, rel, halt{fmt.Sprintf("every one of %d stamped versions was already tagged", releaseAttempts), true, FailureTaken})
			}
			stamps++
			stop, err := s.stamp(ctx, &rel, mainHead.SHA)
			if err != nil || stop != nil {
				if err == nil {
					err = s.failRelease(ctx, rel, *stop)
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
		if rel, err = s.queries().GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: rel.RequestID, FoldSha: rel.FoldSha}); err != nil {
			return err
		}
	}
}

// stamp checks that rel may release now and stores its version, CUTTING,
// with no commit to tag yet. A release that waits or was superseded is
// saved as such, with no halt.
func (s *Service) stamp(ctx context.Context, rel *store.ReleaseRelease, mainHead string) (*halt, error) {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return nil, err
	}
	liveRed := s.liveRedDeployments(ctx, r.RepoID, r.ID)
	// Gather immutable fold inputs (commits, source branches, ticket titles,
	// fold reports) outside the repository DB lock (qits-6230).
	notesIn, notesErr := s.gatherReleaseNotesInput(ctx, r, rel.FoldSha, planOf(*rel).LastRelease)
	var stop *halt
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, why, superseded, err := s.checked(ctx, q, rel, mainHead)
		if err != nil || why != "" {
			if why != "" {
				stop = &halt{why, true, FailureGate}
			}
			return err
		}
		if superseded {
			return nil
		}
		holder, err := s.heldBy(ctx, q, cur, liveRed)
		if err != nil {
			return err
		}
		if err := s.noteHold(ctx, q, cur, holder); err != nil {
			return err
		}
		if holder != nil {
			from := rel.Stage
			if rel.Stage == StageFailed || rel.Stage == StageSuperseded {
				rel.Stage = StagePlanned
			}
			rel.Detail, rel.DueAt = ptr(inFlight(*holder)), ptr(now().Add(releaseRetry))
			return s.saveRelease(ctx, q, from, *rel)
		}
		in := release.Input{RepoID: cur.RepoID, RepoName: repoName(cur), QualifiedID: cur.QualifiedID, FoldSha: rel.FoldSha, At: s.stampedAt()}
		if rel.Attempts > 0 || rel.Stage == StageFailed || rel.Stage == StageSuperseded || rel.Failure != nil {
			in.At = laterThan(rel.Version, s.stampedAt())
		}
		fresh, err := release.Make(ctx, s.Releases, in)
		planned := planOf(*rel)
		hasPlan := rel.Version != "" && planned.Edits != nil && planned.Artifacts != nil
		switch {
		case errors.Is(err, release.ErrRead):
			stop = &halt{"the githost could not be read: " + err.Error(), true, FailureGithost}
			return nil
		case err != nil:
			stop = &halt{err.Error(), false, FailureRefused}
			return nil
		case hasPlan && !sameEdits(planned, fresh) && rel.Attempts == 0 && rel.Stage == StagePlanned:
			stop = &halt{"the fold's manifests read differently than when the release was planned", false, FailureRefused}
			return nil
		case notesErr != nil:
			stop = &halt{"the githost could not be read: " + notesErr.Error(), true, FailureGithost}
			return nil
		}
		renderIn := notesIn
		renderIn.Version = fresh.Version
		renderIn.Tag = fresh.Tag
		generated := RenderReleaseNotes(ctx, renderIn, s.reportExporters(), s.log().Warn)
		extraBytes := make(map[string][]byte, len(generated))
		for k, v := range generated {
			extraBytes[k] = []byte(v)
		}
		fresh = fresh.WithFiles(extraBytes)
		genRaw, err := json.Marshal(generated)
		if err != nil {
			return err
		}
		from := rel.Stage
		rel.Stage, rel.Attempts, rel.Detail, rel.DueAt = StageCutting, rel.Attempts+1, nil, nil
		rel.TaggingSha, rel.Failure = nil, nil
		rel.Version, rel.Tag, rel.GoVersion = fresh.Version, fresh.Tag, ptr(fresh.GoVersion)
		rel.Plan, _ = json.Marshal(fresh)
		rel.GeneratedFiles = genRaw
		return s.saveRelease(ctx, q, from, *rel)
	})
	return stop, err
}

// checked reads the request in q and says why rel may not release now; ""
// lets it. A request that moved to another fold supersedes rel (saved) and
// returns superseded = true.
func (s *Service) checked(ctx context.Context, q *store.Queries, rel *store.ReleaseRelease, mainHead string) (store.ReleaseRequest, string, bool, error) {
	cur, err := q.GetRequest(ctx, rel.RequestID)
	if err != nil {
		return cur, "", false, err
	}
	if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha {
		from := rel.Stage
		rel.Stage, rel.Detail = StageSuperseded, ptr("The request moved to another fold before the tag.")
		return cur, "", true, s.saveRelease(ctx, q, from, *rel)
	}
	why, err := s.bound(ctx, q, cur, *rel, mainHead)
	return cur, why, false, err
}

// cut writes the release commit of a CUTTING release and stores its SHA,
// then, checking everything again in the transaction that records it,
// cuts the tag at exactly that SHA and makes the request RELEASED. taken:
// another commit holds the tag's name, and nothing was recorded. A tag
// call that did not answer leaves the row CUTTING with its SHA: the tag
// may be out, and the next driver adopts it or cuts it.
func (s *Service) cut(ctx context.Context, rel store.ReleaseRelease, mainHead string) (taken bool, err error) {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return false, err
	}
	liveRed := s.liveRedDeployments(ctx, r.RepoID, r.ID)
	var stop *halt
	var wait string
	var commitWait string
	var superseded bool
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, why, sup, err := s.checked(ctx, q, &rel, mainHead)
		superseded = sup
		if err != nil || why != "" || superseded {
			if why != "" {
				stop = &halt{why, true, FailureGate}
			}
			return err
		}
		if wait, err = s.releaseInFlight(ctx, q, cur, liveRed); err != nil || wait != "" {
			return err
		}
		p, why, again := s.stamped(ctx, cur, rel)
		if why != "" {
			stop = githostOr(why, again)
			return nil
		}
		commit, why, again, waits := s.commit(ctx, cur, rel, p)
		if waits != "" {
			commitWait = waits
			return nil
		}
		if why != "" {
			stop = githostOr(why, again)
			return nil
		}
		from := rel.Stage
		rel.TaggingSha = &commit
		return s.saveRelease(ctx, q, from, rel)
	})
	switch {
	case err != nil || superseded:
		return false, err
	case stop != nil:
		return false, s.failRelease(ctx, rel, *stop)
	case wait != "":
		return false, s.waitRelease(ctx, rel, wait)
	case commitWait != "":
		return false, s.pendingRelease(ctx, rel, commitWait)
	}
	var box outbox
	released := false
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		stored, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: rel.RequestID, FoldSha: rel.FoldSha})
		if err != nil {
			return err
		}
		if stored.Stage != StageCutting || text(stored.TaggingSha) != text(rel.TaggingSha) {
			return errMoved
		}
		cur, why, sup, err := s.checked(ctx, q, &rel, mainHead)
		superseded = sup
		if err != nil || why != "" || superseded {
			if why != "" {
				stop = &halt{why, true, FailureGate}
			}
			return err
		}
		if wait, err = s.releaseInFlight(ctx, q, cur, liveRed); err != nil || wait != "" {
			return err
		}
		_, err = s.Releases.CreateTag(ctx, cur.RepoID, githost.NewTag{Name: rel.Tag, SHA: *rel.TaggingSha, Message: planOf(rel).Message,
			Author: releaseAuthor, ProjectID: cur.ProjectID, RepoName: text(cur.RepoName)})
		switch {
		case errors.Is(err, githost.ErrTagExists):
			// The name was taken before this call: never ours.
			taken = true
			return nil
		case err != nil:
			wait = "The githost did not answer the tag " + rel.Tag + " at " + short(*rel.TaggingSha) + "; the next pass adopts it if it is out, or cuts it: " + err.Error()
			return nil
		}
		released = true
		return s.release(ctx, q, cur, rel, *rel.TaggingSha, liveRed, &box)
	})
	switch {
	case errors.Is(err, errMoved):
		return false, err
	case err != nil || taken || superseded:
		return taken, err
	case stop != nil:
		return false, s.failRelease(ctx, rel, *stop)
	case wait != "":
		return false, s.waitRelease(ctx, rel, wait)
	}
	box.send(ctx)
	if released {
		s.announceTagged(ctx, rel.RequestID, rel.FoldSha)
	}
	return false, nil
}

// stamped is the plan rel stored its version for, made again from the
// fold at the moment the version names, with the content to commit (the
// stored plan keeps only each edit's size and hash; generated release-notes
// files are merged from rel.GeneratedFiles). It must be the stored plan
// exactly; why says why not, again whether a later pass may try.
func (s *Service) stamped(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (release.Plan, string, bool) {
	at, ok := release.TimeOf(rel.Version)
	if !ok {
		return release.Plan{}, "the stored version " + rel.Version + " is no release version", false
	}
	p, err := release.Make(ctx, s.Releases, release.Input{RepoID: r.RepoID, RepoName: repoName(r), QualifiedID: r.QualifiedID, FoldSha: rel.FoldSha, At: at})
	switch {
	case errors.Is(err, release.ErrRead):
		return p, "the githost could not be read: " + err.Error(), true
	case err != nil:
		return p, err.Error(), false
	}
	if len(rel.GeneratedFiles) > 0 {
		gen, err := decodeGeneratedFiles(rel.GeneratedFiles)
		if err != nil {
			return p, "the stored generated release files are unreadable: " + err.Error(), false
		}
		manifestContent := p.Content()
		extra := make(map[string][]byte, len(gen))
		for k, v := range gen {
			if !release.IsReleaseNotesFile(rel.Version, k) {
				return p, fmt.Sprintf("generated release file %q is not under %s", k, release.ReleaseNotesPrefix(rel.Version)), false
			}
			if _, collides := manifestContent[k]; collides {
				return p, fmt.Sprintf("generated release file %q collides with a manifest edit", k), false
			}
			extra[k] = []byte(v)
		}
		p = p.WithFiles(extra)
	}
	if p.Version != rel.Version || p.Tag != rel.Tag || !slices.Equal(p.Edits, planOf(rel).Edits) {
		return p, "the fold's manifests read differently than when the version " + rel.Version + " was stamped", false
	}
	return p, "", false
}

func decodeGeneratedFiles(raw []byte) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil {
		return nil, err
	}
	return files, nil
}

// release records in q that cur's release rel is out at commit: the
// request RELEASED with the version, the row TAGGED, and any earlier red
// RELEASED sibling of the repository marked OBSOLETE (Java qits-1471).
func (s *Service) release(ctx context.Context, q *store.Queries, cur store.ReleaseRequest, rel store.ReleaseRelease, commit string, liveRed map[string]string, box *outbox) error {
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
	rel.Stage, rel.ReleaseSha, rel.TaggedAt, rel.Detail, rel.DueAt, rel.Failure = StageTagged, &commit, ptr(now()), nil, nil, nil
	if err := s.saveRelease(ctx, q, from, rel); err != nil {
		return err
	}
	if err := s.obsoleteRed(ctx, q, after, liveRed, box); err != nil {
		return err
	}
	// The newly cut tag joins the repository's implicit source set, so any
	// other open foldable request of this repository owes a fresh fold.
	owed, err := q.OweFoldsOfRepo(ctx, store.OweFoldsOfRepoParams{RepoID: after.RepoID, ExceptID: after.ID, States: FoldStates})
	if err != nil {
		return err
	}
	if len(owed) > 0 {
		box.add(func(context.Context) { s.Kick() })
	}
	return nil
}

// tagged adopts the tag this release cut at its stored SHA, found by a
// driver after the tag call's answer was lost. The tag went out only from
// the transaction that checked every gate, but time has passed since: the
// gates are checked again under the lock, except main moving (main takes
// the tag by a merge, so a later main strands nothing). A gate that refuses
// now holds the row at CUTTING, saying so, and a later pass tries again:
// it is never failed and never stamped again, so a tag of ours that is out
// is never left behind for a new version, and a person decides (Java: once
// the tag exists, nothing after it may pretend it does not).
func (s *Service) tagged(ctx context.Context, rel store.ReleaseRelease, commit string) error {
	r, err := s.queries().GetRequest(ctx, rel.RequestID)
	if err != nil {
		return err
	}
	liveRed := s.liveRedDeployments(ctx, r.RepoID, r.ID)
	var box outbox
	released := false
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		why := ""
		if cur.MergedSha == nil || *cur.MergedSha != rel.FoldSha {
			why = "the request moved to another fold since"
		} else if why, err = s.bound(ctx, q, cur, rel, ""); err == nil && why == "" {
			why, err = s.releaseInFlight(ctx, q, cur, liveRed)
		}
		if err != nil {
			return err
		}
		if why != "" {
			from := rel.Stage
			detail := clip("The tag " + rel.Tag + " of this release is out at " + short(commit) + ", and it is not released: " + why + ".")
			rel.Detail, rel.DueAt = ptr(detail), ptr(now().Add(releaseRetry))
			if err := s.saveRelease(ctx, q, from, rel); err != nil {
				return err
			}
			if cur.State == Ready {
				after := cur
				after.Detail = ptr(detail)
				return s.moveState(ctx, q, cur, after, &box)
			}
			return nil
		}
		released = true
		return s.release(ctx, q, cur, rel, commit, liveRed, &box)
	})
	if err != nil || !released {
		return err
	}
	box.send(ctx)
	s.announceTagged(ctx, rel.RequestID, rel.FoldSha)
	return nil
}

// ownTag says what the githost holds under rel's tag name: nothing, this
// release's own tag, or another. Its own tag is one on exactly the commit
// the row stored before the tag call left (tagging_sha), which a failure
// keeps (qits-3966); content alone never makes a tag ours.
func (s *Service) ownTag(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (int, string, error) {
	tags, err := s.Releases.TagList(ctx, r.RepoID)
	if err != nil {
		return 0, "", err
	}
	i := slices.IndexFunc(tags, func(t githost.Tag) bool { return t.Name == rel.Tag })
	switch {
	case i < 0:
		return tagAbsent, "", nil
	case rel.TaggingSha != nil && tags[i].CommitSha == *rel.TaggingSha:
		return tagOurs, tags[i].CommitSha, nil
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
// since the fold took it (not asked when mainHead is ""). "" lets it. r is
// at rel's fold.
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
		if mainHead != "" && src.Branch == r.MainBranch && (src.HeadSha == nil || *src.HeadSha != mainHead) {
			return "main moved since the fold took it; the request folds again", nil
		}
	}
	return "", nil
}

// redSibling is a RELEASED request of a repository whose publish or
// deployment failed and never went live, so a later request supersedes it
// as OBSOLETE rather than waiting behind it (Java qits-1471).
type redSibling struct {
	req store.ReleaseRequest
	rel *store.ReleaseRelease
	why string
}

// redReleaseReason says why rel's recorded state makes its RELEASED request
// red, or "" while it is still in flight.
func redReleaseReason(rel store.ReleaseRelease) string {
	if text(rel.PublishState) == PhaseFailed {
		return "the publish phase of " + rel.Version + " failed"
	}
	if rel.Stage == StageDeploying && text(rel.DeployState) == PhaseFailed {
		return "the deployment of " + rel.Tag + " failed and never went live"
	}
	return ""
}

// failedDeploymentStatus reports the qits-deployments statuses that mean a
// deployment failed and never went live (Java ReleaseFinalization.failedDeployment).
func failedDeploymentStatus(status string) bool {
	switch status {
	case "ROLLED_BACK", "IMAGE_MISSING", "SPEC_UNREADABLE", "FAILED", "DECLARATION_REFUSED":
		return true
	}
	return false
}

// liveRedDeployments asks qits-deployments (outside any DB transaction) for
// any RELEASED sibling of repoID whose deployment failed or was declined
// before an event arrived here. Unreachable or empty answers fail closed
// (counted as still in flight), matching Java releasedSiblingsOf.
func (s *Service) liveRedDeployments(ctx context.Context, repoID, exceptID string) map[string]string {
	if s.Deployments == nil {
		return nil
	}
	q := s.queries()
	others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: repoID, ID: exceptID})
	if err != nil || len(others) == 0 {
		return nil
	}
	var red map[string]string
	for _, other := range others {
		if other.State != Released && !taggedFailed(other) {
			continue
		}
		rel, err := currentRelease(ctx, q, other)
		if err != nil || rel.Stage != StageDeploying || rel.Redeploy || deploymentSettled(rel) || text(rel.DeployState) == PhaseFailed || strings.TrimSpace(rel.Tag) == "" {
			continue
		}
		reqs, err := s.Deployments.ForRelease(ctx, other.RepoID, rel.Tag)
		if err != nil || len(reqs) == 0 {
			continue
		}
		newest := reqs[0]
		if overBefore(newest, s.rerunAt(ctx, other.ID)) {
			continue
		}
		var why string
		switch {
		case newest.DeclinedAt != nil:
			why = "the deployment of " + rel.Tag + " was declined"
		case newest.DeploymentStatus != nil && failedDeploymentStatus(*newest.DeploymentStatus):
			why = "the deployment of " + rel.Tag + " failed and never went live (" + *newest.DeploymentStatus + ")"
		}
		if why != "" {
			if red == nil {
				red = map[string]string{}
			}
			red[other.ID] = why
		}
	}
	return red
}

// classifySiblings partitions the other RELEASED/CUTTING requests of repoID
// into those still in flight (which hold a successor) and the red ones
// (which a successor supersedes as OBSOLETE instead of waiting behind).
func (s *Service) classifySiblings(ctx context.Context, q *store.Queries, repoID, exceptID string, liveRed map[string]string) ([]store.ReleaseRequest, []redSibling, error) {
	others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: repoID, ID: exceptID})
	if err != nil || len(others) == 0 {
		return nil, nil, err
	}
	var inFlight []store.ReleaseRequest
	var red []redSibling
	for _, other := range others {
		if other.State != Released && !taggedFailed(other) {
			inFlight = append(inFlight, other)
			continue
		}
		rel, err := currentRelease(ctx, q, other)
		if errors.Is(err, pgx.ErrNoRows) {
			if taggedFailed(other) {
				red = append(red, redSibling{req: other, why: "the release failed"})
			} else {
				inFlight = append(inFlight, other)
			}
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		why := redReleaseReason(rel)
		if why == "" && rel.Stage == StageDeploying && !deploymentSettled(rel) {
			why = liveRed[other.ID]
		}
		if why == "" && taggedFailed(other) {
			why = "the release of " + rel.Version + " failed"
		}
		if why != "" {
			rCopy := rel
			red = append(red, redSibling{req: other, rel: &rCopy, why: why})
		} else {
			inFlight = append(inFlight, other)
		}
	}
	return inFlight, red, nil
}

// obsoleteRed ends every red RELEASED sibling of successor's repository as
// OBSOLETE naming successor in superseded_by (Java ReleaseRequests.obsolete,
// qits-1471). Siblings still in flight are left alone.
func (s *Service) obsoleteRed(ctx context.Context, q *store.Queries, successor store.ReleaseRequest, liveRed map[string]string, box *outbox) error {
	_, red, err := s.classifySiblings(ctx, q, successor.RepoID, successor.ID, liveRed)
	if err != nil || len(red) == 0 {
		return err
	}
	at := now()
	for _, rs := range red {
		detail := "Superseded by release request " + successor.QualifiedID
		if rs.req.Version != nil && *rs.req.Version != "" {
			detail += " (replacing " + *rs.req.Version + ")"
		}
		detail += ": " + rs.why
		detail = clip(detail)
		if rs.rel != nil && rs.rel.Stage != StageFinalized && rs.rel.Stage != StageFailed && rs.rel.Stage != StageSuperseded {
			from := rs.rel.Stage
			rel := *rs.rel
			rel.Stage, rel.Detail, rel.DueAt = StageSuperseded, &detail, nil
			if err := s.saveRelease(ctx, q, from, rel); err != nil {
				return err
			}
		}
		n, err := q.SupersedeRequest(ctx, store.SupersedeRequestParams{
			ID: rs.req.ID, SupersededBy: &successor.ID, Detail: &detail, UpdatedAt: at,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if err := s.carryOverFromSuperseded(ctx, q, rs.req, successor, at, box); err != nil {
			return err
		}
		after := rs.req
		after.State, after.SupersededBy, after.Detail, after.Retryable, after.UpdatedAt = Obsolete, &successor.ID, &detail, false, at
		if after.AttemptFinishedAt == nil {
			after.AttemptFinishedAt = &at
		}
		if err := s.announceState(ctx, q, after, rs.req.State, box); err != nil {
			return err
		}
		if err := s.concluded(ctx, q, after, box); err != nil {
			return err
		}
		s.log().Info("red release request superseded as OBSOLETE", "request", rs.req.QualifiedID, "version", text(rs.req.Version), "supersededBy", successor.QualifiedID, "reason", rs.why)
	}
	return nil
}

// carryOverFromSuperseded moves a superseded red RELEASED request's non-main
// source branches and participants onto its successor, updating branch_delivery
// so no unmerged branch is dropped when the red release becomes OBSOLETE.
func (s *Service) carryOverFromSuperseded(ctx context.Context, q *store.Queries, earlier, successor store.ReleaseRequest, at time.Time, box *outbox) error {
	participants, err := q.ListParticipantsOf(ctx, []string{earlier.ID})
	if err != nil {
		return err
	}
	for _, p := range participants {
		if err := s.participate(ctx, q, successor.ID, who{&p.Principal, p.AgentID}, p.Automatic); err != nil {
			return err
		}
	}
	sources, err := q.ListSources(ctx, earlier.ID)
	if err != nil {
		return err
	}
	for _, src := range sources {
		if src.Branch == "" || src.Branch == successor.MainBranch || src.Branch == earlier.MainBranch {
			continue
		}
		if _, err := q.GetSource(ctx, store.GetSourceParams{RequestID: successor.ID, Branch: src.Branch}); err == nil {
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		elsewhere, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: successor.RepoID, Branch: src.Branch, States: OpenStates})
		if err != nil {
			return err
		}
		if len(elsewhere) > 0 {
			continue
		}
		if err := q.InsertSource(ctx, store.InsertSourceParams{
			RequestID: successor.ID, Branch: src.Branch, Priority: src.Priority,
			AddedBy: src.AddedBy, AddedByAgentID: src.AddedByAgentID, AddedAt: at, Feature: src.Feature, ExplicitJoin: false,
		}); err != nil {
			return err
		}
		if successor.State == Released && src.HeadSha != nil {
			if err := q.SetSourceHead(ctx, store.SetSourceHeadParams{
				RequestID: successor.ID, Branch: src.Branch, HeadSha: src.HeadSha,
			}); err != nil {
				return err
			}
		}
		step := DeliveryMoved
		var foldSha, version *string
		if successor.State == Released {
			step, foldSha, version = DeliveryReleased, successor.MergedSha, successor.Version
		}
		s.recordDelivery(ctx, q, successor, deliveryUpdate{
			Branch: src.Branch, Step: step, FoldSha: foldSha, Version: version,
			PreviousQualifiedID: &earlier.QualifiedID,
			AddedBy:             src.AddedBy, At: at,
		}, box)
	}
	return nil
}

// releaseInFlight says what r waits for: another release of the
// repository that is cutting its tag or still in flight (Java
// inFlightReleasesOf). "" when none.
func (s *Service) releaseInFlight(ctx context.Context, q *store.Queries, r store.ReleaseRequest, liveRed map[string]string) (string, error) {
	holder, err := s.heldBy(ctx, q, r, liveRed)
	if err != nil || holder == nil {
		return "", err
	}
	return inFlight(*holder), nil
}

// heldBy is the other request of r's repository whose non-red release r
// waits for (releaseInFlight); nil when none.
func (s *Service) heldBy(ctx context.Context, q *store.Queries, r store.ReleaseRequest, liveRed map[string]string) (*store.ReleaseRequest, error) {
	inFlight, _, err := s.classifySiblings(ctx, q, r.RepoID, r.ID, liveRed)
	if err != nil || len(inFlight) == 0 {
		return nil, err
	}
	return &inFlight[0], nil
}

// inFlight is the release row's wait on holder.
func inFlight(holder store.ReleaseRequest) string {
	return fmt.Sprintf("Waiting for %s (%s) to finalize", holder.QualifiedID, text(holder.Version))
}

// holdSuffix is in every request detail noteHold writes: a READY
// request's detail that holds it is the hold's, and is cleared once nothing holds it.
const holdSuffix = "before this request can release."

// noteHold keeps a READY request's detail on what holds its release
// (qits-3954): the earlier request of its repository it waits for, with
// that release's stage, and how a person lets it go when its publish
// failed. With no holder a hold's detail is cleared. The detail is written
// only when it reads differently, and the state does not move, so a pass
// that changes nothing neither touches updatedAt nor announces anything.
// A FAILED request keeps its failure as its detail.
func (s *Service) noteHold(ctx context.Context, q *store.Queries, r store.ReleaseRequest, holder *store.ReleaseRequest) error {
	if r.State != Ready {
		return nil
	}
	after := r
	switch {
	case holder != nil:
		detail, err := s.holdDetail(ctx, q, *holder)
		if err != nil {
			return err
		}
		after.Detail = ptr(clip(detail))
	case strings.Contains(text(r.Detail), holdSuffix):
		after.Detail = nil
	default:
		return nil
	}
	var box outbox
	return s.moveState(ctx, q, r, after, &box)
}

// holdDetail says what holder, the request a READY one waits for, is
// doing, and how a person lets it go when its publish failed.
func (s *Service) holdDetail(ctx context.Context, q *store.Queries, holder store.ReleaseRequest) (string, error) {
	if holder.State != Released {
		return fmt.Sprintf("Waiting for %s (%s, cutting its tag) to release %s", holder.QualifiedID, holder.State, holdSuffix), nil
	}
	var rel *store.ReleaseRelease
	if holder.MergedSha != nil {
		got, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: holder.ID, FoldSha: *holder.MergedSha})
		switch {
		case err == nil:
			rel = &got
		case !errors.Is(err, pgx.ErrNoRows):
			return "", err
		}
	}
	finish := "finish publishing"
	if rel != nil {
		switch rel.Stage {
		case StageDeploying:
			finish = "finish deploying"
		case StageMerging:
			finish = "be finalized"
		}
	}
	detail := fmt.Sprintf("Waiting for %s (RELEASED %s) to %s %s", holder.QualifiedID, text(holder.Version), finish, holdSuffix)
	return detail, nil
}

// commit writes the release commit: the plan's edits onto the fold, as one
// commit whose parent is the fold, while the fold branch stands at the
// fold or at this release's own earlier commit. A branch that already
// stands at this plan's own commit (a driver stopped after writing it) is
// taken as it is. Then it proves it: the branch stands at the commit, the
// commit's one parent is the fold, and it changes exactly the planned
// paths. A fold with no edit is tagged itself.
//
// With a Committer (the pipeline runner, qits-3545) a step makes the
// commit in the request's store and pushes it with a lease on what the
// branch stood at; waits says what the release waits for meanwhile. Once
// it passed, the branch must stand at this release's own commit, checked
// as one an earlier driver wrote.
func (s *Service) commit(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan) (sha, why string, again bool, waits string) {
	if len(p.Edits) == 0 {
		return rel.FoldSha, "", false, ""
	}
	head, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	if err != nil {
		return "", "the githost did not answer where the fold branch stands: " + err.Error(), true, ""
	}
	expected := rel.FoldSha
	if head.SHA != rel.FoldSha {
		if !ownCommit(head, rel.FoldSha) {
			return "", "the fold branch moved past the gated fold " + short(rel.FoldSha) + ", so it is not released; the request re-gates on the new fold", true, ""
		}
		ours, err := s.isOwnCommit(ctx, r, rel, p, head.SHA)
		if err != nil {
			return "", "the githost did not answer what the fold branch holds: " + err.Error(), true, ""
		}
		if ours {
			return head.SHA, "", false, ""
		}
		expected = head.SHA
	}
	if s.Committer != nil {
		return s.committed(ctx, r, rel, p, expected)
	}
	return s.commitViaGithost(ctx, r, rel, p, expected)
}

func (s *Service) commitViaGithost(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan, expected string) (sha, why string, again bool, waits string) {
	c, err := s.Releases.Commit(ctx, r.RepoID, githost.CommitFiles{Ref: "refs/heads/" + r.FoldBranch, Message: p.Message, Files: p.Content(),
		Author: releaseAuthor, ProjectID: r.ProjectID, RepoName: text(r.RepoName), Parent: rel.FoldSha, ExpectedOld: expected})
	if err != nil {
		return "", "the githost did not write the release commit: " + err.Error(), true, ""
	}
	if c.Parent != rel.FoldSha {
		return "", "the githost wrote the release commit onto " + short(c.Parent) + ", not the fold", false, ""
	}
	after, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	if err != nil {
		return "", "the githost did not answer where the release commit stands: " + err.Error(), true, ""
	}
	if after.SHA != c.SHA || !slices.Equal(after.Parents, []string{rel.FoldSha}) {
		return "", "the fold branch does not stand at the release commit " + short(c.SHA) + " on the fold", true, ""
	}
	changes, err := s.Githost.Changes(ctx, r.RepoID, c.SHA, rel.FoldSha)
	if err != nil {
		return "", "the githost did not list the release commit's changes: " + err.Error(), true, ""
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
		return "", fmt.Sprintf("the release commit %s changes %v, and the release planned %v", short(c.SHA), paths, want), false, ""
	}
	return c.SHA, "", false, ""
}

// committed asks the Committer's step for the release commit, and once it
// passed, reads the branch: it must stand at this release's own commit.
// During a rolling upgrade where release-tools still carries an older binary
// that does not fetch generated_files, it rejects generated release-notes files
// with "read differently than the plan"; fall back transparently to the githost
// commit API so bootstrap releases never deadlock (qits-6230).
func (s *Service) committed(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan, expected string) (sha, why string, again bool, waits string) {
	out, err := s.Committer.CommitRelease(ctx, r, rel)
	switch {
	case err != nil:
		return "", "the release commit step could not be asked for: " + err.Error(), true, ""
	case out.State == PhasePending:
		return "", "", false, out.Detail
	case out.State == PhaseFailed && len(rel.GeneratedFiles) > 0 && strings.Contains(out.Detail, "read differently than the plan"):
		s.log().Warn("release commit step ran an older release-tools image that does not support generated release-notes files; falling back to githost commit API",
			"request", r.QualifiedID, "version", rel.Version, "detail", out.Detail)
		return s.commitViaGithost(ctx, r, rel, p, expected)
	case out.State != PhasePassed:
		return "", "the release commit step failed (" + retryHint(r) + "): " + out.Detail, true, ""
	}
	head, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	if err != nil {
		return "", "the githost did not answer where the release commit stands: " + err.Error(), true, ""
	}
	ours, err := s.isOwnCommit(ctx, r, rel, p, head.SHA)
	switch {
	case err != nil:
		return "", "the githost did not answer what the fold branch holds: " + err.Error(), true, ""
	case !ours:
		return "", "the release commit step passed, and the fold branch stands at " + short(head.SHA) + ", not at this release's commit on the fold", true, ""
	}
	return head.SHA, "", false, ""
}

// retryHint says, for a release that failed before its tag, that nothing
// is out and how it is tried again (qits-3966): by itself on a later pass,
// or at once by the PUBLISH rerun (or a rerun of the release commit step).
func retryHint(r store.ReleaseRequest) string {
	cmd := "qits release-request"
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		cmd += " --project " + *r.ProjectSlug
	}
	if r.RepoName != nil && *r.RepoName != "" {
		cmd += " --repository " + *r.RepoName
	}
	return "no version is out; the release is tried again by itself, or at once with: " + cmd + " rerun --request " + r.QualifiedID + " --phase PUBLISH"
}

// ownCommit says whether head is an earlier release commit of this fold:
// one parent, the fold, and a release( subject.
func ownCommit(head githost.Branch, fold string) bool {
	return slices.Equal(head.Parents, []string{fold}) && strings.HasPrefix(head.Message, "release(")
}

// sameEdits says whether two plans change the same manifest files apart from
// the version they stamp, ignoring generated docs/release-notes/ paths
// (qits-6230).
func sameEdits(a, b release.Plan) bool {
	manifestPaths := func(edits []release.Edit) []string {
		var out []string
		for _, e := range edits {
			if !release.IsReleaseNotesPath(e.Path) {
				out = append(out, e.Path)
			}
		}
		return out
	}
	return slices.Equal(manifestPaths(a.Edits), manifestPaths(b.Edits))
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
	e := events.Release{ProjectID: project, RepositoryName: r.RepoName, Branch: r.FoldBranch,
		Version: rel.Version, CommitSha: text(rel.ReleaseSha), OccurredAt: events.Instant(*rel.TaggedAt),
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
	out := PublishOutcome{State: PhasePassed, Detail: "Nothing to publish: release.yml declares neither artifacts nor contracts."}
	if len(p.Artifacts) > 0 || p.Contracts {
		var err error
		if out, err = s.publishPhase().Publish(ctx, r, rel, p); err != nil {
			if errors.Is(err, errMoved) || ctx.Err() != nil {
				return err
			}
			// Recorded on this release, which waits and is asked again;
			// the pass goes on with the others.
			s.log().Warn("a release's publish phase could not be read; it is asked again", "request", r.QualifiedID, "error", err)
			rel.Stage, rel.DueAt = StagePublishing, ptr(now().Add(releaseRetry))
			rel.PublishState = ptr(PhasePending)
			rel.PublishDetail = ptr(clip("The publish phase could not be read; it is asked again: " + err.Error()))
			return s.saveRelease(ctx, s.queries(), from, rel)
		}
	}
	wasFailed := text(rel.PublishState) == PhaseFailed
	prevState, prevDetail, prevDueAt := rel.PublishState, rel.PublishDetail, rel.DueAt
	detail := clip(out.Detail)
	rel.PublishState, rel.PublishDetail = &out.State, ptr(detail)
	switch out.State {
	case PhasePassed:
		if taggedFailed(r) {
			if err := s.resumePostTag(ctx, r); err != nil {
				return err
			}
		}
		if s.ChangelogPublisher != nil {
			if err := s.publishChangelog(ctx, r, rel, p); err != nil {
				if ctx.Err() != nil {
					return err
				}
				if changelogs.IsTransient(err) {
					rel.Stage = StagePublishing
					rel.Detail = ptr(clip("The changelog could not be published yet; it is tried again: " + err.Error()))
					rel.DueAt = ptr(now().Add(releaseRetry))
					return s.saveRelease(ctx, s.queries(), from, rel)
				}
				s.log().Error("a release's changelog was refused and skipped", "request", r.QualifiedID, "version", rel.Version, "error", err)
			}
		}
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
		if err := s.saveRelease(ctx, s.queries(), from, rel); err != nil {
			return err
		}
		s.announceSoftware(ctx, r, rel, out.Published)
		return nil
	case PhaseFailed:
		detail := clip("The publish phase failed: " + out.Detail)
		rel.Detail = ptr(detail)
		rel.DueAt = ptr(now().Add(releaseRetry))
		if wasFailed {
			// Keep UpdatedAt frozen at the original failure instant while
			// pacing DueAt so the row does not churn every pass.
			if err := s.saveReleaseAt(ctx, s.queries(), from, rel, rel.UpdatedAt); err != nil {
				return err
			}
		} else {
			if err := s.saveRelease(ctx, s.queries(), from, rel); err != nil {
				return err
			}
		}
		if r.State == Released {
			if err := s.failPostTag(ctx, r, detail, false); err != nil {
				return err
			}
			s.Kick()
		}
		return nil
	case PhaseBlocked:
		if taggedFailed(r) {
			if err := s.resumePostTag(ctx, r); err != nil {
				return err
			}
		}
		rel.Stage, rel.Detail, rel.DueAt = StagePublishing, ptr(clip("The publish phase is blocked: "+out.Detail)), ptr(now().Add(releaseRetry))
	default:
		if taggedFailed(r) {
			if err := s.resumePostTag(ctx, r); err != nil {
				return err
			}
		}
		// Active publishing work (release steps and image builds) is woken on
		// completion, not gated behind an error-retry backoff (due_at).
		if from == StagePublishing && !wasFailed && prevDueAt == nil && text(prevState) == out.State && text(prevDetail) == detail {
			return nil
		}
		rel.Stage, rel.DueAt = StagePublishing, nil
	}
	return s.saveRelease(ctx, s.queries(), from, rel)
}

// failPostTag moves a RELEASED request whose publish or deploy failed to
// FAILED (keeping its version and release row intact so a rerun or a successor
// superseding it as OBSOLETE can proceed, while stopping the live timer and
// marking the request failed in the UI).
func (s *Service) failPostTag(ctx context.Context, r store.ReleaseRequest, detail string, retryable bool) error {
	var box outbox
	err := s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if cur.State != Released {
			return nil
		}
		if retryable && !cur.Retryable {
			if err := s.setRequestRelease(ctx, q, cur, cur.Version, true); err != nil {
				return err
			}
		}
		after := cur
		after.State, after.Detail, after.Retryable = Failed, ptr(clip(detail)), retryable
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// resumePostTag moves a post-tag FAILED request back to RELEASED when its
// publish or deploy phase resumes or passes (e.g. after a step rerun or a
// subsequent DeploymentActive or DeploymentSkipped).
func (s *Service) resumePostTag(ctx context.Context, r store.ReleaseRequest) error {
	var box outbox
	err := s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !taggedFailed(cur) {
			return nil
		}
		if cur.Retryable {
			if err := s.setRequestRelease(ctx, q, cur, cur.Version, false); err != nil {
				return err
			}
		}
		after := cur
		after.State, after.Detail, after.Retryable = Released, nil, false
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// announceSoftware publishes SoftwareRelease once per artifact the release
// published or found published at its version (Java's
// SoftwareReleaseAnnouncer: one event per artifact); an if-changed package
// that was unchanged is not announced.
func (s *Service) announceSoftware(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, published []publish.Published) {
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	priority, err := s.priorityOf(ctx, r.ID)
	if err != nil {
		priority = DefaultPriority
	}
	at := now()
	for _, p := range published {
		if p.Outcome == publish.OutcomeUnchanged {
			continue
		}
		e := events.SoftwareRelease{ProjectID: project, RepoID: r.RepoID, RepoName: r.RepoName,
			Version: rel.Version, PackageType: p.Type, PackageName: p.Name, Priority: priority, Section: "artifacts",
			ReleaseRequestQualifiedID: r.QualifiedID}
		if r.DeployHold {
			e.DeployHold = ptr(true)
		}
		_ = s.Events.Publish(ctx, events.NameSoftwareRelease, at, e)
		if p.Type == "docker" && s.ImagePublished != nil {
			s.ImagePublished(ctx, p.Name, rel.Version)
		}
	}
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

// deploying moves a release whose deployment verdict came in: a settled one
// (live, or skipped) merges it into main; FAILED moves the request to FAILED (retryable by a DEPLOY
// rerun or superseded by a successor).
func (s *Service) deploying(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	if rel.Redeploy && !deploymentSettled(rel) {
		return s.deployAgain(ctx, r, rel)
	}
	if !deploymentSettled(rel) {
		if rel.DeployState != nil && *rel.DeployState == PhaseFailed && r.State == Released {
			why := "The deployment failed"
			if rel.DeployDetail != nil && *rel.DeployDetail != "" {
				why += ": " + *rel.DeployDetail
			}
			return s.failPostTag(ctx, r, why, true)
		}
		return nil
	}
	if taggedFailed(r) {
		if err := s.resumePostTag(ctx, r); err != nil {
			return err
		}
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
	var finalized bool
	var consumed []store.ReleaseRequestSource
	var repoName string
	var mainBranch string
	is := "is deployed"
	if text(rel.DeployState) == PhaseSkipped {
		is = "is not deployed"
	}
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
		// main is merged into as read (qits-3586); a main that moved before
		// the merge landed (another release finalized, a bump) is read again
		// and merged into again, a few times at most, then a later pass.
		m, err := s.mergeAt(ctx, cur.RepoID, cur.MainBranch, githost.Merge{Sources: []string{*rel.ReleaseSha},
			Message: "Release " + rel.Tag + " " + is + "; finalizing " + target, Author: releaseAuthor,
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
		sources, err := q.ListSources(ctx, cur.ID)
		if err != nil {
			return err
		}
		consumed = sources
		repoName = text(cur.RepoName)
		mainBranch = cur.MainBranch
		finalized = true
		after := cur
		after.State, after.Detail = Finalized, nil
		return s.moveState(ctx, q, cur, after, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	if finalized {
		s.deleteConsumedSources(ctx, r, mainBranch, repoName, consumed)
	}
	return nil
}

// conditionalBranchDeleter is satisfied by *githost.Client to delete a source
// branch only while it still stands at the commit that was folded (Java
// GitHostReleaseExecutor.deleteConsumedBranches, qits-1647).
type conditionalBranchDeleter interface {
	DeleteBranchIfAt(ctx context.Context, repoID, name, projectID, repoName, expectedSHA string) error
}

// deleteConsumedSources deletes every non-main source branch a finalized
// release consumed (best effort, after finalization commits). Passing
// projectId and repoName lets qits-githost announce SCMDeleteBranch so
// qits-maintenance resets its maintenance/* branch rows to NONE. A branch
// that received new commits after folding (ErrRefMoved) is kept.
func (s *Service) deleteConsumedSources(ctx context.Context, r store.ReleaseRequest, mainBranch, repoName string, sources []store.ReleaseRequestSource) {
	if s.Githost == nil {
		return
	}
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	cond, hasCond := s.Githost.(conditionalBranchDeleter)
	for _, src := range sources {
		if src.Branch == "" || src.Branch == mainBranch {
			continue
		}
		var err error
		if hasCond && src.HeadSha != nil && *src.HeadSha != "" {
			err = cond.DeleteBranchIfAt(ctx, r.RepoID, src.Branch, project, repoName, *src.HeadSha)
		} else {
			err = s.Githost.DeleteBranch(ctx, r.RepoID, src.Branch, project, repoName)
		}
		if errors.Is(err, githost.ErrRefMoved) {
			s.log().Info("a finalized release's source branch moved after folding and is kept", "request", r.QualifiedID, "branch", src.Branch)
			continue
		}
		if err != nil {
			s.log().Warn("a finalized release's source branch could not be deleted", "request", r.QualifiedID, "branch", src.Branch, "error", err)
		}
	}
}

// waitRelease keeps a release where it is, saying why, until a later pass.
func (s *Service) waitRelease(ctx context.Context, rel store.ReleaseRelease, why string) error {
	from := rel.Stage
	rel.Detail, rel.DueAt = ptr(clip(why)), ptr(now().Add(releaseRetry))
	return s.saveRelease(ctx, s.queries(), from, rel)
}

// pendingRelease records why a release is actively in progress (for example its
// release commit step running) without setting an error-retry due_at backoff,
// so completion wakes advance it at once.
func (s *Service) pendingRelease(ctx context.Context, rel store.ReleaseRelease, why string) error {
	detail := clip(why)
	if text(rel.Detail) == detail && rel.DueAt == nil {
		return nil
	}
	from := rel.Stage
	rel.Detail, rel.DueAt = ptr(detail), nil
	return s.saveRelease(ctx, s.queries(), from, rel)
}

// failRelease ends a release attempt that did not tag: the release row is
// FAILED and the request FAILED with the reason. retryable lets a later
// pass try again at the same fold; a new fold re-arms the request anyway.
// A row that reached its tag never goes back: it is left as it is.
func (s *Service) failRelease(ctx context.Context, rel store.ReleaseRelease, stop halt) error {
	why, retryable := stop.why, stop.retryable
	if rel.TaggedAt != nil || rel.ReleaseSha != nil || !slices.Contains([]string{StagePlanned, StageCutting, StageFailed, StageSuperseded}, rel.Stage) {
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
		// tagging_sha is kept: a tag of the name that is out on exactly it
		// is this release's, and a retry adopts it rather than stamping a
		// second version (qits-3966). A new stamp clears it.
		rel.Stage, rel.Detail, rel.Failure = StageFailed, ptr(clip(why)), &stop.kind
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
	return s.saveReleaseAt(ctx, q, from, rel, now())
}

func (s *Service) saveReleaseAt(ctx context.Context, q *store.Queries, from string, rel store.ReleaseRelease, updatedAt time.Time) error {
	gen := rel.GeneratedFiles
	if rel.Stage == StageFinalized || rel.Stage == StageSuperseded {
		gen = nil
	}
	n, err := q.SaveRelease(ctx, store.SaveReleaseParams{ID: rel.ID, Stage: rel.Stage, Version: rel.Version, GoVersion: rel.GoVersion,
		Tag: rel.Tag, Plan: rel.Plan, Attempts: rel.Attempts, ReleaseSha: rel.ReleaseSha, TaggedAt: rel.TaggedAt,
		PublishState: rel.PublishState, PublishDetail: rel.PublishDetail, DeployState: rel.DeployState, DeployDetail: rel.DeployDetail,
		MergedSha: rel.MergedSha, MergedAt: rel.MergedAt, Detail: rel.Detail, DueAt: rel.DueAt, UpdatedAt: updatedAt,
		TaggingSha: rel.TaggingSha, Failure: rel.Failure, GeneratedFiles: gen, FromStage: from})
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
	applyAttemptTiming(&before, &after, after.UpdatedAt)
	n, err := q.SetRequestStateFrom(ctx, store.SetRequestStateFromParams{
		ID: after.ID, State: after.State, Detail: after.Detail, UpdatedAt: after.UpdatedAt,
		AttemptStartedAt: after.AttemptStartedAt, AttemptFinishedAt: after.AttemptFinishedAt,
		FromState: before.State,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return errMoved
	}
	if before.State == after.State {
		return nil
	}
	if err := s.announceState(ctx, q, after, before.State, box); err != nil {
		return err
	}
	return s.concluded(ctx, q, after, box)
}
