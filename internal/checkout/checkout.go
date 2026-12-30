// Package checkout is a request's standing checkout (feature qits-3376): the
// volume qits-system holds for the request's whole life, its one object
// store, and one worktree for the fold and each automation, so they
// move and run at the same time without touching each
// other's files. A moved worktree runs its checkout and dependency steps at
// once, each as a RELEASE lease of 0 MB: no step here waits for build
// memory.
//
// Everything is driven from the database by Pass, run on a ticker and at
// once when Kick is called: it owes every open request a volume, holds it,
// lines the worktrees up with the fold, plans each move's steps, and follows
// each step's lease to its verdict. The volume goes when the request ends.
// A hold or release that fails is tried again; a step whose lease ends
// without a verdict is run again a bounded number of times.
//
// Nothing here pushes, tags, merges or publishes: it reads the githost and
// writes only into the request's volume.
package checkout

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Githost is what the checkout asks the githost. *githost.Client is one.
type Githost interface {
	File(ctx context.Context, repoID, rev, path string) (string, error)
	Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error)
	// ChangesFrom is Changes from its offset-th file on (qits-4002).
	ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (githost.Changes, error)
	// ProjectRepositories and Tags find the pact parity check's
	// counterpart and its newest release.
	ProjectRepositories(ctx context.Context, project string) ([]githost.Repository, error)
	Tags(ctx context.Context, repoID string) ([]string, error)
	// Submodule reads the gitlink a submodule step checks out: against
	// the empty tree, the pin at the commit (qits-3376).
	Submodule(ctx context.Context, repoID, commit, base, path string) (githost.Submodule, error)
}

// The worktree states, by the document's enum: one it lacks does not compile
// (qits-5146).
var (
	// Waiting: moved; its steps are not planned yet.
	Waiting = apigen.ReleaseWorktreeDtoStateWaiting.String()
	// InCheckout, InDependencies, InBuild and InAutomation: a step of that
	// phase is next or runs. Only the fold's worktree builds.
	InCheckout     = apigen.ReleaseWorktreeDtoStateCheckout.String()
	InDependencies = apigen.ReleaseWorktreeDtoStateDependencies.String()
	InBuild        = apigen.ReleaseWorktreeDtoStateBuild.String()
	InAutomation   = apigen.ReleaseWorktreeDtoStateAutomation.String()
	// Ready: every step of its newest move is done.
	Ready = apigen.ReleaseWorktreeDtoStateReady.String()
	// Failed: a step of its newest move failed, or it cannot be planned.
	Failed = apigen.ReleaseWorktreeDtoStateFailed.String()
	// Left: the source left the request; its steps ended.
	Left = apigen.ReleaseWorktreeDtoStateLeft.String()
	// Lent: the fold's directory is its release's (qits-4251). The worktree
	// is done and keeps its commit until a new fold takes it back.
	Lent = apigen.ReleaseWorktreeDtoStateLent.String()
)

// Defaults of the Service.
const (
	// DefaultMaxAttempts is how often a step whose lease ends without a
	// verdict runs before the step fails.
	DefaultMaxAttempts = 3
	// retryAfter is the first wait before a failed hold or release is tried
	// again; it doubles to maxRetryAfter.
	retryAfter    = 10 * time.Second
	maxRetryAfter = 10 * time.Minute
	// stuckTries is the failed try to release a volume from which one still
	// in use is a warning (qits-4808): the fifth, 150 s after the first by
	// backoff. A container still stops at the first try of almost every
	// request: of 603 volumes in the day to 2026-12-23, half were gone after
	// 12 s, 99 % after 75 s, and 2 took longer than 80 s.
	stuckTries = 5
)

// stuckNote starts the detail of a volume still in use from stuckTries on.
const stuckNote = "The volume is still in use minutes after its leases were ended; it is asked again: "

// Credentials are qits-idp's commissioned tokens. *idptokens.Client is one.
type Credentials interface {
	Commission(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error)
	// CommissionBound is Commission that never drops the repository claim:
	// a fetch-only step's repo-read token is asked for this way.
	CommissionBound(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error)
	Delete(ctx context.Context, tokenID string) bool
	List(ctx context.Context) ([]idptokens.Live, bool)
}

// Gates are the gates of a fold, which decide when its build may start and
// what its verdict means for the request. *requests.Service is one.
type Gates interface {
	// MayBuild says whether the gates before the build let it start.
	MayBuild(ctx context.Context, requestID, sha string) (ok bool, why string, err error)
	// AwaitsApproval says whether the fold passed its build and waits for
	// an approval not given yet: the one gate that ends its container
	// (qits-4250).
	AwaitsApproval(ctx context.Context, requestID, sha string) (bool, error)
	// EvaluateAll reads every fold's gates again and moves its request.
	EvaluateAll(ctx context.Context) error
}

// Poms reads a released pom by its coordinates; nil, nil when no
// repository holds it. *mavenpoms.Client is one.
type Poms interface {
	Pom(ctx context.Context, group, artifact, version string) ([]byte, error)
}

// Service runs the standing checkouts.
type Service struct {
	DB      *db.Pool
	Githost Githost
	// Releases are the githost reads of the publish phase; nil runs no
	// publish phase (a release with artifacts fails, saying so).
	Releases ReleaseReads
	// Builds builds a release's images; nil is NoImageBuilds (every image
	// keeps its release BLOCKED).
	Builds ImageBuilds
	System system.System
	// TargetNames are the targets' names by their ids, for the reads; without
	// it they name a target by its id alone.
	TargetNames func(ctx context.Context) map[string]string
	// SharedBuilders names the targets whose image builds use the node's
	// shared builder (qits-5447); "*" is every one, none by default.
	SharedBuilders []string
	// HasImageBuilder says whether the target with the id has an image builder of this
	// service that takes builds now (internal/imagebuilder, qits-5760); nil: none has.
	HasImageBuilder func(ctx context.Context, targetID string) bool
	// ContainerBuilder says whether the container mounts the socket of its node's image
	// builder while that is switched on, and whether that one takes builds now (qits-5342);
	// nil: none does.
	ContainerBuilder func(ctx context.Context, containerID, targetID string) (mounts, ready bool)
	known            knownNames
	ends             toldEnds
	// OnChange, when set, is called after each write of a step run, a worktree
	// or a volume (internal/feed); it must not wait.
	OnChange func()
	Events   *events.Publisher
	// Credentials commissions the token of each checkout step and deletes
	// it when the step's lease ends.
	Credentials Credentials
	Platform    Platform
	// Gates decide when a fold's build starts, and read its verdict.
	Gates Gates
	// Automations derive what an automation's publish step may commit; nil
	// fails every publish step (feature qits-3378).
	Automations AutomationRules
	// AutomationSteps, when set, answers a kind's steps in place of the
	// catalogue's (a test's kinds).
	AutomationSteps func(kind string) ([]dsl.PlanStep, bool)
	// ToolsImage is the image, under qits/build-images/, that carries this
	// service's binary for the checks and the report collection that run
	// in a step (QITS_RELEASE_TOOLS_IMAGE). Without it the check cannot run, and a
	// worktree fails at it: no build starts before it passed.
	ToolsImage string
	// Images pins each step image to the digest its tag names (qits-3377):
	// a target's runner pulls an image only when the node lacks it, so a
	// lease that named a tag such as ci-slot:latest would run whatever the
	// node pulled first, for good. Nil starts a step with its image as
	// named (tests).
	Images imagepins.Pinner
	// Holdings says what qits-artifacts holds of a release, for a publish
	// step whose log could not be read (qits-5285). Nil never answers, so
	// such a step fails.
	Holdings Holdings
	// HostClaims asks qits-deployments whether the fold's deployments.yml
	// would be refused at deploy for its host (qits-4001); the build's
	// `check application consistency` fails on a refusal. Nil: not asked.
	HostClaims HostClaims
	// Artifacts and Projects read which go and npm artifacts the
	// repositories of other projects release, for `check lockfile origins`
	// of a request of the project qits (qits-5177, foreignEnv). Nil: the
	// step is told they are unknown and checks the origins alone.
	Artifacts Artifacts
	Projects  ProjectList
	// Poms reads released Maven poms: the BOMs a Maven module of a release
	// imports, so its published pom names every dependency's version
	// (qits-3888). Nil: a module whose dependency needs one is refused.
	Poms Poms
	// SigningKeys is the platform's Android signing key, which the release
	// worktree's sign step is handed (qits-4187). Nil: an APK release fails
	// as with no key stored.
	SigningKeys SigningKeys
	// Tickets files the tickets of flaky tests (qits-4741). Nil: none are.
	Tickets Tickets
	Log     *slog.Logger
	// Lifetime is the process's lifetime; once it ends, a cancelled pass is
	// the shutdown and is logged at INFO. Nil: never shutting down.
	Lifetime context.Context
	// MaxAttempts: DefaultMaxAttempts when 0.
	MaxAttempts int
	// StartTimeout is how long a step's lease may stay granted and not
	// started (QITS_RELEASE_STEP_START_TIMEOUT): DefaultStartTimeout when 0.
	StartTimeout time.Duration
	// IdleCap is how long a request's container may idle at the memory
	// floor before it ends (QITS_RELEASE_CONTAINER_IDLE_CAP, qits-4250):
	// DefaultIdleCap when 0.
	IdleCap time.Duration
	// TransientGrace is how long periodic read/retry failures log at INFO
	// before escalating once to an actionable WARN (qits-5517):
	// defaultTransientGrace (90s) when 0.
	TransientGrace time.Duration
	// GitUnconfined has the checkout steps run git without the kernel's
	// confinement (QITS_RELEASE_CONFINE_GIT=false, qits-4252).
	GitUnconfined bool
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// OnWorktreeSettled, when set, is called when a worktree reaches READY or FAILED
	// so the automations loop wakes without waiting for its next tick.
	OnWorktreeSettled func()
	// OnReleaseProgress, when set, is called when release-phase work progresses
	// (a RELEASE or RELEASE_COMMIT worktree settles, publish artifacts enters its
	// image hold, or an own-container image build exits) so requests.ReleasePass
	// wakes at once instead of waiting for FoldInterval.
	OnReleaseProgress func()

	// foreign is the foreign set foreignEnv read last (qits-5177).
	foreign foreignCache

	mu sync.Mutex
	// logsPruned is when the kept logs of image builds were last pruned.
	logsPruned time.Time
	// reportsPruned is when the stored reports were (keepReports).
	reportsPruned time.Time
	pipe          *pipeline
	plans         map[string]cachedPlan
	// staging is stagingRefusal by "<repository id>@<commit>".
	staging map[string]string
	// manifests are the bound manifests of release commits (manifest).
	manifests map[string]cachedManifest
	// pins are the digests of a request's step images, by request id and
	// then image as named: one digest for every step of a request.
	pins map[string]map[string]string
	kick chan struct{}
	once sync.Once
	// passed, set by the tests alone, is told of every pass Run made, and
	// whether it held the lock.
	passed func(ran bool)
	// checked is when each held volume was last asked whether qits-system
	// lost it (qits-3962), by work key; moved the requests whose volume was
	// held anew in this pass, whose steps the pass then leaves alone.
	checked map[string]time.Time
	moved   map[string]bool
	// waiting is the step each request was seen waiting with for memory or
	// a builder on its node, with no step running, and since when
	// (qits-3964, qits-3997, moves.go).
	waiting map[string]roomWaitSince
	// offers is since when each request that waits for a place could take a
	// free one (placeOffers); refused is since when the node each request
	// moves to refuses it (hold). Both qits-4373.
	offers  map[string]placeOffer
	refused map[string]time.Time
	// transient gates periodic read/retry failures from INFO to WARN after
	// transientGrace (qits-5517).
	transient transientTracker
}

func (s *Service) queries() *store.Queries { return store.Open(s.DB) }

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	t := time.Now()
	if s.Now != nil {
		t = s.Now()
	}
	return t.UTC().Truncate(time.Microsecond)
}

func (s *Service) maxAttempts() int32 {
	if s.MaxAttempts > 0 {
		return int32(s.MaxAttempts)
	}
	return DefaultMaxAttempts
}

// Pass does one round of everything owed: volumes, worktrees, plans and
// steps. A failure that is not about one item (a list the database does
// not answer, an ended context) ends the pass and is answered; every other
// failure is stored on its row and tried again on a later pass.
//
// A failure of one item (a volume, a request, a worktree, a fold) does not
// stop the others or the later phases (qits-3634): a row the database
// refuses would otherwise fail every later pass at the same place, and
// nothing behind it would move. The pass answers those failures joined,
// each naming its item, once everything else is done.
//
// One pass runs at a time across replicas (an advisory lock); a pass that
// finds one running does nothing, and Run makes it again soon.
func (s *Service) Pass(ctx context.Context) error {
	_, err := s.pass(ctx)
	return err
}

// pass is Pass. ran is false when another holder had the lock.
func (s *Service) pass(ctx context.Context) (ran bool, err error) {
	// Before the lock: every replica announces steps (a cancel, a rerun).
	s.refreshTargetNames(ctx)
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "checkout-pass")
	if err != nil || !ok {
		return false, err
	}
	defer unlock()
	phases := []func(context.Context) error{s.endMovedImages, s.volumes, s.volumesLost, s.sync, s.replanStale, s.plan}
	if s.pipe != nil {
		// What the pipeline holds in this process is held up against the
		// store before any step is followed or started (qits-3876), and
		// the standing release preparer's image digest is kept current.
		// Then the commands' states are read at once, for this pass only
		// (qits-4220).
		defer s.pipe.endPass()
		phases = append(phases, s.pipe.prune, s.pipe.syncPreparer, s.pipe.readStates)
	}
	phases = append(phases, s.steps)
	if s.pipe != nil {
		phases = append(phases, s.pipe.tryPendingImages)
	}
	phases = append(phases, s.volumesAnew, s.volumesMove, s.sweep, s.verdicts, s.phaseEndsOwed, s.revoke, s.pruneImageLogs, s.keepReports)
	if s.pipe != nil {
		phases = append(phases, s.pipe.barriers, s.pipe.daemonWaits, s.pipe.syncPreparer, s.pipe.watchExchange)
	}
	var failed []error
	for _, phase := range phases {
		if err := phase(ctx); err != nil {
			failed = append(failed, err)
			if ctx.Err() != nil || !onlyItems(err) {
				return true, errors.Join(failed...)
			}
		}
	}
	return true, errors.Join(failed...)
}

// itemError is the failure of one item of a phase: the pass goes on
// without it.
type itemError struct {
	item string
	err  error
}

func (e itemError) Error() string { return e.item + ": " + e.err.Error() }
func (e itemError) Unwrap() error { return e.err }

// items collects the failures of a phase's items.
type items []error

// add records err as item's failure. It answers err as it is when ctx
// ended, which ends the phase: every later item would fail the same way.
func (f *items) add(ctx context.Context, item string, err error) error {
	if ctx.Err() != nil {
		return err
	}
	*f = append(*f, itemError{item: item, err: err})
	return nil
}

// err is every item's failure joined; nil when none failed.
func (f items) err() error { return errors.Join(f...) }

// onlyItems says whether err is made of item failures only.
func onlyItems(err error) bool {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			if !onlyItems(e) {
				return false
			}
		}
		return true
	}
	_, ok := err.(itemError)
	return ok
}

// lockRetry is how soon Run passes again when another holder had the lock.
const lockRetry = 200 * time.Millisecond

// Run passes every interval, and at once when Kick is called, until ctx ends.
// A pass that found the lock taken is made again after lockRetry: its holder,
// the pass of another process or a cancel, may have read the state before the
// change this one was woken for, and nobody else may know of it (qits-5591).
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		ran, err := s.pass(ctx)
		if err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "a checkout pass failed; the next one tries again", "error", err)
		}
		if s.passed != nil {
			s.passed(ran)
		}
		var again <-chan time.Time
		if !ran && err == nil {
			again = time.After(lockRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kicks():
		case <-again:
		}
	}
}

// Kick asks Run to pass now.
func (s *Service) Kick() {
	select {
	case s.kicks() <- struct{}{}:
	default:
	}
}

func (s *Service) kicks() chan struct{} {
	s.once.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

func (s *Service) releaseProgress() {
	if s.OnReleaseProgress != nil {
		s.OnReleaseProgress()
	}
}

// orphanAge is how old a token of this service's must be before the sweep
// deletes it for want of a step: a token is commissioned a moment before
// its step stores its id.
const orphanAge = 2 * time.Minute

// revoke deletes the tokens of steps that hold no lease any more, and the
// tokens of this service's checkout steps that no step holds (a step that
// stopped between commissioning and storing). A delete that fails is
// tried again on the next pass.
func (s *Service) revoke(ctx context.Context) error {
	q := s.queries()
	gone, err := q.ListCredentialsToRevoke(ctx)
	if err != nil {
		return err
	}
	for _, g := range gone {
		if !s.Credentials.Delete(ctx, g.CredentialID) {
			s.log().Warn("a step's token could not be deleted; the next pass tries again", "step", g.ID)
			continue
		}
		if err := q.SetStepCredential(ctx, store.SetStepCredentialParams{ID: g.ID}); err != nil {
			return err
		}
	}
	live, ok := s.Credentials.List(ctx)
	if !ok {
		return nil
	}
	held, err := q.ListLiveCredentials(ctx)
	if err != nil {
		return err
	}
	for _, l := range live {
		if (l.ContextKind == CredentialKind || l.ContextKind == ReadCredentialKind) && strings.HasPrefix(l.ContextID, "rel-") && !slices.Contains(held, l.TokenID) &&
			l.CreatedAt.Before(s.now().Add(-orphanAge)) {
			s.Credentials.Delete(ctx, l.TokenID)
		}
	}
	return s.revokeImages(ctx, live)
}

// revokeImages deletes the tokens of live whose image build ended or is gone
// (qits-4733): an ask that was cut off leaves one no build names. While the
// build is BUILDING every token of it stays, as the running one may be any.
func (s *Service) revokeImages(ctx context.Context, live []idptokens.Live) error {
	for _, l := range live {
		if l.ContextKind != CredentialKind || !imageOwnerRefRule.MatchString(l.ContextID) || !l.CreatedAt.Before(s.now().Add(-orphanAge)) {
			continue
		}
		b, err := s.queries().GetImageBuild(ctx, l.ContextID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if b.State != ImageBuilding {
			s.Credentials.Delete(ctx, l.TokenID)
		}
	}
	return nil
}

// backoff is the wait before the next try after attempts failed ones.
func backoff(attempts int32) time.Duration {
	d := retryAfter
	for i := int32(1); i < attempts && d < maxRetryAfter; i++ {
		d *= 2
	}
	return min(d, maxRetryAfter)
}

// volumes owes every open request a volume, holds the owed ones, and lets
// the volumes of ended requests go, and of REJECTED ones with nothing to
// run (qits-3998): those hold their node's place for nothing until a push,
// a rerun or an approval, which owes them a volume again.
func (s *Service) volumes(ctx context.Context) error {
	q := s.queries()
	if _, err := q.EnsureVolumes(ctx, requests.VolumeStates); err != nil {
		return err
	}
	revived, err := q.ReviveVolumes(ctx, requests.VolumeStates)
	if err != nil {
		return err
	}
	for _, v := range revived {
		s.log().Info("a request that was rejected has work again; its volume is held anew", "workKey", v.WorkKey)
	}
	ended, err := q.ListVolumesOfEndedRequests(ctx, requests.VolumeStates)
	if err != nil {
		return err
	}
	var failed items
	for _, v := range ended {
		if err := s.volumeQueueWait(ctx, v.RequestID, false); err != nil {
			if err := failed.add(ctx, "volume "+v.WorkKey, err); err != nil {
				return err
			}
			continue
		}
		if err := s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleasing.String(), nil, 0, s.now()); err != nil {
			if err := failed.add(ctx, "volume "+v.WorkKey, err); err != nil {
				return err
			}
		}
	}
	due, err := q.ListDueVolumes(ctx, s.now())
	if err != nil {
		return err
	}
	// Requests are admitted by priority, then in the order they opened
	// (qits-3950): the first owed volume is asked for first, and once one
	// waits, none behind it takes a place it could use this pass, so a place
	// that frees goes to the highest-priority, oldest request that waits. One
	// that requires a capability holds up only the nodes that report it
	// (qits-4378).
	ranks := map[string]int{}
	for _, v := range due {
		if v.State == apigen.ReleaseVolumeStateCommissioning.String() {
			if ranks[v.RequestID], err = s.rank(ctx, v.RequestID); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(due, func(a, b store.ReleaseVolume) int {
		if a.State != b.State {
			return strings.Compare(a.State, b.State)
		}
		if ranks[a.RequestID] != ranks[b.RequestID] {
			return ranks[b.RequestID] - ranks[a.RequestID]
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	// waits is what each request that found no place this pass requires, and why the detail
	// of the one that all behind it wait for.
	var waits [][]string
	var why *string
	for _, v := range due {
		switch v.State {
		case apigen.ReleaseVolumeStateCommissioning.String():
			if v.MoveTo == nil && waitsBehind(waits, nil) {
				// Every release target is already busy this pass: record that
				// this queued request is waiting for a place too (qits-4151).
				// A volume it gives back goes all the same (qits-4373).
				if err = s.volumeQueueWait(ctx, v.RequestID, true); err == nil {
					var done bool
					if done, err = s.purgeOld(ctx, &v); err == nil && done && why != nil && !sameText(v.Detail, why) {
						err = s.setVolume(ctx, v, v.State, why, v.Attempts, v.DueAt)
					}
				}
				break
			}
			// A request that moves to a node it names has its place there
			// (placesFree): it does not wait behind the queue (qits-4373).
			s.lateMove(v)
			var full bool
			full, err = s.hold(ctx, v, waits)
			if full {
				// The plan is read already (hold). Should it not be any
				// more, the request holds up every other one.
				requires, _ := s.requiresOf(ctx, v.RequestID)
				waits = append(waits, requires)
				if why == nil && len(requires) == 0 {
					if now, err := q.GetVolume(ctx, v.RequestID); err == nil {
						why = now.Detail
					}
				}
			}
		case apigen.ReleaseVolumeStateReleasing.String():
			err = s.release(ctx, v)
		}
		if err != nil {
			if err := failed.add(ctx, "volume "+v.WorkKey, err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// rank is the request's priority, higher first (requests.Rank), read
// from its sources now: a change re-ranks its work at once (qits-3950).
func (s *Service) rank(ctx context.Context, requestID string) (int, error) {
	sources, err := s.queries().ListSources(ctx, requestID)
	if err != nil {
		return 0, err
	}
	return requests.Rank(sources), nil
}

// waitsBehind says whether a request that requires requires can only run
// where one of waits, the requests ahead that found no place, waits for one:
// every node that takes it takes that one too.
func waitsBehind(waits [][]string, requires []string) bool {
	return slices.ContainsFunc(waits, func(ahead []string) bool {
		return !slices.ContainsFunc(ahead, func(c string) bool { return !slices.Contains(requires, c) })
	})
}

// targetsBusy is the detail of a volume that waits for a place on a
// release target (qits-3950), one that reports requires (qits-4378). busy says what each
// node has to do, when that is known (system.Busy).
func targetsBusy(requires []string, busy error) string {
	which := ""
	if len(requires) > 0 {
		which = " that reports " + strings.Join(requires, ", ")
	}
	var nodes *system.Busy
	if errors.As(busy, &nodes) {
		return "No node" + which + " takes a request now; this one waits for a place. " + nodes.Nodes
	}
	return "Every release target" + which + " runs as many requests as it can at once; this one waits for a place."
}

// capabilityWait is the detail of a volume that waits for a target that
// reports what the request's release.yml requires (qits-4173).
func capabilityWait(err error) string {
	var c *system.CapabilityError
	if errors.As(err, &c) && c.Target == "" {
		return "No connected release target reports " + strings.Join(c.Requires, ", ") +
			", which .config/qits/release.yml requires; this one waits for one."
	}
	return "Waits for a release target that reports what .config/qits/release.yml requires: " + err.Error()
}

// requiresOf is release.yml's requires: of the request's repository at
// its fold (qits-4173): the capabilities its work volume's target, and so
// every lease of it, must report. A request not folded yet requires none,
// and so does every request of a service that reads no repository.
func (s *Service) requiresOf(ctx context.Context, requestID string) ([]string, error) {
	if s.Githost == nil {
		return nil, nil
	}
	r, err := s.queries().GetRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if r.MergedSha == nil || *r.MergedSha == "" {
		return nil, nil
	}
	plan, err := s.planOf(ctx, r, *r.MergedSha)
	if err == nil {
		return plan.Requires, nil
	}
	if errors.Is(err, errUnreachable) {
		// Not read yet: the volume waits, never placed on a guess.
		return nil, err
	}
	// A plan that cannot be made fails the request at planning; what its
	// release.yml requires still places it, and one that cannot be read
	// either requires nothing that could run.
	content, err := s.file(ctx, r.RepoID, *r.MergedSha, dsl.ReleasePath)
	if err != nil {
		return nil, err
	}
	facts, err := dsl.ReadRelease(content)
	if content == nil || err != nil {
		return nil, nil
	}
	return facts.Requires, nil
}

// hold asks qits-system for the volume. A failure is stored and tried again.
// busy says every release target that reports what the request requires is
// full (qits-3950), or its places are kept for the requests ahead of it;
// waits is what those that wait without a volume require (qits-4378).
func (s *Service) hold(ctx context.Context, v store.ReleaseVolume, waits [][]string) (busy bool, err error) {
	if !workKeyRule.MatchString(v.WorkKey) {
		detail := clip("The work key " + v.WorkKey + " is not one qits-system takes; the request runs no steps.")
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(maxRetryAfter))
	}
	// A volume held before goes first (holdAnew, qits-3956).
	if done, err := s.purgeOld(ctx, &v); err != nil || !done {
		return false, err
	}
	// qits-4173: the volume goes only on a target that reports what the
	// repository's release.yml requires. A githost that does not answer
	// places nothing: never a volume on a target its leases are refused on.
	requires, err := s.requiresOf(ctx, v.RequestID)
	if err != nil {
		detail := clip("Waiting to read what .config/qits/release.yml requires; it is read again once the githost answers: " + err.Error())
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	to, full := text(v.MoveTo), false
	if v.MoveTo == nil {
		// qits-4373: never the place a request on its way to a node needs.
		if to, full, err = s.placeLeft(ctx, v, requires, waits); err != nil {
			return false, err
		}
	}
	var held system.Volume
	if full {
		err = system.ErrTargetsBusy
	} else {
		held, err = s.System.HoldVolumeOn(ctx, v.WorkKey, to, v.MoveForce, requires)
	}
	if v.MoveTo == nil && to != "" && system.Unavailable(err) {
		// The place placeLeft chose is gone again: it waits its turn.
		err = system.ErrTargetsBusy
	}
	if system.InUse(err) {
		// Not a failure: the runner still purges the old volume. The node
		// the request moves to is kept (qits-4373).
		return false, s.waitPurge(ctx, v, "The new volume is held once the old one is purged: "+err.Error())
	}
	if v.MoveTo != nil && errors.Is(err, system.ErrCapabilityUnavailable) {
		// The node it moves to does not report what release.yml requires:
		// qits-system places it on one that does.
		detail := clip("The node the request moves to cannot take it; qits-system places it: " + err.Error())
		if err := s.queries().ClearVolumeMoveTo(ctx, v.RequestID); err != nil {
			return false, err
		}
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts, s.now())
	}
	if errors.Is(err, system.ErrCapabilityUnavailable) {
		// Not a failure either: no connected target reports what the
		// request requires (qits-4173). It waits unprovisioned with that
		// reason, its release timer paused as in the queue, and is asked
		// again soon. It does not stop the requests behind it: they may
		// run on the targets it cannot.
		if qerr := s.volumeQueueWait(ctx, v.RequestID, true); qerr != nil {
			return false, qerr
		}
		detail := clip(capabilityWait(err))
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, 0, s.now().Add(retryAfter))
	}
	if v.MoveTo != nil && system.Unavailable(err) && s.moveWaits(ctx, v) {
		// qits-4373: the node is full, or its CPUs are busy, just now.
		if qerr := s.volumeQueueWait(ctx, v.RequestID, true); qerr != nil {
			return false, qerr
		}
		detail := clip("The node the request moves to takes no more requests just now; it is asked again: " + err.Error())
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts, s.now().Add(purgeRetry))
	}
	if v.MoveTo != nil && (system.Unavailable(err) || system.NoTarget(err)) {
		// qits-3964: the node it moves to went away, or (qits-4022) holds
		// as many requests as it builds at once for movePatience:
		// qits-system places it, and it waits in the queue at its place
		// there while every node is full.
		s.refusedSince(v.RequestID, false)
		detail := clip("The node the request moves to cannot take it now; qits-system places it: " + err.Error())
		s.log().Warn("a move lost its node: the request is placed anew", "workKey", v.WorkKey, "to", *v.MoveTo, "why", err.Error())
		if err := s.queries().ClearVolumeMoveTo(ctx, v.RequestID); err != nil {
			return false, err
		}
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts, s.now())
	}
	if errors.Is(err, system.ErrTargetsBusy) {
		// Not a failure: the request waits its turn, unprovisioned, and is
		// asked again on the next pass, oldest first (volumes), so it is
		// placed as soon as a provisioned one ends (qits-3950). Pause its
		// release timer while it waits in the queue (qits-4151).
		if qerr := s.volumeQueueWait(ctx, v.RequestID, true); qerr != nil {
			return true, qerr
		}
		detail := clip(targetsBusy(requires, err))
		return true, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, 0, s.now())
	}
	if errors.Is(err, system.ErrUnnamed) {
		// Held, but not known where (qits-4940): the hold is asked again and
		// answers this same volume, and no step runs before.
		s.log().Warn("a request's volume is held on a target qits-system did not name", "workKey", v.WorkKey, "error", err)
		detail := clip("The volume is held, but its node is not known yet: " + err.Error())
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	if err != nil {
		detail := clip("qits-system did not hold the volume; it is asked again: " + err.Error())
		s.log().Warn("a request's volume could not be held", "workKey", v.WorkKey, "error", err)
		return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	v.TargetID, v.VolumeName = &held.TargetID, &held.VolumeName
	if v.MoveTo != nil {
		s.refusedSince(v.RequestID, false)
		if err := s.queries().ClearVolumeMoveTo(ctx, v.RequestID); err != nil {
			return false, err
		}
		took := time.Duration(0)
		if v.MovedAt != nil {
			took = s.now().Sub(*v.MovedAt)
		}
		s.log().Info("a request moved: its volume is held on the node it was moved to", "workKey", v.WorkKey, "target", held.TargetID, "took", took.Round(time.Second).String())
	}
	// qits-3962: what a step put on the volume counts from now on, and the
	// volume is not asked after again before lostCheckEvery.
	s.checkDue(v.WorkKey)
	if err := s.queries().SetVolumeHeldAt(ctx, store.SetVolumeHeldAtParams{RequestID: v.RequestID, HeldAt: ptr(s.now())}); err != nil {
		return false, err
	}
	if err := s.volumeQueueWait(ctx, v.RequestID, false); err != nil {
		return false, err
	}
	return false, s.setVolume(ctx, v, apigen.ReleaseVolumeStateHeld.String(), nil, 0, s.now())
}

// moveWaits says whether v goes on asking for the node it moves to, which
// refused it: for movePatience, while the node is there. Refused also says
// that a node is offline, quarantined or in maintenance; only its room tells
// (Room.Away). A room not read is no reason to give up the node.
func (s *Service) moveWaits(ctx context.Context, v store.ReleaseVolume) bool {
	named := func(r system.Room) bool { return r.TargetID == *v.MoveTo }
	if rooms, err := s.System.Room(ctx, false); err == nil || system.IsPartial(err) && slices.ContainsFunc(rooms, named) {
		s.transient.ok(transientNodesRoom)
		if !slices.ContainsFunc(rooms, func(r system.Room) bool { return named(r) && r.Away == "" }) {
			return false
		}
	}
	return s.now().Sub(s.refusedSince(v.RequestID, true)) < movePatience
}

// refusedSince is since when the node the request moves to refuses it: now
// for the first refusal. refused false forgets it.
func (s *Service) refusedSince(requestID string, refused bool) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.refused[requestID]
	switch {
	case !refused:
		delete(s.refused, requestID)
	case !ok:
		if s.refused == nil {
			s.refused = map[string]time.Time{}
		}
		since = s.now()
		s.refused[requestID] = since
	}
	return since
}

// release ends the request's live steps, then every lease of this service
// left on the volume, and then lets the volume go. A step still ending, a
// lease not ended, a volume still in use or a failed call is tried again.
// A REJECTED request's worktrees keep their verdicts (qits-3998): it may
// be run again, and then holds a new volume.
func (s *Service) release(ctx context.Context, v store.ReleaseVolume) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, v.RequestID)
	if err != nil {
		return err
	}
	if r.State != requests.Rejected {
		worktrees, err := q.ListWorktrees(ctx, v.RequestID)
		if err != nil {
			return err
		}
		for _, w := range worktrees {
			if err := s.leave(ctx, w, "the request ended"); err != nil {
				return err
			}
		}
	}
	live, err := q.ListLiveStepsOfRequest(ctx, v.RequestID)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		detail := "Waiting for the request's steps to end before the volume goes."
		return s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleasing.String(), &detail, v.Attempts, s.now().Add(retryAfter))
	}
	if s.pipe != nil {
		if err := s.pipe.endRequest(ctx, v.RequestID); err != nil {
			detail := clip("The request's container could not be ended; it is ended again: " + err.Error())
			return s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleasing.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
		}
	}
	if !atNodes(v) && !s.endVolumeLeases(ctx, v.WorkKey) {
		detail := "Waiting to end the request's leases before the volume goes; they are ended again."
		return s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleasing.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	if err := s.System.ReleaseVolume(ctx, v.WorkKey); err != nil {
		detail := clip("qits-system did not let the volume go; it is asked again: " + err.Error())
		switch {
		case !system.InUse(err):
			s.log().Warn("a request's volume could not be released", "workKey", v.WorkKey, "error", err)
		case v.Attempts+1 >= stuckTries:
			detail = clip(stuckNote + err.Error())
			// The stored detail says that it was warned of, also after a restart.
			if !strings.HasPrefix(text(v.Detail), stuckNote) {
				s.log().Warn("a request's volume is still in use minutes after its leases were ended; it is asked again", "workKey", v.WorkKey, "tries", v.Attempts+1, "error", err)
			}
		case v.Attempts == 0:
			// Its container still stops, as after almost every request.
			s.log().Info("a request's volume is still in use; it is asked again", "workKey", v.WorkKey, "why", err.Error())
		}
		return s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleasing.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	s.forgetPins(v.RequestID)
	return s.setVolume(ctx, v, apigen.ReleaseVolumeStateReleased.String(), nil, 0, s.now())
}

func (s *Service) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// setVolume stores the volume's state.
func (s *Service) setVolume(ctx context.Context, v store.ReleaseVolume, state string, detail *string, attempts int32, due time.Time) error {
	detail = safe(detail)
	v.State, v.Detail, v.Attempts, v.DueAt, v.UpdatedAt = state, detail, attempts, due, s.now()
	defer s.changed()
	return s.queries().UpdateVolume(ctx, store.UpdateVolumeParams{
		RequestID: v.RequestID, State: v.State, TargetID: v.TargetID, VolumeName: v.VolumeName,
		Attempts: v.Attempts, Detail: v.Detail, DueAt: v.DueAt, UpdatedAt: v.UpdatedAt,
	})
}

func sameText(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func ptr[T any](v T) *T { return &v }

// safe is a detail as it may be stored: through clip. Every store of a
// detail goes through it, whatever made the text.
func safe(detail *string) *string {
	if detail == nil {
		return nil
	}
	return ptr(clip(*detail))
}

// clip makes text fit for a detail: every bearer in it redacted, no NUL
// byte and nothing that is not UTF-8 (store.Text), at most 1000 bytes cut
// on a character's boundary. Every detail is stored through it, so a token
// in a step's log or an error never reaches a detail, an event or an API
// answer, and a NUL in a log never fails the pass that stores it
// (qits-3634).
func clip(s string) string {
	s = store.Text(redact(s))
	if len(s) > 1000 {
		cut := 1000
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut] + "…"
	}
	return s
}

// UsePipeline runs the steps as commands in t: in the target's standing
// preparer and in one container per request (qits-3601), at most execs
// commands in one preparer at a time. Call it before the first pass; volumes
// stay qits-system's.
func (s *Service) UsePipeline(t target.Target, execs int) {
	s.pipe = newPipeline(s, s.System, t, execs)
	s.System = s.pipe
}
