package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// verdicts stores the build verdict of every fold commit from the steps of
// its fold worktree's newest move, ends the open verdicts of older folds,
// and has the gates read again. A verdict counts for its commit only.
func (s *Service) verdicts(ctx context.Context) error {
	q := s.queries()
	rows, err := q.ListFoldWorktrees(ctx)
	if err != nil {
		return err
	}
	var failed items
	for _, row := range rows {
		if err := s.foldVerdict(ctx, row); err != nil {
			if err := failed.add(ctx, fmt.Sprintf("the verdict of worktree %d", row.ReleaseWorktree.ID), err); err != nil {
				return err
			}
		}
	}
	if s.Gates != nil {
		if err := s.Gates.EvaluateAll(ctx); err != nil {
			return errors.Join(failed.err(), err)
		}
	}
	return failed.err()
}

// foldVerdict stores the build verdict of one fold worktree's move.
func (s *Service) foldVerdict(ctx context.Context, row store.ListFoldWorktreesRow) error {
	q := s.queries()
	w, r := row.ReleaseWorktree, row.ReleaseRequest
	steps, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return err
	}
	plan, err := s.stepsOf(ctx, r, *w.WantedSha, apigen.ReleaseWorktreeKindFold.String())
	if err != nil {
		// Without its plan nothing says which steps must pass.
		plan = nil
	}
	state, reason, stepID, detail := verdictOf(w, plan, err == nil, steps)
	cur, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: r.ID, Sha: *w.WantedSha})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && cur.State == state && sameText(cur.Reason, reason) && sameText(cur.Detail, detail) {
		return nil
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: r.ID, Sha: *w.WantedSha, State: state, Reason: reason,
		StepRunID: stepID, Detail: detail, CreatedAt: s.now()}); err != nil {
		return err
	}
	if _, err := q.SupersedeVerdicts(ctx, store.SupersedeVerdictsParams{RequestID: r.ID, Sha: *w.WantedSha,
		Detail: "A newer fold came before a verdict.", At: s.now()}); err != nil {
		return err
	}
	return nil
}

// verdictOf reads the build verdict of a fold worktree's move. It fails
// closed: GREEN only when every step of the plan (planned, read) has a run
// of this move at the fold's commit that SUCCEEDED, or, for a dependency
// step, was SKIPPED because its key files did not change. Else: RED with
// the first failed step's reason; BLOCKED when every step that can run is
// done and one is OWED; RUNNING once a build step left the queue; WAITING
// before. A plan with no build step is GREEN once its checkout, lockfile
// origin check and dependency steps passed: Java's CI gate does not apply
// to a repository whose main declares no QA pipeline
// (CiBuildGate.java:60-66).
func verdictOf(w store.ReleaseWorktree, plan []dsl.PlanStep, planned bool, steps []store.ReleaseStepRun) (state string, reason *string, stepID *int64, detail *string) {
	for i, run := range steps {
		if run.State == apigen.ReleaseStepStateFailed.String() {
			why := FailStep
			if run.Failure != nil {
				why = *run.Failure
			}
			d := clip(run.Phase + "/" + run.Step + " failed: " + text(run.Detail))
			return requests.VerdictRed, &why, &steps[i].ID, &d
		}
	}
	if w.State == Failed {
		d := clip(text(w.Detail))
		return requests.VerdictRed, ptr(FailPlan), nil, &d
	}
	sha := text(w.WantedSha)
	passed, building := true, false
	var owed *store.ReleaseStepRun
	for _, step := range plan {
		i := slices.IndexFunc(steps, func(run store.ReleaseStepRun) bool {
			return run.Phase == string(step.Phase) && run.Step == step.Name
		})
		if i < 0 {
			passed = false
			continue
		}
		run := steps[i]
		switch {
		case run.Sha != sha:
			passed = false
		case run.State == apigen.ReleaseStepStateSucceeded.String():
		case run.State == apigen.ReleaseStepStateSkipped.String() && (run.Phase == string(dsl.Dependencies) || isOriginCheck(run.Phase, run.Step) || step.Builtin == dsl.BuiltinCheckOutputs || (run.Phase == string(dsl.Build) && slices.Equal(step.CheckOutputs, []string{"cli-tapes"}))):
		case run.State == apigen.ReleaseStepStateOwed.String():
			passed = false
			if owed == nil {
				owed = &steps[i]
			}
		default:
			passed = false
			if run.Phase == string(dsl.Build) && run.State != apigen.ReleaseStepStateQueued.String() && run.State != apigen.ReleaseStepStateSkipped.String() {
				building = true
			}
		}
	}
	switch {
	case planned && passed && len(plan) > 0:
		return requests.VerdictGreen, nil, nil, nil
	case owed != nil && w.State == Ready:
		why := apigen.ReleaseStepStateOwed.String()
		if owed.Failure != nil {
			why = *owed.Failure
		}
		d := clip(owed.Phase + "/" + owed.Step + ": " + text(owed.Detail))
		return requests.VerdictBlocked, &why, &owed.ID, &d
	case building:
		return requests.VerdictRunning, nil, nil, nil
	}
	return requests.VerdictWaiting, nil, nil, nil
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ErrNotRerunnable refuses a rerun of a fold whose build still runs or
// that has no fold worktree yet.
var ErrNotRerunnable = errors.New("the fold's build cannot be run again now")

// Rerun runs the build of the request's fold again (POST
// …/pipeline/QA/rerun): its fold worktree moves to the same commit once
// more. The checkout step only finds the worktree where it is, and every
// dependency step whose key did not change is skipped, so nothing is
// fetched or installed again; the build steps run anew.
func (s *Service) Rerun(ctx context.Context, requestID string) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return err
	}
	w, err := q.GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindFold.String(), Name: r.FoldBranch})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (w.WantedSha == nil || r.MergedSha == nil || *w.WantedSha != *r.MergedSha) {
		return fmt.Errorf("%w: the fold is not checked out yet", ErrNotRerunnable)
	}
	if err != nil {
		return err
	}
	if w.State == Lent {
		if r.Version != nil {
			return fmt.Errorf("%w: its worktree is lent to the release %s, which is tagged; its publish phase can run again", ErrNotRerunnable, *r.Version)
		}
		if err := s.takeBack(ctx, w); err != nil {
			return err
		}
	} else if w.State != Ready && w.State != Failed {
		live, err := q.ListLiveStepsOfRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !s.stuck(live) {
			return fmt.Errorf("%w: its fold worktree is %s", ErrNotRerunnable, w.State)
		}
		if err := s.unstick(ctx, w, live); err != nil {
			return err
		}
	}
	at := s.now()
	if err := q.RestartAttemptIfFinished(ctx, store.RestartAttemptIfFinishedParams{ID: r.ID, At: at}); err != nil {
		return err
	}
	_, err = q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: w.WantedSha, UpdatedAt: at})
	if err != nil {
		return err
	}
	// The rerun starts the release time again (qits-3996).
	if err := q.InsertRerun(ctx, store.InsertRerunParams{RequestID: r.ID, Phase: "QA", At: at}); err != nil {
		return err
	}
	s.Kick()
	return nil
}

// stuckAfter is how long nothing of a request may have moved, none of its
// steps started, before a QA rerun takes its fold as stuck in its phase
// (stuck).
const stuckAfter = 10 * time.Minute

// ReasonRerun ends the lease of a step a QA rerun found stuck.
const ReasonRerun = "a QA rerun found it waiting and never started; it is asked for again or superseded"

// stuck says whether the request's live steps are stuck in their phase:
// none runs or ends, none ever started (no command ran for any of them),
// and none changed for stuckAfter. A request whose steps wait like that
// moves no more by itself: qits-3876 kept qlana-rr-33's fold in CHECKOUT
// and qplam-rr-23's in DEPENDENCIES for four hours behind preparer
// commands this service no longer followed, and a QA rerun answered 409.
// A worktree in a phase with no live step at all is stuck too.
func (s *Service) stuck(live []store.ReleaseStepRun) bool {
	for _, run := range live {
		if run.StartedAt != nil || run.State != apigen.ReleaseStepStateQueued.String() && run.State != apigen.ReleaseStepStateStarting.String() && run.State != apigen.ReleaseStepStateLeased.String() ||
			s.now().Sub(run.UpdatedAt) < stuckAfter {
			return false
		}
	}
	return true
}

// unstick lets go of every step of the request a stuck fold waits for
// (stuck): each lease or command asked for and never started is ended. The
// fold's own steps are superseded, as its move (Rerun) plans them anew;
// another worktree's step is asked for again under its owner ref on the
// next pass, as after a restart, when the pipeline runs it (a lease of
// internal/nodehome is left to it: that one is followed from internal/nodehome).
func (s *Service) unstick(ctx context.Context, fold store.ReleaseWorktree, live []store.ReleaseStepRun) error {
	for _, run := range live {
		if run.State == apigen.ReleaseStepStateQueued.String() {
			continue
		}
		ours := run.WorktreeID == fold.ID
		if !ours && s.pipe == nil {
			continue
		}
		ref := run.LeaseID
		if ref == nil {
			ref = run.OwnerRef
		}
		if ref != nil {
			if err := s.System.EndStep(ctx, *ref, ReasonRerun); err != nil {
				s.log().Info("a stuck step's lease could not be ended; the sweep ends it", "step", run.ID, "lease", *ref, "error", err)
			}
		}
		if ours {
			if err := s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), "Superseded: "+ReasonRerun+"."); err != nil {
				return err
			}
			continue
		}
		run.State, run.LeaseID, run.GrantedAt = apigen.ReleaseStepStateStarting.String(), nil, nil
		run.Detail = ptr("A QA rerun found its command waiting and never started; it is asked for again.")
		if err := s.saveStep(ctx, run); err != nil {
			return err
		}
	}
	s.log().Info("a QA rerun resets a fold stuck in its phase", "request", fold.RequestID, "state", fold.State)
	return nil
}

// LogPage is one page of a step's log as the read API answers it.
type LogPage = apigen.ReleaseStepLogPageDto

// storedPageBytes is the most a page of a stored log holds.
const storedPageBytes = 1 << 20

// storedCursor is the form of a stored log's cursor: stored:<byte offset>.
const storedCursor = "stored:"

// StoredCursor reads after as a stored log's cursor: its byte offset.
func StoredCursor(after string) (int, bool) {
	rest, ok := strings.CutPrefix(after, storedCursor)
	if !ok || rest == "" || len(rest) > 10 {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	return n, err == nil && n >= 0 && strconv.Itoa(n) == rest
}

// storedPage is the page of the stored log text from the byte offset
// from: at most storedPageBytes, ending at a line's end where one is in
// it, else at a rune's start.
func storedPage(id int64, text string, cut bool, from int) LogPage {
	from = min(from, len(text))
	end := len(text)
	if end-from > storedPageBytes {
		end = from + storedPageBytes
		if nl := strings.LastIndexByte(text[from:end], '\n'); nl >= 0 {
			end = from + nl + 1
		} else {
			for end > from && !utf8.RuneStart(text[end]) {
				end--
			}
		}
	}
	p := LogPage{StepRunID: id, Text: text[from:end], Source: apigen.ReleaseStepLogPageDtoSourceStored, Cut: cut, Truncated: false, Next: ""}
	if end < len(text) {
		p.Truncated, p.Next = true, storedCursor+strconv.Itoa(end)
	}
	return p
}

// ErrNoStep is a step run the request does not have.
var ErrNoStep = errors.New("the request has no such step run")

// ErrNoLogYet says the step has no log to read yet: it waits for its lease.
var ErrNoLogYet = errors.New("the step has no log yet")

// ErrBadCursor says after is not a cursor of the step's log: a command's
// log pages by byte offset, a lease's own (an image build) by RFC 3339
// instant. Each page's Next is its source's own cursor (qits-3990).
var ErrBadCursor = errors.New("after is not a cursor of the step's log")

// ErrLogWithheld says a step that has not ended has a log its step daemon
// withholds for good (target.ErrLogWithheld, qits-4763).
var ErrLogWithheld = errors.New("the step's log is withheld")

// ErrLogLost says a step ended, its log is withheld for good and none was
// kept of it.
var ErrLogLost = errors.New("the step's log is withheld and none was kept")

// StepLog reads one page of a step run's log after the cursor after, the
// Next of the page before ("" from the start): from internal/nodehome while its
// lease has a container, else the log stored when it ended (qits-4008; a
// step from before keeps only a failure's tail), for a publish artifacts step
// behind the kept logs of its image builds (keptImageLogs), paged by
// storedCursor and read from its start for any other cursor: a lease's is no
// position in the stored log, and a reader that paged the lease until it
// ended must still be answered how it ended (qits-4003). A publish artifacts
// step that waits for the release's images answers the log of the image
// build it waits for (qits-5234, imageLog). The container
// is asked first, for it can have more than the store. When it withholds the
// log (qits-4763) or cannot be asked (its step daemon is not connected,
// qits-5602), an ended step is answered from the store as well, though its
// container lives (a preparer's does for hours). Without that a withheld log
// is ErrLogWithheld while the step has not ended, and ErrLogLost when it
// ended with none stored; any other error goes out as it is. The stored log of
// an ended step can be an earlier attempt's, when the last one's was never
// read: it is then answered between lines that say so (qits-5622, earlierLog).
// Every page is redacted here as well (livePage).
func (s *Service) StepLog(ctx context.Context, requestID string, stepRunID int64, after string) (LogPage, error) {
	run, err := s.queries().GetStepRun(ctx, stepRunID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && run.RequestID != requestID {
		return LogPage{}, ErrNoStep
	}
	if err != nil {
		return LogPage{}, err
	}
	// kept is what is stored of the run's log.
	kept := func() (k keptLog, err error) {
		if k.images, err = s.keptImageLogs(ctx, run); err != nil {
			return k, err
		}
		whole, err := s.queries().GetStepLog(ctx, run.ID)
		switch {
		case err == nil:
			k.own, k.hasOwn, k.cut = whole.Text, true, whole.Cut
			if a := whole.Attempt; a != nil && *a < run.Attempt && !slices.Contains(liveStates, run.State) {
				k.own = earlierLog(run, *a, whole.Text)
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return k, err
		case run.LogTail != nil:
			// The note that its log could not be read, or, of a step that ended
			// before qits-4008, the tail kept when it failed.
			k.own, k.hasOwn, k.cut = *run.LogTail, true, logCut(*run.LogTail)
		}
		k.cut = k.cut || logCut(k.images)
		return k, nil
	}
	stored := func() (LogPage, error) {
		k, err := kept()
		from, _ := StoredCursor(after)
		return k.page(run, from), err
	}
	if _, ok := StoredCursor(after); ok {
		// A reader paging the stored log: the container is gone.
		return stored()
	}
	ended := !slices.Contains(liveStates, run.State)
	if after == "" && ended && isPublishArtifacts(run) {
		// Read from its start, the ended step shows its images' builds first,
		// though its own log can still be read where it ran.
		if k, err := kept(); err != nil || k.images != "" && k.hasOwn {
			return k.page(run, 0), err
		}
	}
	images := false
	if IsImageCursor(after) || waitsForImages(run) {
		page, answered, err := s.imageLog(ctx, run, after)
		if errors.Is(err, errRestKept) {
			k, kerr := kept()
			if kerr != nil || k.images != "" {
				return k.page(run, 0), kerr
			}
			answered, err = run.LeaseID == nil, nil
			page = LogPage{StepRunID: run.ID, Text: "", Truncated: false, Next: after, Source: apigen.ReleaseStepLogPageDtoSourceLease, Cut: false}
		}
		if err != nil {
			return LogPage{}, err
		}
		if answered {
			if !page.Truncated && ended {
				// It ended and never ran: what was stored of it, if anything.
				if k, err := kept(); err != nil || k.hasOwn {
					return k.page(run, 0), err
				}
			}
			return page, nil
		}
		if IsImageCursor(after) {
			// The images' commands are read; the step's own log starts.
			images, after = true, ""
		}
	}
	if run.LeaseID == nil {
		if run.State == apigen.ReleaseStepStateQueued.String() || run.State == apigen.ReleaseStepStateStarting.String() {
			return LogPage{}, ErrNoLogYet
		}
		return stored()
	}
	lease := *run.LeaseID
	p, err := s.livePage(ctx, lease, after, ended)
	if unread := err; unread != nil && !errors.Is(unread, system.ErrNoLog) && !badLogCursor(unread) {
		withheld := errors.Is(unread, target.ErrLogWithheld)
		// The step may have ended, or run again, since it was read.
		if run, err = s.queries().GetStepRun(ctx, stepRunID); err != nil {
			return LogPage{}, err
		}
		if slices.Contains(liveStates, run.State) {
			// What is stored now, if anything, is an earlier attempt's.
			switch {
			case !withheld:
				return LogPage{}, unread
			case run.LeaseID == nil || *run.LeaseID != lease:
				return LogPage{}, ErrNoLogYet
			}
			return LogPage{}, ErrLogWithheld
		}
		k, err := kept()
		if err == nil && !k.hasOwn {
			if !withheld {
				return LogPage{}, unread
			}
			err = ErrLogLost
		}
		from, _ := StoredCursor(after)
		return k.page(run, from), err
	}
	switch {
	case errors.Is(err, system.ErrNoLog) && (run.State == apigen.ReleaseStepStateLeased.String() || run.State == apigen.ReleaseStepStateStarting.String()):
		// Queued or granted at internal/nodehome: no container yet. Not an error.
		return LogPage{}, ErrNoLogYet
	case errors.Is(err, system.ErrNoLog):
		// The step may have ended since it was read, and its container gone with it.
		if run, err = s.queries().GetStepRun(ctx, stepRunID); err != nil {
			return LogPage{}, err
		}
		return stored()
	case badLogCursor(err):
		return LogPage{}, fmt.Errorf("%w: %v", ErrBadCursor, err)
	}
	text := p.Text
	if images && p.Next != "" {
		// Without a next this page is answered again, and so would the line be.
		text = "\n" + imageLogLine(run.Phase+"/"+run.Step+": the step's own output") + text
	}
	return LogPage{StepRunID: run.ID, Text: text, Truncated: p.Truncated, Next: p.Next, Source: apigen.ReleaseStepLogPageDtoSourceLease, Cut: false}, nil
}

// earlierLog is what an ended step shows whose last attempt left no log of its
// own while log, of the earlier attempt, is stored (qits-5622): log between
// lines that name its attempt, then why the last one's is missing. It is said
// at both ends, as a reader may take only the last lines.
func earlierLog(run store.ReleaseStepRun, attempt int32, log string) string {
	if log != "" && !strings.HasSuffix(log, "\n") {
		log += "\n"
	}
	why := ""
	if tail := text(run.LogTail); strings.HasPrefix(tail, UnreadLogPrefix) {
		why = tail
	} else if text(run.Detail) != "" {
		why = "qits-release: the step's detail says how that attempt ended.\n"
	}
	return fmt.Sprintf("qits-release: this is the log of attempt %d. No log of attempt %d, the last one, was kept.\n%s"+
		"qits-release: end of the log of attempt %d. No log of attempt %d was kept.\n%s", attempt, run.Attempt, log, attempt, run.Attempt, why)
}
