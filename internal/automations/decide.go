package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"

	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The states of a kind at a fold (Java AutomationState). NOT_APPLICABLE
// is stored too, so the list names every kind.
const (
	Requested     = "REQUESTED"
	Running       = "RUNNING"
	Committed     = "COMMITTED"
	Fresh         = "FRESH"
	Failed        = "FAILED"
	Superseded    = "SUPERSEDED"
	Waiting       = "WAITING"
	Deferred      = "DEFERRED"
	NotApplicable = "NOT_APPLICABLE"
)

// A row's trigger: a fold owed it, or someone asked for it (regenerate, a
// QA rerun) or for it at an earlier fold (qits-4155).
const (
	triggerFold   = "FOLD"
	triggerManual = "MANUAL"
)

// Githost is what the automations read of the githost. *githost.Client is
// one.
type Githost interface {
	File(ctx context.Context, repoID, rev, path string) (string, error)
	Tree(ctx context.Context, repoID, rev string) ([]string, error)
	Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error)
	ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (githost.Changes, error)
	Log(ctx context.Context, repoID, tip, base string) (githost.Log, error)
	ProjectRepositories(ctx context.Context, project string) ([]githost.Repository, error)
	TagList(ctx context.Context, repoID string) ([]githost.Tag, error)
	Branch(ctx context.Context, repoID, name string) (githost.Branch, error)
}

// Runner runs a kind's steps in its worktree: the standing checkout.
type Runner interface {
	// RunAutomation moves the kind's worktree to sha, a new move even at the same
	// sha, so its steps run; it answers the move's generation. A request that
	// holds no landed fold is refused with ErrNoLandedFold.
	RunAutomation(ctx context.Context, requestID, kind, sha string) (int64, error)
	// Outcome reads how the steps of that move ended; Done is false while
	// they run.
	Outcome(ctx context.Context, requestID, kind string, generation int64) (Outcome, error)
	// Stop ends the kind's live steps.
	Stop(ctx context.Context, requestID, kind string) error
	// CheckedOutputs are the output kinds the fold's build checks
	// (check-outputs), from its plan.
	CheckedOutputs(ctx context.Context, r store.ReleaseRequest, sha string) ([]string, error)
}

// ErrNoLandedFold wraps the Runner's refusal to run on a request that holds
// no landed fold: it folds again, or it ended.
var ErrNoLandedFold = errors.New("an automation runs on a landed fold")

// Outcome is how a kind's steps ended.
type Outcome struct {
	Done bool
	// Failure names the step that failed; nil when none did.
	Failure *Failure
	// Summary is the publish step's; nil when it did not run.
	Summary *Summary
	// Left: the kind's worktree was left before the run's steps were
	// planned (qits-4020), so they never run. The run is owed again.
	Left bool
}

// Failure is a failed step, as Java's failure answers it.
type Failure struct {
	Step     string `json:"step"`
	Image    string `json:"image"`
	ExitCode *int32 `json:"exitCode"`
	Excerpt  string `json:"excerpt"`
	// Reason is MEMORY when the kernel killed it for its memory.
	Reason string `json:"reason,omitempty"`
}

// Folder is owed a fold when an automation committed (requests.Service).
type Folder interface {
	OweFold(ctx context.Context, requestID string) error
}

// Service decides each fold's kinds and drives them to an outcome.
type Service struct {
	DB      *db.Pool
	Githost Githost
	Runner  Runner
	Folder  Folder
	Log     *slog.Logger
	// Lifetime is the process's lifetime; once it ends, a cancelled pass is
	// the shutdown and is logged at INFO. Nil: never shutting down.
	Lifetime context.Context
	// States are the request states whose folds the kinds run on.
	States []string
	Now    func() time.Time
	// Domain is QITS_DOMAIN: a bump's npm registry is
	// https://registry.qits.<Domain>.
	Domain string
	// GoModulePrefix is what the platform's Go modules start with.
	GoModulePrefix string
	// Changelogs reads the changelogs a bump's message carries.
	Changelogs Changelogs
	// Registries, when set, is the npm origin a bump's run is told in
	// place of the domain's (a test's own registry).
	Registries func() (registry string)
	// MemoryLimits reads qits-maintenance's memory-limit decisions
	// (qits-3831); unset, a memory-limit run is refused.
	MemoryLimits MemoryLimits
	// Events publishes an automation that ended (ReleaseRequestAutomationChanged).
	Events *events.Publisher
	// OnSettled, when set, is called when an automation settles (FRESH or FAILED)
	// or a fold is decided with no owed automations, so checkout unblocks gated
	// build steps without waiting for StepInterval.
	OnSettled func()

	// OnChange, when set, is called after an automation is written
	// (internal/feed); it must not wait.
	OnChange func()

	kick chan struct{}
	once sync.Once
	// qualifiedIDs are the requests' qualified ids by their ids.
	qualifiedIDs sync.Map
}

func (s *Service) written() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

func (s *Service) settled() {
	if s.OnSettled != nil {
		s.OnSettled()
	}
}

// Ended says whether an automation in state ended its run: with nothing to
// change, with a commit the next fold takes in, or with a failure. Only an
// end is an event (qits-5566); what a kind does before it is read from the
// request's automations.
func Ended(state string) bool { return state == Fresh || state == Committed || state == Failed }

// changed publishes a's row as it now stands, its detail redacted.
func (s *Service) changed(ctx context.Context, a store.ReleaseAutomation) {
	_ = s.Events.Publish(ctx, events.NameAutomationChanged, a.UpdatedAt, AutomationEvent(a, s.qualifiedID(ctx, a.RequestID)))
}

// qualifiedID answers a request's qualified id, read once per request and
// process: it never changes. Empty when the request cannot be read (the
// event goes out without it).
func (s *Service) qualifiedID(ctx context.Context, requestID string) string {
	if id, ok := s.qualifiedIDs.Load(requestID); ok {
		return id.(string)
	}
	r, err := s.q().GetRequest(ctx, requestID)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("an automation's request could not be read; its event names no qualified id", "request", requestID, "error", err)
		}
		return ""
	}
	s.qualifiedIDs.Store(requestID, r.QualifiedID)
	return r.QualifiedID
}

// AutomationEvent is the event of a's row as it stands, its detail
// redacted. qualifiedID is its request's.
func AutomationEvent(a store.ReleaseAutomation, qualifiedID string) events.AutomationChanged {
	var detail *string
	if a.Detail != nil {
		d := redact(*a.Detail)
		detail = &d
	}
	return events.AutomationChanged{ReleaseRequestID: a.RequestID, ReleaseRequestQualifiedID: qualifiedID, AutomationID: a.ID, Kind: a.Kind, FoldSha: a.Sha,
		State: a.State, Detail: detail, ResultSha: a.ResultSha, ChangedAt: events.Instant(a.UpdatedAt)}
}

// Changelogs reads one published changelog; changelogs.ErrNotFound when
// it is not published. *changelogs.Client is one.
type Changelogs interface {
	Changelog(ctx context.Context, repository, version string) (string, error)
}

func (s *Service) q() *store.Queries { return store.Open(s.DB) }

func (s *Service) now() time.Time {
	t := time.Now()
	if s.Now != nil {
		t = s.Now()
	}
	return t.UTC().Truncate(time.Microsecond)
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Pass decides the folds that have no decision yet and drives every kind
// under way. A githost that does not answer leaves a fold to a later pass.
func (s *Service) Pass(ctx context.Context) error {
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "automations-pass")
	if err != nil || !ok {
		return err
	}
	defer unlock()
	todo, err := s.q().ListFoldsToDecide(ctx, s.States)
	if err != nil {
		return err
	}
	for _, r := range todo {
		if err := s.decide(ctx, r); errors.Is(err, errGithost) {
			s.log().Warn("the automations of a fold wait for the githost", "request", r.QualifiedID, "error", err)
		} else if err != nil {
			return err
		}
	}
	if err := s.resume(ctx); err != nil {
		return err
	}
	live, err := s.q().ListLiveAutomations(ctx)
	if err != nil {
		return err
	}
	driveOrder(live)
	for _, row := range live {
		// One automation that cannot be driven holds back no other.
		if err := s.drive(ctx, row.ReleaseAutomation, row.ReleaseRequest); errors.Is(err, errGithost) || errors.Is(err, ErrMaintenance) {
			s.log().Warn("an automation waits for the githost or qits-maintenance", "request", row.ReleaseRequest.QualifiedID, "kind", row.ReleaseAutomation.Kind, "error", err)
		} else if errors.Is(err, ErrNoLandedFold) {
			// The request was listed at a landed fold and left it before the
			// start: a source moved, or it was withdrawn (qits-5281). No fault,
			// and it cannot repeat for this row: the next pass lists the request
			// as it stands, and drive then supersedes the row or leaves it to
			// the next fold's decision. A fold that does not land shows in the
			// request's state, the folder's own log and ReleaseRequestStalled.
			s.log().Info("an automation was not started: its request left the fold; the next pass goes on", "request", row.ReleaseRequest.QualifiedID, "kind", row.ReleaseAutomation.Kind, "reason", err)
		} else if err != nil {
			shutdown.Log(s.log(), s.Lifetime, ctx, err, "an automation could not be driven; the next pass tries again", "request", row.ReleaseRequest.QualifiedID, "kind", row.ReleaseAutomation.Kind, "error", err)
		}
	}
	return nil
}

// resume owes a run again to the kinds drive superseded while their request
// had no landed fold (PENDING, SOURCE_MISSING), once it folded to the same
// commit again: a joined branch the fold already contains, a missing branch
// pushed back (qits-5288). That fold is decided already, so nothing else
// looks at them, and the gate waited for good. A derived kind waits for the
// source kinds, as at a first decision. The run that was under way is not
// taken up: RunAutomation ends it, and only the commit of the new run is
// folded. Each resume needs a new fold, so it cannot go in a circle.
func (s *Service) resume(ctx context.Context) error {
	var derived []string
	for _, k := range Kinds {
		if k.Stage == StageDerived {
			derived = append(derived, k.Name)
		}
	}
	rows, err := s.q().ResumeAutomations(ctx, store.ResumeAutomationsParams{WaitingKinds: derived, States: s.States, At: s.now(),
		Detail: "its request folded to the same commit again; owed a run at this fold"})
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		s.written()
	}
	for _, a := range rows {
		// An open page read the row as superseded, and nothing else tells
		// that it runs after all.
		if a.State == Requested {
			s.changed(ctx, a)
		}
	}
	return nil
}

// driveOrder puts the live rows in the order they are driven: oldest
// first, and within one moment (the rows one decision wrote share their
// time) the source kinds before the derived ones, in the catalogue's
// order. A derived kind waits for the source kinds of its fold, so a
// source kind that settles in this pass frees it in the same pass. The
// database's order of rows with one created_at is no order at all: it
// differed between machines, and a derived kind driven first waited a
// pass longer.
func driveOrder(live []store.ListLiveAutomationsRow) {
	rank := func(kind string) (int, int) {
		i := slices.IndexFunc(Kinds, func(k Kind) bool { return k.Name == kind })
		if i < 0 {
			return 2, 0
		}
		if Kinds[i].Stage == StageDerived {
			return 1, i
		}
		return 0, i
	}
	slices.SortStableFunc(live, func(a, b store.ListLiveAutomationsRow) int {
		if c := a.ReleaseAutomation.CreatedAt.Compare(b.ReleaseAutomation.CreatedAt); c != 0 {
			return c
		}
		as, ai := rank(a.ReleaseAutomation.Kind)
		bs, bi := rank(b.ReleaseAutomation.Kind)
		if as != bs {
			return as - bs
		}
		if ai != bi {
			return ai - bi
		}
		return strings.Compare(a.ReleaseAutomation.ID, b.ReleaseAutomation.ID)
	})
}

// Run passes every interval, and at once when Kick is called, until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.Pass(ctx); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "an automations pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kicks():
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

// ErrGithost wraps a githost read that failed.
var ErrGithost = errors.New("the githost could not be read")

var errGithost = ErrGithost

func githostErr(what string, err error) error { return fmt.Errorf("%w: %s: %v", errGithost, what, err) }

// decide writes each kind's row at r's fold: not applicable, deferred to
// QA, carried over as fresh, or owed a run.
func (s *Service) decide(ctx context.Context, r store.ReleaseRequest) error {
	sha := *r.MergedSha
	q := s.q()
	prev, err := q.NewestDecidedFold(ctx, store.NewestDecidedFoldParams{RequestID: r.ID, Sha: sha})
	hasPrev := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// A fold decided before is one the request came back to (qits-4045):
	// a source left and the fold is the earlier one again. The later fold's
	// decision superseded its kinds, and its output (a bump) is no longer in
	// it; nothing carries over from the fold it left.
	_, err = q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: r.ID, Sha: sha})
	revisit := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var changed []string
	if hasPrev && !revisit {
		c, err := githost.AllChanges(ctx, s.Githost, r.RepoID, sha, prev.Sha)
		if err != nil {
			return githostErr("the changes since the last fold", err)
		}
		if c.Truncated {
			hasPrev = false
		}
		for _, f := range c.Files {
			changed = append(changed, f.Path)
			if f.OldPath != nil {
				changed = append(changed, *f.OldPath)
			}
		}
	}
	facts, err := s.factsOf(ctx, r, sha)
	if err != nil {
		return err
	}
	checked, err := s.Runner.CheckedOutputs(ctx, r, sha)
	if err != nil {
		return githostErr("the fold's plan", err)
	}
	// A fold that adds nothing to main runs no derived kind until a source
	// kind changes that (qits-3995): its request is withdrawn once they
	// settle, and a 6 GB recording of main is no release.
	empty, err := AddsNothing(ctx, q, s.Githost, r, sha)
	if err != nil {
		return err
	}
	var written, ended []store.ReleaseAutomation
	if err := s.locked(ctx, r.RepoID, func(q *store.Queries) error {
		// THE ASK IS READ UNDER THE REPOSITORY'S LOCK (qits-3995): a bump
		// ask stores itself under that lock, and reads this fold's row there
		// to owe it a run. Read before the lock, an ask could land between
		// the read and the rows: the row said "asked for no bump", the ask
		// found no row to owe, and the request was withdrawn as empty.
		bump, err := q.GetDependencyBump(ctx, r.ID)
		switch {
		case err == nil:
			facts.bump = bump.Changes
		case errors.Is(err, pgx.ErrNoRows):
			facts.bump = nil
		default:
			return err
		}
		// The kinds asked for (qits-3831) are read under the same lock: a
		// regenerate stores its ask there.
		if facts.asks, err = q.ListAutomationAsks(ctx, r.ID); err != nil {
			return err
		}
		written, ended, err = s.write(ctx, q, r, sha, prev, hasPrev, revisit, changed, facts, checked, empty)
		return err
	}); err != nil {
		return err
	}
	if len(written)+len(ended) > 0 {
		s.written()
	}
	owed := false
	for _, a := range written {
		// A decision ends no run, but it can refuse one: the outputs do not
		// converge. A kind that carries over ran at an earlier fold.
		if a.State == Failed {
			s.changed(ctx, a)
		}
		if a.State == Requested || a.State == Waiting || a.State == Running {
			owed = true
		}
	}
	if len(written) > 0 && !owed {
		s.settled()
	}
	for _, a := range ended {
		if err := s.Runner.Stop(ctx, r.ID, a.Kind); err != nil {
			return err
		}
	}
	return nil
}

// locked runs fn in one transaction, after locking the repository's counter
// row: the lock every write on the repository's requests takes
// (requests.Service.tx).
func (s *Service) locked(ctx context.Context, repoID string, fn func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	if err := q.EnsureCounter(ctx, repoID); err != nil {
		return err
	}
	if _, err := q.LockRepository(ctx, repoID); err != nil {
		return err
	}
	if err := fn(q); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// write writes the decision of r's fold at sha: each kind's row, the fold's
// own, and the rows of older folds it supersedes. It answers the rows it
// wrote and the ones it ended.
//
// revisit: the request came back to sha, decided before (qits-4045). Its
// rows are decided again, from sha's own facts: a kind FRESH there stays
// (the bump only for the same ask), every other kind is owed anew. Kept as
// they were, its superseded and committed rows held the gate for ever and
// no pass drove them (qsyss-rr-65).
func (s *Service) write(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string, prev store.ReleaseAutomationFold,
	hasPrev, revisit bool, changed []string, facts facts, checked []string, empty bool) (written, ended []store.ReleaseAutomation, err error) {
	applicable := map[string]Kind{}
	for _, k := range Kinds {
		if facts.applies(k) {
			applicable[k.Name] = k
		}
	}
	union := func(derivedOnly bool) []string {
		var globs []string
		for _, k := range applicable {
			if !derivedOnly || k.Stage == StageDerived {
				globs = append(globs, facts.paths(k)...)
			}
		}
		return globs
	}
	// A fold is the automations' own only when it took in their output: one
	// that took in none moved by its sources (a source pushed, main moved on
	// under a release), even when the files it changed are all outputs, such
	// as a release commit's pom versions (qits-3836).
	automationOnly := hasPrev && !revisit && len(changed) > 0 && within(changed, union(false))
	if automationOnly {
		if automationOnly, err = q.AutomationOutputFoldedAt(ctx, store.AutomationOutputFoldedAtParams{RequestID: r.ID, FoldedSha: &sha}); err != nil {
			return nil, nil, err
		}
	}
	var converging convergence
	if automationOnly {
		if converging, err = convergenceAt(ctx, q, r.ID, sha, facts.bump); err != nil {
			return nil, nil, err
		}
	}
	at := s.now()
	sourcesOwed := false
	for _, k := range Kinds {
		state, detail := Requested, "owed a run at this fold"
		kind, ok := applicable[k.Name]
		if revisit && ok {
			if kept, err := s.stillFresh(ctx, q, r, sha, k, facts.bump); err != nil {
				return nil, nil, err
			} else if kept {
				continue
			}
		}
		carried := ""
		if ok && hasPrev && !revisit {
			carried = s.carries(ctx, q, r, prev.Sha, sha, kind, changed, union(kind.Stage == StageDerived), facts.paths(kind), facts.bump)
		}
		deferred := ok && kind.CheckedByQA && !kind.RunsWhenChecked && slices.Contains(checked, k.Name)
		trigger, asked := triggerFold, false
		if deferred && prev.Sha != "" {
			if asked, err = askedAt(ctx, q, r, prev.Sha, k); err != nil {
				return nil, nil, err
			}
		}
		if asked {
			trigger, detail = triggerManual, "asked at an earlier fold (regenerate); its output does not carry over to this fold: owed a run again"
		}
		if deferred && revisit && !asked {
			// Asked for since the request came back here, before this decision
			// (qits-5298): the later fold's decision left no row here under way.
			was, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: sha, Kind: k.Name})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, err
			}
			if was.Trigger == triggerManual && slices.Contains([]string{Requested, Running}, was.State) {
				asked, trigger, detail = true, triggerManual, text(was.Detail)
			}
		}
		stopped := converging.stops(k)
		switch {
		case !ok:
			state, detail = NotApplicable, facts.why(k)
		case deferred && !asked:
			state, detail = Deferred, "QA checks it at this fold (check-outputs); it runs only when asked"
		case carried != "":
			state, detail = Fresh, carried
		case stopped != "":
			state, detail = Failed, stopped
		case kind.Stage == StageDerived && sourcesOwed:
			state, detail = Waiting, "waits until the source automations are fresh"
		case kind.Stage == StageDerived && empty:
			state, detail = Waiting, EmptyFoldDetail
		}
		if kind.Stage == StageSource && (state == Requested) {
			sourcesOwed = true
		}
		var changes []byte
		if k.Name == "dependency-bump" && facts.bump != nil {
			changes = facts.bump
		}
		insert := q.InsertAutomation
		if revisit {
			insert = func(ctx context.Context, p store.InsertAutomationParams) (store.ReleaseAutomation, error) {
				return q.RedecideAutomation(ctx, store.RedecideAutomationParams(p))
			}
		}
		row, err := insert(ctx, store.InsertAutomationParams{ID: uuid.NewString(), RequestID: r.ID, Sha: sha,
			Kind: k.Name, State: state, Detail: &detail, Trigger: trigger, Changes: changes, CreatedAt: at})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil {
			written = append(written, row)
		}
	}
	var prevSha *string
	if hasPrev {
		prevSha = &prev.Sha
	}
	fold := store.InsertAutomationFoldParams{RequestID: r.ID, Sha: sha, PreviousSha: prevSha, AutomationOnly: automationOnly, DecidedAt: at,
		Ask: facts.bump}
	if revisit {
		// The newest decision again: the request is decided once more only
		// when it comes back to another fold.
		_, err = q.RedecideAutomationFold(ctx, store.RedecideAutomationFoldParams(fold))
	} else {
		_, err = q.InsertAutomationFold(ctx, fold)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	ended, err = q.SupersedeAutomations(ctx, store.SupersedeAutomationsParams{RequestID: r.ID, Sha: sha,
		Detail: "superseded: the request moved to the fold " + short(sha), At: at})
	if err != nil {
		return nil, nil, err
	}
	return written, ended, nil
}

// askedAt says whether kind k, one QA checks, was asked for at the fold
// prev and the ask did not fail (qits-4155). A fold is made again from the
// sources alone, so it holds an automation's commit only in the round that
// took it in: deferred again at the next fold, a regenerate's output was
// lost at the next push to a source, and QA failed the request as stale
// until someone asked again (qlana-rr-69). An ask holds for the request: the
// kind is decided as any other kind, carried while the fold holds its output
// and none of its inputs changed, else run again. A kind nobody asked for
// stays deferred: QA runs its script at every fold already, and a second
// run there is the cost deferring avoids (CLI tapes: 6 GB, an hour).
// A failed ask ends it: the request waits for a person, who asks again.
//
// SUPERSEDED at prev is no end of the ask (qits-5296): prev is the newest
// decision, so no later fold took the run over. drive ended it unfinished,
// as the request had no landed fold then, and the kind is owed a run here.
func askedAt(ctx context.Context, q *store.Queries, r store.ReleaseRequest, prev string, k Kind) (bool, error) {
	was, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: prev, Kind: k.Name})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return was.Trigger == triggerManual && slices.Contains([]string{Requested, Running, Waiting, Committed, Fresh, Superseded}, was.State), nil
}

// stillFresh says whether kind k's row at sha, a fold the request came back
// to, is FRESH there still: its output is in sha, and the bump's only for
// the ask it ran.
func (s *Service) stillFresh(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string, k Kind, bump []byte) (bool, error) {
	was, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: sha, Kind: k.Name})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return was.State == Fresh && (k.Name != "dependency-bump" || SameChanges(was.Changes, bump)), nil
}

// carries says why a kind's state carries from the previous fold, or ""
// when it does not (Java's carry-over): it was FRESH or COMMITTED there, and
// no changed path is one of its inputs, or, for a kind without inputs,
// every changed path is the automations' own output. The dependency bump
// carries only when the request's ask is the list it ran with there: a
// newer ask runs it again (qits-3933).
//
// The paths of the kind's own commit, which this fold (sha) took in, are no
// changed input of it (qits-4154): its run made them from the inputs it
// read, and a run again makes them again. golden-recordings read
// **/*.json, which matches their own pacts/*.json: they ran once more at
// the fold of their own commit, and the breaker failed them there.
//
// Any other change of the kind's own paths (own) means the fold does not
// hold what its run left, and the kind never carries (qits-4155): a source
// changed them, or the fold was made again from the sources alone (Rebuild)
// and left out the commit an earlier fold took in.
func (s *Service) carries(ctx context.Context, q *store.Queries, r store.ReleaseRequest, prev, sha string, k Kind, changed, union, own []string, bump []byte) string {
	was, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: prev, Kind: k.Name})
	if err != nil || was.State != Fresh && was.State != Committed {
		return ""
	}
	if k.Name == "dependency-bump" && !SameChanges(was.Changes, bump) {
		return ""
	}
	if was.State == Committed && was.FoldedSha != nil && *was.FoldedSha == sha {
		ownPaths := make(map[string]struct{}, len(was.Paths))
		for _, p := range was.Paths {
			ownPaths[p] = struct{}{}
		}
		changed = slices.DeleteFunc(slices.Clone(changed), func(p string) bool { _, ok := ownPaths[p]; return ok })
	}
	if touched(changed, own) {
		return ""
	}
	if k.Inputs != nil {
		if touched(changed, k.Inputs) {
			return ""
		}
	} else if !within(changed, union) {
		return ""
	}
	return fmt.Sprintf("fresh: carried from fold %s, where it was %s — only automation output changed since", short(prev), was.State)
}

// SameChanges says whether two stored change lists are one list: the same
// entries in the same order, whatever the order of their keys.
func SameChanges(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// touched says whether a path matches a glob.
func touched(paths, globs []string) bool {
	for _, p := range paths {
		for _, g := range globs {
			if dsl.MatchGlob(g, p) {
				return true
			}
		}
	}
	return false
}

// within says whether every path matches a glob.
func within(paths, globs []string) bool {
	for _, p := range paths {
		if !touched([]string{p}, globs) {
			return false
		}
	}
	return true
}

// facts are what applicability reads of the fold, once.
type facts struct {
	tree     []string
	files    map[string]string
	wrapper  bool
	entities string
	pacts    bool
	bump     []byte
	// asks are the kinds the request was asked for (memory-limit).
	asks []string
	// unseeded: the release fetches baselines (contracts.routes, .baselines/),
	// and this platform published no release of the repository yet, so its store
	// may lack them (qits-4843).
	unseeded bool
}

// factsOf reads the fold's tree and the files the kinds decide by.
func (s *Service) factsOf(ctx context.Context, r store.ReleaseRequest, sha string) (facts, error) {
	f := facts{files: map[string]string{}}
	tree, err := s.Githost.Tree(ctx, r.RepoID, sha)
	if err != nil {
		return f, githostErr("the fold's tree", err)
	}
	f.tree = tree
	read := func(p string) error {
		if !slices.Contains(tree, p) {
			return nil
		}
		content, err := s.Githost.File(ctx, r.RepoID, sha, p)
		if err != nil {
			return githostErr(p, err)
		}
		f.files[p] = content
		return nil
	}
	for _, p := range tree {
		if p == "pom.xml" || strings.Count(p, "/") <= 2 && path.Base(p) == "pom.xml" || p == "package.json" ||
			p == dsl.ReleasePath || p == ".gitmodules" {
			if err := read(p); err != nil {
				return f, err
			}
		}
	}
	if docs := entityDocs(tree); docs != "" {
		if err := read(docs); err != nil {
			return f, err
		}
	}
	if c, err := parity.ReadContracts([]byte(f.files[dsl.ReleasePath])); err == nil && c != nil {
		f.pacts = len(c.Pacts) > 0
	}
	f.entities = EntitiesPath([]byte(f.files[dsl.ReleasePath]))
	if rel, err := dsl.ReadRelease([]byte(f.files[dsl.ReleasePath])); err == nil && rel.RoutesFrom != "" &&
		hasBaselines(tree) {
		_, err := s.q().GetPreviousPublishedVersion(ctx, store.GetPreviousPublishedVersionParams{RepoID: r.RepoID})
		if f.unseeded = errors.Is(err, pgx.ErrNoRows); err != nil && !f.unseeded {
			return f, err
		}
	}
	if _, ok := f.files[".gitmodules"]; ok {
		repos, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
		if err != nil {
			return f, githostErr("the project's repositories", err)
		}
		for _, row := range repos {
			if row.ID == r.RepoID && row.Archetype != nil && *row.Archetype == "PROJECT" {
				f.wrapper = true
			}
		}
	}
	bump, err := s.q().GetDependencyBump(ctx, r.ID)
	if err == nil {
		f.bump = bump.Changes
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return f, err
	}
	return f, nil
}

// entityDocs is the first docs/database/*.md of the tree.
func entityDocs(tree []string) string {
	var docs []string
	for _, p := range tree {
		if path.Dir(p) == "docs/database" && strings.HasSuffix(p, ".md") {
			docs = append(docs, p)
		}
	}
	sort.Strings(docs)
	if len(docs) == 0 {
		return ""
	}
	return docs[0]
}

// EntitiesPath is release.yml's contracts.entities when it is a plain
// path, else "".
func EntitiesPath(release []byte) string {
	var doc struct {
		Contracts struct {
			Entities any `yaml:"entities"`
		} `yaml:"contracts"`
	}
	if strict.YAML(release) != nil || yaml.Unmarshal(release, &doc) != nil {
		return ""
	}
	p, _ := doc.Contracts.Entities.(string)
	if p != "" && !safePath(p) {
		return ""
	}
	return p
}

// diagramMarker starts a generated diagram. The command it names is gone;
// the text stays, as qits-integrations-golib entitydocs writes it and
// internal/publish reads it. A page kept by hand does not have it.
const diagramMarker = "<!-- Generated by `qits database diagram`"

// applies says whether a kind is owed at the fold (Java's applicability).
func (f facts) applies(k Kind) bool {
	switch k.Name {
	case "estate-pins":
		return f.wrapper
	case MemoryLimitKind:
		return slices.Contains(f.tree, DeploymentsPath) && slices.Contains(f.asks, MemoryLimitKind)
	case "dependency-bump":
		return f.bump != nil
	case "screenshot-baselines":
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if strict.JSON([]byte(f.files["package.json"])) != nil || json.Unmarshal([]byte(f.files["package.json"]), &pkg) != nil {
			return false
		}
		return strings.TrimSpace(pkg.Scripts["test:browser"]) != "" && slices.Contains(f.tree, "src/testing/browser/renderer.txt")
	case "cli-tapes":
		return slices.Contains(f.tree, "tapes/prepare.sh")
	case "entity-diagram":
		// Only a Go repository's test writes one (qits-4716).
		if !slices.Contains(f.tree, "go.mod") {
			return false
		}
		docs := entityDocs(f.tree)
		return docs != "" && strings.HasPrefix(f.files[docs], diagramMarker)
	case "entity-exposure":
		return f.entities != ""
	case "golden-recordings-maven":
		_, pom := f.files["pom.xml"]
		return pom && f.pacts
	case "golden-recordings-npm":
		_, pom := f.files["pom.xml"]
		_, pkg := f.files["package.json"]
		return pkg && !pom && f.pacts
	case "pacts-go":
		_, pom := f.files["pom.xml"]
		_, pkg := f.files["package.json"]
		return slices.Contains(f.tree, "go.mod") && !pom && !pkg && f.pacts
	case "openapigen":
		return slices.Contains(f.tree, "go.mod") && slices.ContainsFunc(f.tree, func(p string) bool { return strings.HasPrefix(p, generatedAPI) })
	}
	return false
}

// why says why a kind is not applicable.
func (f facts) why(k Kind) string {
	if k.Name == MemoryLimitKind {
		if !slices.Contains(f.tree, DeploymentsPath) {
			return memoryLimitNoDeployments
		}
		return MemoryLimitUnasked
	}
	return map[string]string{
		"estate-pins":             "not the project's wrapper repository",
		"dependency-bump":         "qits-maintenance asked for no bump on this request",
		"screenshot-baselines":    "no test:browser script, or no src/testing/browser/renderer.txt",
		"cli-tapes":               "no tapes/prepare.sh",
		"entity-diagram":          "no Go repository with a generated docs/database diagram",
		"entity-exposure":         "release.yml declares no contracts.entities path",
		"golden-recordings-maven": "no root pom.xml, or no pinned golden masters (contracts.pacts)",
		"golden-recordings-npm":   "no root package.json without a pom.xml, or no pinned golden masters (contracts.pacts)",
		"pacts-go":                "no root go.mod without a pom.xml or package.json, or no pinned golden masters (contracts.pacts)",
		"openapigen":              "no root go.mod, or no internal/apigen",
	}[k.Name]
}

// paths are what a kind commits at this fold.
func (f facts) paths(k Kind) []string {
	switch k.Name {
	case "entity-exposure":
		if f.entities == "" {
			return []string{DefaultEntitiesPath}
		}
		return []string{f.entities}
	case "estate-pins":
		return gitmodulePaths(f.files[".gitmodules"])
	}
	return k.Paths
}

// gitmodulePaths are the paths .gitmodules declares.
func gitmodulePaths(gitmodules string) []string {
	var out []string
	for _, line := range strings.Split(gitmodules, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(k) == "path" && safePath(strings.TrimSpace(v)) {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
