package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/consistency"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// storeChanged is the exit of the platform's checkout when it found the
// object store changed and put it back (internal/dsl/platform/checkout.sh).
// The step runs again, as one whose lease was lost.
const storeChanged = 3

// Why a step failed, or why an owed step blocks the build: the verdict's
// reason (release_step_run.failure).
const (
	// FailMemory: the kernel killed it for its memory, or node ran out of
	// its own heap (nodeHeapWhy).
	FailMemory       = "MEMORY"
	FailStep         = "STEP_FAILED"
	FailLeaseRefused = "LEASE_REFUSED"
	FailLeaseLost    = "LEASE_LOST"
	FailPlan         = requests.VerdictPlan
	FailBuildkit     = "BUILDKIT"
	// FailNotStarted: the lease was granted on a target and never started,
	// each time it was asked for.
	FailNotStarted = "LEASE_NOT_STARTED"
	// FailTimeout: the step ran longer than its limit.
	FailTimeout = "TIMEOUT"
)

// The reasons a lease is ended with.
const (
	// ReasonSuperseded ends a step whose worktree moved on, or whose request ended.
	ReasonSuperseded = "superseded: its worktree moved on or its request ended"
	// ReasonExited ends a lease whose step exited, once its verdict is read.
	ReasonExited = "the step exited; its verdict is read"
	// ReasonFailed ends a lease that stopped without a verdict.
	ReasonFailed = "the lease stopped without a verdict; the step runs again or fails"
	// ReasonToken ends a lease whose step token has too little life left for
	// the step to start and run; the step is asked for again with a new one.
	ReasonToken = "its step token would end before the step could run; it is asked for again with a new token"
	// ReasonOrphan ends a lease of this service that no live step holds.
	ReasonOrphan = "no live step of qits-release holds this lease"
)

// steps follows every live step: a worktree runs one step at a time, in
// the order its plan gives, and different worktrees run at the same time.
func (s *Service) steps(ctx context.Context) error {
	live, err := s.queries().ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	var batch []store.ReleaseStepRun
	var failed items
	for i, run := range live {
		batch = append(batch, run)
		if i == len(live)-1 || live[i+1].WorktreeID != run.WorktreeID {
			if s.wasMoved(run.RequestID) {
				// Its volume is held anew in this pass (qits-3962): what
				// was read of its steps is stale; the next pass follows them.
				batch = nil
				continue
			}
			if err := s.advance(ctx, batch); err != nil {
				if err := failed.add(ctx, fmt.Sprintf("the steps of worktree %d", run.WorktreeID), err); err != nil {
					return err
				}
			}
			batch = nil
		}
	}
	return failed.err()
}

// advance follows one worktree's live steps, in run order, and starts its
// next one when none holds a lease.
func (s *Service) advance(ctx context.Context, runs []store.ReleaseStepRun) error {
	q := s.queries()
	w, err := q.GetWorktree(ctx, runs[0].WorktreeID)
	if err != nil {
		return err
	}
	r, err := q.GetRequest(ctx, w.RequestID)
	if err != nil {
		return err
	}
	v, err := q.GetVolume(ctx, w.RequestID)
	if err != nil {
		return err
	}
	busy := false
	late := w.State == Failed && s.now().Sub(w.UpdatedAt) > s.startTimeout()
	for _, run := range runs {
		if late && afterFailure(w, run) && run.StartedAt == nil && run.State != apigen.ReleaseStepStateEnding.String() {
			if err := s.reportTooLate(ctx, run); err != nil {
				return err
			}
			continue
		}
		if run.State == apigen.ReleaseStepStateQueued.String() {
			continue
		}
		active, err := s.follow(ctx, r, v, &w, run)
		if err != nil {
			return err
		}
		busy = busy || active
	}
	hold, err := s.sharedHold(ctx, w)
	if err != nil {
		return err
	}
	for _, run := range runs {
		// A request asked to move starts no step until it moved (qits-3964):
		// the move waits only for the step that ran when it was asked.
		if busy || v.State != apigen.ReleaseVolumeStateHeld.String() || v.MoveAskedAt != nil || w.State == Left || !worktreeRunnable(w.Kind, r) {
			break
		}
		if run.State != apigen.ReleaseStepStateQueued.String() {
			continue
		}
		if run.Generation < w.Generation {
			if err := s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), ReasonSuperseded); err != nil {
				return err
			}
			continue
		}
		if run, err = q.GetStepRun(ctx, run.ID); err != nil || run.State != apigen.ReleaseStepStateQueued.String() {
			if err != nil {
				return err
			}
			continue
		}
		if hold != "" {
			if err := s.wait(ctx, run, hold); err != nil {
				return err
			}
			break
		}
		if why, err := s.bumpHold(ctx, w, run); err != nil {
			return err
		} else if why != "" {
			if err := s.wait(ctx, run, why); err != nil {
				return err
			}
			break
		}
		if !isReleaseMove(run) {
			if ok, err := s.movedInPlace(ctx, &w); err != nil {
				return err
			} else if !ok {
				break
			}
		}
		if writesStore(run) {
			holder, err := s.storeHolder(ctx, run)
			if err != nil {
				return err
			}
			if holder != nil {
				if err := s.waitForStore(ctx, run, *holder); err != nil {
					return err
				}
				break
			}
		}
		if busy, err = s.start(ctx, r, v, &w, run); err != nil {
			return err
		}
	}
	return s.settle(ctx, w)
}

// bumpKind is the automation that moves the fold's dependencies.
const bumpKind = "dependency-bump"

// bumpHold says why run, a step that prepares the fold, does not start now:
// the bump of the same commit is not saved yet. Its commit replaces the fold,
// so what is prepared before it is thrown away. The preparer runs one command
// of a request at a time, and the fold's checks took every turn the bump's
// publish step waited for (qits-5530). The build waits for the bump anyway.
func (s *Service) bumpHold(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	if w.Kind != apigen.ReleaseWorktreeKindFold.String() || run.Phase != string(dsl.Checkout) && run.Phase != string(dsl.Dependencies) {
		return "", nil
	}
	live, err := s.queries().ListLiveStepsOfRequest(ctx, w.RequestID)
	if err != nil {
		return "", err
	}
	for _, other := range live {
		if other.WorktreeID != w.ID && other.Sha == run.Sha && other.Phase == string(dsl.Automation) && other.Step == automations.PublishStep(bumpKind) {
			return "Waiting for the " + bumpKind + " of this commit: what it saves replaces the fold.", nil
		}
	}
	return "", nil
}

// isOriginCheck reports whether (phase, step) is one of the platform's
// three read-only checkout origin checks. They inspect committed files and
// do not mutate the shared git object store on fold/automation
// worktrees, so they never need the store lock and can be skipped when
// another worktree of the same request already passed them at the same SHA.
func isOriginCheck(phase, step string) bool {
	if phase != string(dsl.Checkout) {
		return false
	}
	switch step {
	case "check lockfile origins", migrationCheck, "check go module origins":
		return true
	}
	return false
}

// migrationCheck is the origin check that on a release also compares the
// migrations' versions with main's.
const migrationCheck = "check migration versions"

// writesStore says whether a step writes the request's object store on
// the volume: checkout itself and any declared submodule checkout steps
// mutate the shared git store, whereas the platform's three read-only
// origin checks do not and may run concurrently across worktrees. An
// automation's publish step fetches the fold into the store and commits
// there. Beside another worktree's checkout its fetch failed: git reads
// every worktree's HEAD, and a new one names no commit for a moment
// (qits-5503).
func writesStore(run store.ReleaseStepRun) bool {
	if run.Phase == string(dsl.Automation) {
		return publishes(run)
	}
	return run.Phase == string(dsl.Checkout) && !isOriginCheck(run.Phase, run.Step)
}

// storeHolder is the step of run's request, on another worktree, that
// writes the object store now (not QUEUED, not done), or nil.
func (s *Service) storeHolder(ctx context.Context, run store.ReleaseStepRun) (*store.ReleaseStepRun, error) {
	live, err := s.queries().ListLiveStepsOfRequest(ctx, run.RequestID)
	if err != nil {
		return nil, err
	}
	for _, other := range live {
		if other.ID != run.ID && other.WorktreeID != run.WorktreeID && other.State != apigen.ReleaseStepStateQueued.String() && writesStore(other) {
			return &other, nil
		}
	}
	return nil, nil
}

// waitForStore keeps run QUEUED, saying which step holds the store.
func (s *Service) waitForStore(ctx context.Context, run store.ReleaseStepRun, holder store.ReleaseStepRun) error {
	detail := clip(fmt.Sprintf("Waiting for %q of another worktree, which writes the request's object store:"+
		" one step writes it at a time", holder.Step))
	if run.Detail != nil && *run.Detail == detail {
		return nil
	}
	run.Detail = &detail
	return s.saveStep(ctx, run)
}

// start runs one queued step. A builtin is owed, an unchanged dependency
// step skipped, and either lets the next step start in the same pass; any
// other step asks for its lease. started says a lease was asked for.
func (s *Service) start(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree, run store.ReleaseStepRun) (started bool, err error) {
	step, err := s.stepOf(ctx, r, run)
	if errors.Is(err, errUnreachable) {
		run.Detail = ptr(clip("Waiting for the githost to read the plan: " + err.Error()))
		return true, s.saveStep(ctx, run)
	}
	var stale notInPlan
	if errors.As(err, &stale) && !afterFailure(*w, run) {
		ours, serr := s.stalePlan(ctx, r, run)
		if errors.Is(serr, errUnreachable) {
			run.Detail = ptr(clip("Waiting for the githost to read the plan: " + serr.Error()))
			return true, s.saveStep(ctx, run)
		}
		if serr == nil && ours {
			return true, s.replan(ctx, w, string(stale))
		}
	}
	if err != nil {
		return false, s.fail(ctx, w, run, FailPlan, err.Error())
	}
	_, inContainer := dsl.ToolCommand(step.Builtin)
	switch {
	case inContainer:
	case step.Builtin != "":
		// Every builtin of a plan is a tool command; another fails closed.
		return false, s.fail(ctx, w, run, FailPlan, "the builtin "+step.Builtin+" is not one this service runs")
	case step.Buildkit:
		if _, ok := s.imageBuildOf(text(r.RepoName), *w, step); !ok {
			if skip, why, err := s.noTapes(ctx, r, run, step); err != nil {
				if errors.Is(err, errUnreachable) {
					return true, s.wait(ctx, run, clip("Waiting for the githost to read tapes/prepare.sh: "+err.Error()))
				}
				return false, s.fail(ctx, w, run, FailPlan, err.Error())
			} else if skip {
				return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), why)
			}
			// A buildkit step that is not a platform-owned IMAGE_BUILD (e.g. cli check tapes)
			// stays owed, and the fold's verdict is BLOCKED.
			if err := s.queries().SetStepFailure(ctx, store.SetStepFailureParams{ID: run.ID, Failure: ptr(FailBuildkit)}); err != nil {
				return false, err
			}
			detail := buildkitDetail
			if step.Phase == dsl.Automation {
				detail = automationBuildkitDetail
			}
			return false, s.finish(ctx, run, apigen.ReleaseStepStateOwed.String(), detail)
		}
	}
	if step.Phase == dsl.Build && !afterFailure(*w, run) {
		ok, why, err := s.Gates.MayBuild(ctx, r.ID, run.Sha)
		if err != nil {
			return true, err
		}
		if !ok {
			return true, s.wait(ctx, run, clip(gateWait+why))
		}
	}
	if why, err := s.volumeWindow(ctx, r, *w, run); err != nil || why != "" {
		if err != nil {
			return true, err
		}
		return true, s.wait(ctx, run, why)
	}
	if done, err := s.published(ctx, *w, run); err != nil || done {
		return false, err
	}
	if skip, why, err := s.unchanged(ctx, r, *w, run, step); err != nil || skip {
		if err != nil {
			return false, err
		}
		return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), why)
	}
	if step.Builtin == dsl.BuiltinCheckOutputs {
		fresh, err := s.freshOutputs(ctx, r.ID, run.Sha)
		if err != nil {
			return false, err
		}
		if fresh[step.Kind] {
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(),
				fmt.Sprintf("Skipped: the %s automation is already fresh at %s.", step.Kind, short(run.Sha)))
		}
	}
	if step.Owner == dsl.OwnerPlatform && step.Builtin == dsl.BuiltinPublishArtifacts {
		// qits-3884: a release's images are built before anything of it is
		// published, and a failed one leaves nothing published.
		state, why, err := s.imageHold(ctx, r, *w, run)
		switch {
		case errors.Is(err, errUnreachable):
			return true, s.wait(ctx, run, clip("Waiting for the githost to read the release manifest: "+err.Error()))
		case err != nil:
			return false, s.fail(ctx, w, run, FailPlan, err.Error())
		case state == ImageFailed:
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), "Skipped: nothing of the version is published, as "+why+".")
		case state != "" && state != ImageBuilt:
			changed, err := s.waitChanged(ctx, run, clip(imageWaitNote+why))
			if err == nil && changed {
				// All steps before publish artifacts have finished and the
				// step is now held for the release's images: wake ReleasePass
				// so image builds start at once.
				s.releaseProgress()
			}
			return true, err
		}
	}
	if step.Owner == dsl.OwnerPlatform && (step.Builtin == dsl.BuiltinStageArtifacts || step.Builtin == dsl.BuiltinPublishArtifacts) {
		if empty, err := s.noPackageArtifacts(ctx, r, *w, run); err != nil {
			if errors.Is(err, errUnreachable) {
				return true, s.wait(ctx, run, clip("Waiting for the githost to read the release manifest: "+err.Error()))
			}
			return false, s.fail(ctx, w, run, FailPlan, err.Error())
		} else if empty {
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), "Skipped: the tag declares no package artifact to stage or publish.")
		}
	}
	if step.Owner == dsl.OwnerPlatform && step.Builtin == dsl.BuiltinPublishArtifacts && text(r.RepoName) == BootstrapRepository {
		// A bootstrap release whose stage step failed softly has no record
		// of what it staged: its publish step has nothing to hold the files
		// to, and is skipped likewise (failSoftly).
		if skipped, err := s.stageSkipped(ctx, *w, run); err != nil {
			return false, err
		} else if skipped {
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), "Skipped: the stage step was skipped, so there is no record of what it staged to publish.")
		}
		if failure, err := s.daemonSignHold(ctx, r, *w, run); errors.Is(err, errUnreachable) {
			return true, s.wait(ctx, run, clip("Waiting for the githost to read the release manifest: "+err.Error()))
		} else if err != nil {
			return false, s.fail(ctx, w, run, FailPlan, err.Error())
		} else if failure != "" {
			return false, s.fail(ctx, w, run, FailStep, failure)
		}
	}
	if isSignApk(step) {
		// qits-4187: an APK is signed only with the platform's key; with
		// none stored the release fails, saying who makes one.
		skip, failure, err := s.signHold(ctx, r, *w, run)
		switch {
		case errors.Is(err, errUnreachable):
			return true, s.wait(ctx, run, clip("Waiting for the githost to read the release manifest: "+err.Error()))
		case err != nil:
			return false, s.fail(ctx, w, run, FailPlan, err.Error())
		case skip != "":
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), skip)
		case failure != "":
			return false, s.fail(ctx, w, run, FailStep, failure)
		}
	}
	return true, s.ask(ctx, r, v, w, run, step, fmt.Sprintf("step-%d-%d", run.ID, run.Attempt))
}

// noTapes reports whether a buildkit check-tapes step has nothing to run
// because the fold has no tapes/prepare.sh (such as qits-bootstrap-cli).
// When tapes/prepare.sh is present, the step stays owed (BUILDKIT).
func (s *Service) noTapes(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (bool, string, error) {
	if step.Phase != dsl.Build || !slices.Equal(step.CheckOutputs, []string{"cli-tapes"}) {
		return false, "", nil
	}
	b, err := s.file(ctx, r.RepoID, run.Sha, "tapes/prepare.sh")
	if err != nil {
		return false, "", err
	}
	if b == nil {
		return true, "Skipped: this repository has no tapes (no tapes/prepare.sh).", nil
	}
	return false, "", nil
}

// gateWait starts the detail of a step a gate holds back (an approval,
// automations or upstream work pending). The pipeline's barrier pass reads
// it: only such a wait lets a request's container end.
const gateWait = "Waiting for the gates before the build: "

// imageWaitNote starts the detail of a publish artifacts step held for the
// release's images (qits-3884).
const imageWaitNote = "Waiting for the release's images before publishing: "

// wait keeps run queued, saying why.
func (s *Service) wait(ctx context.Context, run store.ReleaseStepRun, why string) error {
	_, err := s.waitChanged(ctx, run, why)
	return err
}

// waitChanged keeps run queued, saying why, and reports whether its detail changed.
func (s *Service) waitChanged(ctx context.Context, run store.ReleaseStepRun, why string) (bool, error) {
	if run.Detail != nil && *run.Detail == why {
		return false, nil
	}
	run.Detail = &why
	return true, s.saveStep(ctx, run)
}

// qaImageCacheFrom returns the registry image ref whose inline layer cache a
// QA "build image" step should import, or "" when there is no unambiguous ref.
// It never fails or blocks QA: a missing cache only makes the build slower.
func (s *Service) qaImageCacheFrom(ctx context.Context, r store.ReleaseRequest, sha string) string {
	host := "registry.qits." + s.Platform.Domain
	if r.RepoName != nil && *r.RepoName == "qits-build-images-oci" {
		return host + "/qits/build-images/release-tools:latest"
	}
	decls, err := s.imageDecls(ctx, r.RepoID, sha)
	if err != nil || len(decls) != 1 {
		return ""
	}
	for name, decl := range decls {
		if name == "" {
			return ""
		}
		if decl.Build != nil && decl.Build.Latest {
			return host + "/" + name + ":latest"
		}
		prev, err := s.previousVersion(ctx, r.RepoID, "")
		if err == nil && prev != "" {
			return host + "/" + name + ":" + prev
		}
	}
	return ""
}

// ask asks internal/nodehome for run's lease under ownerRef; it is asked again
// under the same ownerRef until an answer says where it stands, so a lease
// whose answer was lost is found, not made twice.
func (s *Service) ask(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree,
	run store.ReleaseStepRun, step dsl.PlanStep, ownerRef string) error {
	if refusal, err := s.hostRefusal(ctx, r, run, step); errors.Is(err, errUnreachable) {
		return s.wait(ctx, run, clip("Waiting for the host check of "+consistency.DeploymentsPath+": "+err.Error()))
	} else if err != nil {
		return err
	} else if refusal != "" {
		return s.fail(ctx, w, run, FailStep, clip(refusal))
	}
	if refusal, err := s.stagingRefusal(ctx, r, run, step); errors.Is(err, errUnreachable) {
		return s.wait(ctx, run, clip("Waiting to read whether the release would have every file of its artifacts: "+err.Error()))
	} else if err != nil {
		return err
	} else if refusal != "" {
		return s.fail(ctx, w, run, FailStep, clip(refusal))
	}
	extra, err := s.toolEnv(ctx, r, run, step)
	if err == nil {
		for _, of := range []func(context.Context, store.ReleaseRequest, store.ReleaseStepRun, dsl.PlanStep) (map[string]string, error){
			s.automationEnv, s.checkEnv, s.releaseEnv, s.releaseCommitEnv, s.depsEnv, s.signEnv, s.daemonSignEnv, s.deployedPactsEnv, s.foreignEnv, s.reportEnv} {
			var more map[string]string
			if more, err = of(ctx, r, run, step); err != nil {
				break
			}
			if more != nil {
				if extra == nil {
					extra = map[string]string{}
				}
				maps.Copy(extra, more)
			}
		}
	}
	if errors.Is(err, errUnreachable) {
		run.Detail = ptr(clip("Waiting for the githost to read what the step needs: " + err.Error()))
		return s.saveStep(ctx, run)
	}
	if err != nil {
		return s.fail(ctx, w, run, FailPlan, err.Error())
	}
	var fresh map[string]bool
	if step.Phase == dsl.Build && step.Builtin == "" && len(step.CheckOutputs) > 0 {
		var ferr error
		fresh, ferr = s.freshOutputs(ctx, r.ID, run.Sha)
		if ferr != nil {
			return ferr
		}
	}
	step, err = s.runnable(step, fresh)
	if err != nil {
		return s.fail(ctx, w, run, FailPlan, err.Error())
	}
	if s.pipe != nil && s.ToolsImage == "" {
		return s.fail(ctx, w, run, FailPlan, "the step cannot run: no image carries the step daemon (QITS_RELEASE_TOOLS_IMAGE is not set)")
	}
	if s.pipe != nil && step.Image == dsl.DefaultImage {
		// One image per request container: the tools image is ci-slot with
		// this service's binary, so every step that names no image of its
		// own runs in it, pinned once per request (s.pin).
		step.Image = s.ToolsImage
	}
	named := step.Image
	if step.Image, err = s.pin(ctx, r, step.Image); errors.Is(err, imagepins.ErrNoImage) {
		// A tag that is gone (a pin in the settings the registry no longer
		// keeps) never comes back by waiting: the step fails, loud.
		s.log().Error("a step's image is not in the registry", "request", r.ID, "step", run.Step, "error", err)
		return s.fail(ctx, w, run, FailPlan, "its image is not in the registry: "+err.Error())
	} else if err != nil {
		run.Detail = ptr(clip("Waiting for the registry to name the digest of the step's image: " + err.Error()))
		return s.saveStep(ctx, run)
	}
	at, err := placesOf(ctx, s.queries(), run)
	if err != nil {
		return err
	}
	l, err := s.lease(r, v, *w, run, step, ownerRef, at.of(run))
	if err != nil {
		return s.fail(ctx, w, run, FailPlan, err.Error())
	}
	if s.pipe != nil && l.ImageBuild == nil && at.of(run) != apigen.ReleaseStepPlacePreparer.String() && !target.SameImage(named, s.ToolsImage) {
		// A request container runs the tools image alone: its first process
		// is the step daemon, which runs every step (qits-5338), and no
		// other image carries it.
		return s.fail(ctx, w, run, FailPlan, fmt.Sprintf("the step names the image %s, and a release step runs in the tools image %s alone: "+
			"only it carries the step daemon that runs the steps. Run the step in the tools image (name no image), or as an image build.", named, s.ToolsImage))
	}
	if l.ImageBuild != nil && step.Name == "build image" {
		if err := s.resolveQAImageBuild(ctx, r, run.Sha, l.ImageBuild); errors.Is(err, errUnreachable) {
			return s.wait(ctx, run, clip("Waiting for the githost to read the image build configuration: "+err.Error()))
		} else if err != nil {
			return s.fail(ctx, w, run, FailPlan, err.Error())
		}
		if l.ImageBuild.CacheFrom == "" && s.Platform.Domain != "" {
			l.ImageBuild.CacheFrom = s.qaImageCacheFrom(ctx, r, run.Sha)
		}
	}
	if l.Priority, err = s.rank(ctx, r.ID); err != nil {
		return err
	}
	// qits-4173: release.yml's requires: goes on every RELEASE lease of the
	// request (StartStep leaves it off a shared-builder IMAGE_BUILD lease).
	// A plan that cannot be read places nothing: never a lease without it.
	plan, err := s.planOf(ctx, r, run.Sha)
	if err != nil {
		return s.wait(ctx, run, clip("Waiting to read the repository's requires: from its plan: "+err.Error()))
	}
	l.Requires = plan.Requires
	if l.ImageBuild == nil {
		maps.Copy(l.Env, extra)
	}
	if step.Owner == dsl.OwnerPlatform {
		// A nonce of the run's own: only a summary line carrying it is
		// read as the step's (tool.BoundLines).
		if run.Nonce == nil {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			run.Nonce = ptr(hex.EncodeToString(b))
			if err := s.queries().SetStepNonce(ctx, store.SetStepNonceParams{ID: run.ID, Nonce: run.Nonce}); err != nil {
				return err
			}
		}
		l.Env[tool.EnvNonce] = *run.Nonce
	}
	if s.pipe != nil {
		// qits-3958: the step asks for what it learned it needs, never more
		// than it declares. An image build too (qits-4007): its command is
		// measured like any other.
		declared := commandMB(l.MemoryMB)
		mb, err := s.sized(ctx, r, v, &run, declared, s.memoryProbe(ctx, r, run.Sha), l.Env[dsl.AppFoldEnv])
		if err != nil {
			return err
		}
		if mb < declared {
			l.MemoryMB, l.DeclaredMB = mb, declared
		}
	}
	if err := s.asks(ctx, &run, l.MemoryMB); err != nil {
		return err
	}
	if getsToken(step) {
		if run.State == apigen.ReleaseStepStateStarting.String() && run.CredentialID != nil {
			// An earlier ask was cut off, or its answer never came: the
			// command it started is taken over with the token it has
			// (qits-4732). While that cannot be read, the token stays.
			if got, found, err := s.System.FindStep(ctx, ownerRef); err != nil || found {
				return s.asked(ctx, w, run, got, err)
			}
		}
		// A token of the step's own, never the service's bearer.
		// Bound to the request's project and repository, and living as
		// long as the step may need it (tokenLife); deleted when the lease ends.
		life := s.tokenLife(step)
		claims := map[string]string{"project": r.ProjectID, "repository": tokenRepository(r, step)}
		var issued idptokens.Issued
		if fetchOnly(step) {
			// A step that only fetches gets a repo-read token of its one
			// repository (qits-3509): it can push nothing and read no other
			// repository. It is asked for bound, never without the
			// repository claim: an idp that refuses it gives no token, and
			// the step waits (fail closed).
			issued, err = s.Credentials.CommissionBound(ctx, ReadCredentialKind, v.WorkKey+"-"+ownerRef, claims, []string{}, life)
		} else {
			// An idp that does not take the repository claim gives the
			// project's token (idptokens.Client.Commission).
			issued, err = s.Credentials.Commission(ctx, CredentialKind, v.WorkKey+"-"+ownerRef, claims, gitRefsOf(r, step), life)
		}
		if err != nil {
			run.State, run.Detail = apigen.ReleaseStepStateQueued.String(), ptr(clip("Waiting for the step's token from qits-idp: "+err.Error()))
			return s.saveStep(ctx, run)
		}
		replaced := run.CredentialID
		run.CredentialID = &issued.TokenID
		if err := s.queries().SetStepCredential(ctx, store.SetStepCredentialParams{ID: run.ID, CredentialID: run.CredentialID}); err != nil {
			return err
		}
		// The token of an earlier ask, which no command took, goes only now:
		// another process that still holds that ask reads the step's token
		// before it starts it (pipeline.try). The sweep deletes it if this
		// fails.
		if replaced != nil {
			s.Credentials.Delete(ctx, *replaced)
		}
		l.CredentialID = issued.TokenID
		l.Env["QITS_TOKEN"], l.Env["QITS_TOKEN_SUBJECT"] = issued.Token, issued.Subject
		// The token reaches the step only as files (qits-3510): a 0400 file
		// the step daemon writes, named by QITS_TOKEN_FILE, never a variable of its
		// environment (qits-4249). The tools image's binary reads the file
		// (tool.Secret) from qits-release 2026.1216.153451 on, which
		// release-tools pins.
		l.SecretFiles = true
		run.TokenExpiresAt = ptr(s.now().Add(life))
	} else {
		run.TokenExpiresAt = nil
	}
	if declaresSecrets(step) {
		// A step's secrets beside a token (qits-4187: the sign step's
		// keystore and password) reach it only as files: never a variable
		// of its environment, nor of a process it starts.
		l.SecretFiles = true
	} else if slices.ContainsFunc(secretEnv, func(k string) bool { return l.Env[k] != "" }) {
		return s.fail(ctx, w, run, FailPlan, "a step that declares no secrets was handed one")
	}
	run.State, run.OwnerRef, run.GrantedAt = apigen.ReleaseStepStateStarting.String(), &ownerRef, nil
	run.TimeoutSeconds = ptr(int32(step.TimeoutSeconds))
	if err := s.saveStep(ctx, run); err != nil {
		return err
	}
	got, err := s.System.StartStep(ctx, l)
	if system.Exists(err) {
		var found bool
		if got, found, err = s.System.FindStep(ctx, ownerRef); err == nil && !found {
			err = errors.New("there is a command for " + ownerRef + " already, and it is not found")
		}
	}
	return s.asked(ctx, w, run, got, err)
}

// asked stores what was answered to the ask of run's lease: got, or
// err.
func (s *Service) asked(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, got system.Lease, err error) error {
	switch {
	case errors.Is(err, errReplaced):
		// Another process asked for the step meanwhile: what it stored
		// stands, and the next pass follows that.
		return nil
	case err == nil && got.Never:
		return s.never(ctx, w, run, got)
	case err == nil:
		if err := s.placed(ctx, &run, got.TargetID); err != nil {
			return err
		}
		run.State, run.LeaseID, run.Detail, run.WaitOn, run.WaitRoomMb = apigen.ReleaseStepStateLeased.String(), &got.ID, nil, waitOn(got), waitRoom(got)
		// The answer is stored as follow stores it (qits-4219): a command
		// that started at once is RUNNING, and a wait says what it waits
		// for. Stored as LEASED with no detail, both read "Waiting for a
		// target with room for it." until the next pass, also on a target
		// with room for it.
		switch got.State {
		case system.Queued:
			if got.Detail != "" {
				waits := ptr(clip("Waiting: " + got.Detail))
				run.VolumeRefusedAt, run.Detail = s.volumeRefusedSince(run, waits), waits
			}
		case system.Granted:
			run.GrantedAt = ptr(s.now())
			if got.Detail != "" {
				run.Detail = ptr(clip("Waiting: " + got.Detail))
			}
		case system.Running:
			run.State, run.StartedAt = apigen.ReleaseStepStateRunning.String(), ptr(s.now())
		}
		if commandRan(got) {
			run.VolumeRefusedAt = nil
		}
		if err := s.saveStep(ctx, run); err != nil {
			return err
		}
		if got.State == system.Queued {
			return s.queueWait(ctx, run, got.RoomMB > 0 || inQueue(got.Detail))
		}
		return nil
	case system.Lost(err):
		// qits-3962: its volume was lost with its node; the request moves.
		run.Detail = ptr(clip("Its volume was lost with its node; the request moves to another: " + err.Error()))
		if err := s.saveStep(ctx, run); err != nil {
			return err
		}
		_, err := s.lostRequest(ctx, run.RequestID)
		return err
	case system.Permanent(err):
		return s.fail(ctx, w, run, FailLeaseRefused, "The step was refused: "+err.Error())
	default:
		run.Detail = ptr(clip("The step could not be asked for; it is asked again: " + err.Error()))
		return s.saveStep(ctx, run)
	}
}

// never fails a step that no node can run: waiting, and moving its request, would be in
// vain (qits-5342).
func (s *Service) never(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, l system.Lease) error {
	s.end(ctx, l.ID, ReasonFailed)
	return s.fail(ctx, w, run, FailNotStarted, "It cannot run: "+l.Detail)
}

// asks records the release memory, in MB, run's lease asks for, so a
// person reads it on the request.
func (s *Service) asks(ctx context.Context, run *store.ReleaseStepRun, mb int) error {
	if run.MemoryMb != nil && int(*run.MemoryMb) == mb {
		return nil
	}
	n := int32(mb)
	if err := s.queries().SetStepMemory(ctx, store.SetStepMemoryParams{ID: run.ID, MemoryMb: &n}); err != nil {
		return err
	}
	run.MemoryMb = &n
	return nil
}

// waitOn is what a step whose lease is l waits on, as its row says it
// (wait_on, qits-4386): its node, or nil for any other wait.
func waitOn(l system.Lease) *string {
	if l.State == system.Queued && l.OnNode {
		return ptr(store.WaitOnNode)
	}
	return nil
}

// waitRoom is the memory that a step whose lease is l waits for on its node (wait_room_mb,
// qits-5342), nil when it waits for something else or only the words say it.
func waitRoom(l system.Lease) *int32 {
	if l.State == system.Queued && l.RoomMB > 0 {
		return ptr(int32(l.RoomMB))
	}
	return nil
}

func sameMB(a, b *int32) bool { return a == b || a != nil && b != nil && *a == *b }

// commandRan says whether l's command started: it runs, or it ended.
func commandRan(l system.Lease) bool {
	return l.State == system.Running || l.State == system.Exited || l.State == system.Failed
}

// placed records the target internal/nodehome placed run's lease on, once it
// names one.
func (s *Service) placed(ctx context.Context, run *store.ReleaseStepRun, target string) error {
	if target == "" || run.TargetID != nil && *run.TargetID == target {
		return nil
	}
	if err := s.queries().SetStepTarget(ctx, store.SetStepTargetParams{ID: run.ID, TargetID: &target}); err != nil {
		return err
	}
	run.TargetID = &target
	return nil
}

// follow follows a step that holds or asks for a lease. active says it
// still does.
func (s *Service) follow(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	if run.State != apigen.ReleaseStepStateEnding.String() && isReport(run) && run.Generation < w.Generation {
		// A QA rerun moves the worktree of a failed build while its report
		// still runs (Rerun): that report ends here.
		run.State, run.Detail = apigen.ReleaseStepStateEnding.String(), ptr(ReasonSuperseded)
		if err := s.saveStep(ctx, run); err != nil {
			return true, err
		}
	}
	if run.State == apigen.ReleaseStepStateEnding.String() {
		return s.ending(ctx, run)
	}
	if run.LeaseID == nil {
		if run.Generation < w.Generation && run.Phase != string(dsl.Checkout) || w.State == Left {
			run.State = apigen.ReleaseStepStateEnding.String()
			return true, s.saveStep(ctx, run)
		}
		step, err := s.stepOf(ctx, r, run)
		if errors.Is(err, errUnreachable) {
			return true, nil
		}
		if err != nil {
			return false, s.fail(ctx, w, run, FailPlan, err.Error())
		}
		return true, s.ask(ctx, r, v, w, run, step, *run.OwnerRef)
	}
	l, found, err := s.System.Step(ctx, *run.LeaseID)
	if err != nil {
		s.logTransient(transientStepLease+*run.LeaseID,
			"a step's lease could not be read; it is read again",
			"a step's lease has not been readable; check nodes-control",
			"lease", *run.LeaseID, "error", err)
		return true, nil
	}
	s.transient.ok(transientStepLease + *run.LeaseID)
	if brokenByKill(run) && mayEndBroken(run) && !(found && (l.State == system.Running || l.State == system.Exited && l.ExitCode != nil)) {
		// Its command is gone without a verdict: ended for the kill, or lost.
		return true, s.rerunBroken(ctx, r, run)
	}
	if !found {
		if s.pipe != nil && run.StartedAt == nil {
			// A command held by a process that restarted, or by the other
			// process of a deployment, never ran: it is asked again under
			// the same owner ref, and costs no attempt. Only a command that
			// started counts (the store's started_at). It is asked in this
			// pass: the wake that led here may be the last one, and the
			// step would wait for the ticker (qits-5591).
			run.VolumeRefusedAt = s.volumeRefusedSince(run, run.Detail)
			run.State, run.LeaseID = apigen.ReleaseStepStateStarting.String(), nil
			run.Detail = ptr("The service restarted before the step's command started; it is asked again.")
			if err := s.saveStep(ctx, run); err != nil {
				return true, err
			}
			return s.follow(ctx, r, v, w, run)
		}
		return s.lost(ctx, w, run, "its container has the command no more")
	}
	if err := s.placed(ctx, &run, l.TargetID); err != nil {
		return true, err
	}
	if commandRan(l) {
		// Its node has the request's volume (qits-4724).
		run.VolumeRefusedAt = nil
	}
	switch l.State {
	case system.Queued:
		// Waiting for a target with room, its release memory too: no limit,
		// but a step token must still cover the start and the run.
		if s.tokenTooShort(ctx, r, run) {
			return s.renew(ctx, run, l)
		}
		// What it waits for is said on the step: a wait no one can read
		// held three requests for four hours unseen (qits-3876).
		waits, on, room := run.Detail, run.WaitOn, run.WaitRoomMb
		if l.Detail != "" {
			waits, on, room = ptr(clip("Waiting: "+l.Detail)), waitOn(l), waitRoom(l)
		}
		if run.State != apigen.ReleaseStepStateLeased.String() || run.GrantedAt != nil || !sameText(run.Detail, waits) || !sameText(run.WaitOn, on) || !sameMB(run.WaitRoomMb, room) ||
			run.VolumeRefusedAt == nil && volumeRefusal(text(waits)) {
			run.VolumeRefusedAt = s.volumeRefusedSince(run, waits)
			run.State, run.GrantedAt, run.Detail, run.WaitOn, run.WaitRoomMb = apigen.ReleaseStepStateLeased.String(), nil, waits, on, room
			if err := s.queueWait(ctx, run, l.RoomMB > 0 || inQueue(l.Detail)); err != nil {
				return true, err
			}
			return true, s.saveStep(ctx, run)
		}
		return true, nil
	case system.Granted:
		// Held on a target whose runner has not started it yet: it says so
		// when it downloads the image (qits-4735).
		waits := run.Detail
		if l.Detail != "" {
			waits = ptr(clip("Waiting: " + l.Detail))
		}
		if run.State != apigen.ReleaseStepStateLeased.String() || run.GrantedAt == nil || !sameText(run.Detail, waits) {
			if run.GrantedAt == nil && s.tokenTooShort(ctx, r, run) {
				return s.renew(ctx, run, l)
			}
			run.State, run.Detail = apigen.ReleaseStepStateLeased.String(), waits
			if run.GrantedAt == nil {
				run.GrantedAt = ptr(s.now())
			}
			return true, s.saveStep(ctx, run)
		}
		if s.now().Sub(*run.GrantedAt) > s.startTimeout() {
			return s.neverStarted(ctx, w, run, l)
		}
		return true, nil
	case system.Running:
		if run.State != apigen.ReleaseStepStateRunning.String() {
			run.State, run.StartedAt, run.Detail = apigen.ReleaseStepStateRunning.String(), ptr(s.now()), nil
			return true, s.saveStep(ctx, run)
		}
		if limit := s.runLimit(ctx, r, run); limit > 0 && s.now().Sub(*run.StartedAt) > limit+runGrace {
			return false, s.overran(ctx, w, run, l, limit)
		}
		if brokenByKill(run) && mayEndBroken(run) {
			return true, s.endBroken(ctx, run)
		}
		if away := daemonAwayDetail(r, run, l); !sameText(run.Detail, away) && (away != nil || strings.HasPrefix(text(run.Detail), awayNote)) {
			run.Detail = away
			return true, s.saveStep(ctx, run)
		}
		return true, nil
	case system.Exited:
		if l.ExitCode != nil {
			return s.verdict(ctx, r, w, run, l)
		}
	}
	if l.Never {
		return true, s.never(ctx, w, run, l)
	}
	why := "its container is " + l.State + " without a verdict"
	if l.Detail != "" {
		why += ": " + l.Detail
	}
	if l.State == system.Exited || l.State == system.Failed {
		// Read; a lease that stopped is ended at once, so the target's
		// runner is no longer told about it.
		s.end(ctx, l.ID, ReasonFailed)
	}
	return s.lost(ctx, w, run, why)
}

// ending follows a superseded step until its lease is gone.
func (s *Service) ending(ctx context.Context, run store.ReleaseStepRun) (bool, error) {
	if run.LeaseID == nil {
		if run.OwnerRef == nil {
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), ReasonSuperseded)
		}
		l, found, err := s.System.FindStep(ctx, *run.OwnerRef)
		if err != nil {
			return true, nil
		}
		if !found {
			return false, s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), ReasonSuperseded)
		}
		// Where it runs goes with it: its end is sent there.
		if err := s.placed(ctx, &run, l.TargetID); err != nil {
			return true, err
		}
		run.LeaseID = &l.ID
		if err := s.saveStep(ctx, run); err != nil {
			return true, err
		}
	}
	l, found, err := s.System.Step(ctx, *run.LeaseID)
	if err != nil {
		return true, nil
	}
	switch {
	case !found || l.State == system.Ended || l.State == system.Exited || l.State == system.Failed:
		s.transient.ok(transientSuperseded + *run.LeaseID)
		if found && l.State != system.Ended {
			s.end(ctx, l.ID, ReasonSuperseded)
		}
		run.ExitCode = int32Of(l.ExitCode)
		return false, s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), ReasonSuperseded)
	case l.State != system.Ending:
		if err := s.System.EndStep(ctx, l.ID, ReasonSuperseded); err != nil {
			s.logTransient(transientSuperseded+l.ID,
				"a superseded step's lease could not be ended yet",
				"a superseded step's lease could not be ended; check nodes-control",
				"lease", l.ID, "error", err)
		} else {
			s.transient.ok(transientSuperseded + l.ID)
		}
	default:
		s.transient.ok(transientSuperseded + l.ID)
	}
	return true, nil
}

// verdict stores the exit of a step and ends its lease. A failed step of
// the worktree's newest move fails the worktree and skips the rest (fail).
// requeued says the step runs again.
func (s *Service) verdict(ctx context.Context, r store.ReleaseRequest, w *store.ReleaseWorktree, run store.ReleaseStepRun, l system.Lease) (requeued bool, err error) {
	// Every step keeps its log (qits-4008), and it is read before the lease
	// ends: ending it removes the container, and the log with it. A read
	// that fails for a while (a step daemon whose connection died, a slow
	// runner, a 5xx) is tried again on the next passes, the lease held; past
	// logPatience (exitedLogPatience for a step that exited 0, whose summary
	// is worth the wait) the lease ends all the same. So does a step whose
	// verdict needs no log wait for it (qits-5578): the read failed, not the
	// step, and its next one mostly needs the same daemon. A log withheld for
	// good holds no such step.
	need := needsLog(run, *l.ExitCode)
	read, logErr := s.readLog(ctx, l.ID)
	if logErr != nil && !errors.Is(logErr, system.ErrNoLog) && (need || !errors.Is(logErr, target.ErrLogWithheld)) {
		if run.ExitedAt == nil {
			run.ExitedAt = ptr(s.now())
		}
		patience := logPatience
		if need && *l.ExitCode == 0 {
			patience = exitedLogPatience
		}
		if s.now().Sub(*run.ExitedAt) < patience {
			run.Detail = ptr(clip("It exited; its log is read again before its container ends: " + logErr.Error()))
			return true, s.saveStep(ctx, run)
		}
	}
	// extra is the log of a step whose verdict needs none; read and logErr
	// are then empty, so nothing below judges the step by it.
	var extra stepLog
	var extraErr error
	if !need {
		extra, extraErr = read, logErr
		read, logErr = stepLog{}, nil
	}
	// The exit code of a publish step does not say what it published
	// (qits-5285): without its log, qits-artifacts is asked.
	var unread unreadPublish
	if logErr != nil && *l.ExitCode == 0 && isPublishArtifacts(run) {
		if run.ExitedAt == nil {
			run.ExitedAt = ptr(s.now())
		}
		if unread, err = s.settleUnread(ctx, r, *w, run, logErr); err != nil {
			return false, err
		}
		if unread.wait != "" {
			run.Detail = ptr(clip(unread.wait))
			return true, s.saveStep(ctx, run)
		}
	}
	whole := read.Whole
	if !need {
		whole = extra.Whole
	}
	unreadExtra := extraErr != nil && !errors.Is(extraErr, system.ErrNoLog) && !errors.Is(extraErr, target.ErrLogWithheld)
	if extraErr != nil && !errors.Is(extraErr, system.ErrNoLog) {
		s.log().Info("a step's log could not be read whole before its lease ends", "step run", run.ID, "error", extraErr)
	}
	if run.Phase == string(dsl.Build) && run.Step == dsl.PactParityStep && run.Owner == string(dsl.OwnerPlatform) {
		// The parity report (qits-3721), whatever the verdict; it never
		// changes it.
		s.keepParityReport(ctx, r, run, whole)
	}
	fetchedPacts := run.Phase == string(dsl.Dependencies) && run.Step == dsl.DeployedPactsStep && run.Owner == string(dsl.OwnerPlatform)
	pactsTold := false
	if fetchedPacts {
		if pactsTold, err = s.keepDeployedPacts(ctx, r, run, whole); err != nil {
			return false, err
		}
	}
	log := read.Tail
	// What failed, from the whole log where it was read: a runner's summary
	// may sit above a report that fills the log's last lines.
	var note string
	var sum *failures.Summary
	if *l.ExitCode != 0 && logErr == nil {
		from := log
		if whole != "" {
			from = whole
		}
		note, sum = failureNote(from, read.GoErrors)
	}
	// Node reached its own heap limit (qits-5647), and the kernel killed nothing.
	heap := sum != nil && sum.NodeHeap && !lostToMemory(l, log) && !lostToMemory(l, whole)
	if s.pipe != nil && l.SlotType != "IMAGE_BUILD" && stepOwnerRef.MatchString(l.ID) {
		// qits-3958: what the command used, for what the step asks next.
		peakLog := log
		if !need {
			peakLog = extra.Tail
			if extraErr != nil {
				peakLog = s.lastPage(ctx, l.ID)
			}
		}
		// Killed by the kernel, or out of memory inside its limit: a JVM
		// sizes its heap from the limit it starts under, so a learned
		// figure smaller than the declared one is a smaller heap, and the
		// build ends with java.lang.OutOfMemoryError, exit 1 (qits-3985).
		// So does one that a kill broke while it ran, whose log may not be
		// readable any more (qits-5462).
		starved := !heap && ranOutOfMemory(l, read.Tail, read.Kept) || *l.ExitCode != 0 && brokenByKill(run)
		// qits-5462: one that exited 0 after a kill passed, and is not run
		// again, but its limit was too small: it teaches that.
		// qits-5647: node without a heap limit of its own takes one from the
		// container's memory, so out of heap below the declared figure
		// teaches that too. At the declared figure it teaches nothing.
		killed := starved || heap && underLearned(run) || lostToMemory(l, peakLog)
		// qits-4007: only a command that ran to its end teaches. One that
		// ran again at its declared figure after it ran out of memory is
		// no sample: a JVM sizes its heap from that limit, so it shows
		// what the declared figure gives. qits-4034: it is recorded as a
		// raise instead, its peak the only measure of what the step
		// needs, which raises the figure for the next few runs (Learned);
		// before, it was lost and the next run was killed again.
		raise := *l.ExitCode == 0 && run.MemoryRetries > 0 && !killed
		// qits-5647: nor is one that ran again for node's heap with the same
		// memory, which changes nothing in what the step asks.
		if (*l.ExitCode == 0 && run.MemoryRetries == 0 && run.HeapRetries == 0 || killed || raise) && !appBundleBuiltUnkept(run, whole) {
			if err := s.learn(ctx, r, run, peakLog, killed, raise); err != nil {
				s.log().Warn("a step's memory peak was not recorded", "step run", run.ID, "error", err)
			}
		}
		if starved && underLearned(run) {
			how := "was killed for its memory"
			if !l.OOMKilled {
				how = "ran out of memory"
			}
			return true, s.moreMemory(ctx, run, l.ID, ReasonExited, how)
		}
	}
	run.ExitCode, run.OomKilled = int32Of(l.ExitCode), &l.OOMKilled
	if run.StartedAt == nil {
		run.StartedAt = ptr(s.now())
	}
	defer s.end(ctx, l.ID, ReasonExited)
	if err := s.keepLog(ctx, run, l.ID, whole, errors.Join(logErr, extraErr)); err != nil {
		return false, err
	}
	if need {
		s.keepTests(ctx, run, read)
	} else {
		s.keepTests(ctx, run, extra)
	}
	if errors.Is(logErr, system.ErrNoLog) && read.Kept == "" {
		// keepLog notes no log that is not there; a step whose verdict reads
		// it says which command and what the answer was (qits-3969).
		if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(unreadLogTail(l.ID, logErr))}); err != nil {
			return false, err
		}
	}
	if *l.ExitCode == 0 {
		// A step that exited 0 succeeded: a log that could not be read
		// loses what it printed, never its verdict (qits-3937). The note
		// says so on the run.
		detail := ""
		switch {
		case logErr != nil:
			detail = unreadLog(logErr)
		case unreadExtra:
			detail = unreadLog(extraErr)
		}
		if isReport(run) {
			own := tool.BoundLines(log, text(run.Nonce))
			if logErr != nil {
				stored, err := s.reportStored(ctx, run, "its log is unread")
				if err != nil {
					return false, err
				}
				detail += "; " + stored
			} else {
				d, failed, err := s.reportDetail(ctx, run, own)
				if err != nil {
					return false, err
				}
				if failed != "" {
					return false, s.fail(ctx, w, run, FailStep, failed)
				}
				detail = d
				if err := s.keepPasses(ctx, r, run, whole); err != nil {
					return false, err
				}
				sum, _ := reports.Parse(own)
				b, _ := json.Marshal(sum)
				if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(summaryTail(log, reports.SummaryPrefix, string(b), read.Cut))}); err != nil {
					return false, err
				}
			}
		}
		if _, publish := automations.KindOfStep(run.Step); run.Phase == string(dsl.Automation) && publish && run.Owner == string(dsl.OwnerPlatform) {
			// What the publish step made, for the automation's outcome; read
			// before the lease ends and its container goes. Unread, the
			// step runs again (qits-5044): it makes its commit anew from the
			// same worktree on the same fold and force-pushes it to the
			// kind's own branch, and only the commit its last run names is
			// taken in (automations.proven). A log that was read and holds no
			// summary is the automation's failure.
			if logErr != nil {
				return s.lost(ctx, w, run, "its log cannot be read, so what it published is unknown: "+logErr.Error())
			}
			if sum, ok := automations.ParseSummary(tool.BoundLines(log, text(run.Nonce))); ok {
				b, _ := json.Marshal(sum)
				if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(summaryTail(log, automations.SummaryPrefix, string(b), read.Cut))}); err != nil {
					return false, err
				}
			}
		}
		if fetchedPacts && !pactsTold {
			// Whether there was a pact decides what an empty list means from
			// now on (qits-4846): the fetch runs again until it is known.
			why := "it did not say how many pacts it fetched"
			if logErr != nil {
				why = "its log cannot be read, so whether there was a deployed pact is unknown: " + logErr.Error()
			}
			return s.lost(ctx, w, run, why)
		}
		if run.Phase == string(dsl.Publish) && run.Step == dsl.StageArtifactsStep && run.Owner == string(dsl.OwnerPlatform) {
			// What the stage step wrote, recorded as it ends: the publish
			// step's check holds the files to it. Unread, there is no
			// record to hold them to, so the step stages again: it only
			// writes the release's files from the tag.
			if err := logErr; err != nil {
				return s.lost(ctx, w, run, "its log cannot be read, so what it staged is unknown: "+err.Error())
			}
			staged, ok := publish.ParseStaged(tool.BoundLines(log, text(run.Nonce)))
			if !ok {
				return false, s.fail(ctx, w, run, FailStep, "it printed no record of what it staged")
			}
			b, _ := json.Marshal(staged)
			if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(summaryTail(log, publish.StagedPrefix, string(b), read.Cut))}); err != nil {
				return false, err
			}
		}
		if run.Phase == string(dsl.Publish) && run.Step == dsl.PublishArtifactsStep && run.Owner == string(dsl.OwnerPlatform) {
			// What the release published, read before the lease ends.
			// Unread, it is what qits-artifacts holds (settleUnread), stored
			// as the summary the step would have printed.
			switch {
			case unread.failed != "":
				return false, s.fail(ctx, w, run, FailStep, unread.failed)
			case unread.again != "":
				// It adopts what is there, so running again is safe.
				return s.lost(ctx, w, run, unread.again)
			}
			sum, tail := unread.summary, log
			if sum == nil {
				read, ok := publish.ParseSummary(tool.BoundLines(log, text(run.Nonce)))
				if !ok {
					return false, s.fail(ctx, w, run, FailStep, "it printed no summary of what it published")
				}
				sum = &read
			} else {
				tail, detail = unreadLogTail(l.ID, logErr), HeldNote+logErr.Error()
			}
			b, _ := json.Marshal(*sum)
			if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(summaryTail(tail, publish.SummaryPrefix, string(b), read.Cut))}); err != nil {
				return false, err
			}
		}
		if note, err := s.testsPassed(ctx, r, run); err != nil {
			return false, err
		} else if note != "" {
			// After the note on an unread log, which starts a detail.
			detail = strings.TrimPrefix(detail+"\n"+note, "\n")
		}
		if err := s.finish(ctx, run, apigen.ReleaseStepStateSucceeded.String(), detail); err != nil {
			return false, err
		}
		if dsl.IsCheckout(run.Phase, run.Step, run.Owner) {
			w.Sha = &run.Sha
			return false, s.queries().SetWorktreeSha(ctx, store.SetWorktreeShaParams{ID: w.ID, Sha: &run.Sha})
		}
		return false, nil
	}
	if *l.ExitCode == storeChanged && dsl.IsCheckout(run.Phase, run.Step, run.Owner) {
		return s.lost(ctx, w, run, "a step that ran repository code had changed the object store on the volume; the checkout put it back and stopped before git used it")
	}
	if overtaken(run, *l.ExitCode) {
		return false, s.endOvertaken(ctx, w, run, read.Kept)
	}
	if notPrepared(run) {
		// The fold's directory lacked a submodule the release kept: the move
		// removed what was there, and the release is planned with nothing
		// kept (lastNotPrepared).
		if err := s.finish(ctx, run, apigen.ReleaseStepStateFailed.String(), "A submodule in the fold's worktree was not as its checkout left it; the release prepares its worktree again."); err != nil {
			return false, err
		}
		return true, s.replan(ctx, w, "the fold's worktree was not as its checkouts left it")
	}
	if missing, ok := dsl.LacksBorrowed(log + "\n" + whole); ok && *l.ExitCode == dsl.LacksBorrowedExit && s.pipe != nil {
		return s.lacksBorrowed(ctx, w, run, missing)
	}
	why, failure := fmt.Sprintf("it exited with %d", *l.ExitCode), FailStep
	if l.OOMKilled {
		why, failure = why+": the kernel killed it for its memory", FailMemory
		if others := OtherProcessesOf(log); others != "" {
			why += " (other processes in the container: " + others + ")"
		}
	}
	// The log was read above, before the lease ends and its container goes.
	if logErr != nil {
		why += "; its log cannot be read here (" + logErr.Error() + "); it was ended all the same"
	} else {
		current := run.Generation == w.Generation && w.State != Left
		if heap && current && mayHeapAgain(run) {
			return true, s.heapAgain(ctx, run)
		}
		if heap {
			why, failure = why+nodeHeapWhy(run), FailMemory
		}
		why += note
		if err := s.saveFailures(ctx, run.ID, sum); err != nil {
			return false, err
		}
		again, err := s.testsFailed(ctx, r, run, sum)
		if err != nil {
			return false, err
		}
		if again && failure == FailStep && current {
			return true, s.testAgain(ctx, run, sum)
		}
	}
	// A failed step keeps its log whole up to a bound, and past it its
	// head, its tail and every error line between them (qits-3944).
	if read.Kept != "" {
		if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(read.Kept)}); err != nil {
			return false, err
		}
	}
	return false, s.fail(ctx, w, run, failure, why)
}

// logPatience is how long after a step exited its log may fail to be read
// before its lease is ended all the same. A step daemon whose connection died
// is back within 90 s (README, "A dead connection").
const logPatience = 2 * time.Minute

// exitedLogPatience is logPatience for a step that exited 0 and prints a
// summary: a runner that dropped is usually back within minutes, and its
// summary is what the release records of it (qits-3937).
const exitedLogPatience = 10 * time.Minute

// LogUnreadNote starts the detail of a step that exited 0 and whose log
// could not be read: it succeeded on its exit code, and what it printed
// is lost.
const LogUnreadNote = "It exited 0; its log could not be read, so it succeeded on its exit code and what it printed is unknown: "

// HeldNote starts the detail of a publish step that exited 0 and whose log
// could not be read, and that succeeded because qits-artifacts holds every
// artifact of its release (qits-5285).
const HeldNote = "It exited 0; its log could not be read, and qits-artifacts holds every artifact of the release: "

// UnreadLogPrefix starts the note stored (log_tail) for a step whose log could
// not be read (qits-3969).
const UnreadLogPrefix = "qits-release: the log of this step could not be read before its lease ended"

// unreadLogTail is the step log of a step whose command ref's log could
// not be read: which command, and the answer the read got.
func unreadLogTail(ref string, err error) string {
	return logTail(fmt.Sprintf("%s.\nqits-release: command %s; the read answered: %v\n", UnreadLogPrefix, ref, err))
}

// keepLog stores what a step that ends keeps of its log (qits-4008): whole,
// as the read of command ref's log gave it, with the error it ended with. A
// log read to its end is stored though it is empty: the step wrote nothing.
// With nothing read, a note that says why goes to log_tail, and the stored log
// of an earlier attempt stays (qits-5622, StepLog); a log that is not there
// (system.ErrNoLog) gets no note.
func (s *Service) keepLog(ctx context.Context, run store.ReleaseStepRun, ref, whole string, readErr error) error {
	if whole == "" && readErr != nil {
		if errors.Is(readErr, system.ErrNoLog) {
			return nil
		}
		return s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(unreadLogTail(ref, readErr))})
	}
	return s.queries().SetStepLog(ctx, store.SetStepLogParams{StepRunID: run.ID, Attempt: &run.Attempt, Text: whole, Cut: logCut(whole), StoredAt: s.now()})
}

// unreadLog is the note on a step that exited 0 with its log unread.
func unreadLog(err error) string { return LogUnreadNote + err.Error() }

// needsLog says whether the verdict of a step that exited with exit reads
// its log: a failed step's tail, and the summaries the platform's deployed
// pacts, report, automation publish, stage and publish steps print.
func needsLog(run store.ReleaseStepRun, exit int) bool {
	platform := run.Owner == string(dsl.OwnerPlatform)
	if exit != 0 {
		return !(exit == storeChanged && dsl.IsCheckout(run.Phase, run.Step, run.Owner))
	}
	_, publishes := automations.KindOfStep(run.Step)
	return platform && (run.Phase == string(dsl.Dependencies) && run.Step == dsl.DeployedPactsStep ||
		run.Phase == string(dsl.Build) && run.Step == dsl.ReportsStep ||
		run.Phase == string(dsl.Automation) && publishes ||
		run.Phase == string(dsl.Publish) && (run.Step == dsl.StageArtifactsStep || run.Step == dsl.PublishArtifactsStep))
}

// lost runs a step again whose lease ended without a verdict, at most
// MaxAttempts times in all; then the step fails with the reason. requeued
// says it runs again: its worktree starts nothing else before it, so the
// steps keep their order.
func (s *Service) lost(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, why string) (requeued bool, err error) {
	// qits-3962: a lease lost with its node is no attempt of the step. The
	// request moves to another node, and this run is superseded with it.
	if s.wasMoved(run.RequestID) {
		return true, nil
	}
	if moved, err := s.lostRequest(ctx, run.RequestID); err != nil || moved {
		return true, err
	}
	// The attempts asked again for a lease that never started, or for a
	// new token, do not count.
	if lostTimes := run.Attempt - run.StartTimeouts - run.TokenRenewals - repeatsForMemory(run) - run.BorrowRetries - run.TestRetries; lostTimes >= s.maxAttempts() {
		return false, s.fail(ctx, w, run, FailLeaseLost, fmt.Sprintf("the runner lost the step %d times; the last time %s", lostTimes, why))
	}
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d was lost (%s); it runs again.", run.Attempt, why)))
	return true, s.again(ctx, run)
}

// maxBorrowRetries is how often a step's runs of one worktree run again
// because their container did not see what the store borrows (qits-4030):
// once in a new container, once on another node.
const maxBorrowRetries = 2

// lacksBorrowed answers a step whose container does not see missing, the
// node git mirror's objects the request's store borrows (qits-4030,
// dsl.LacksBorrowedExit). The first time, the container ends and the step
// runs again in a new one, which the runner makes with the mirror's
// objects. When a new container lacks them too, the node cannot give them:
// the request moves, to a node with a free place or, with none, back into
// the queue (moveOff), and its store is made again there. The count is
// kept on the step's runs and adds up over every move: past
// maxBorrowRetries the step fails, naming the missing mount.
func (s *Service) lacksBorrowed(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, missing string) (bool, error) {
	q := s.queries()
	done, err := q.StepBorrowRetries(ctx, store.StepBorrowRetriesParams{WorktreeID: run.WorktreeID, Phase: run.Phase, Step: run.Step, Owner: run.Owner})
	if err != nil {
		return false, err
	}
	why := "its container does not see " + missing + ", the node git mirror's objects the request's store borrows"
	if done >= maxBorrowRetries {
		return false, s.fail(ctx, w, run, FailStep, fmt.Sprintf("%s; it ran again %d times, in a new container and on another node, and the mount was still missing", why, done))
	}
	run.BorrowRetries++
	if err := q.SetStepBorrowRetries(ctx, store.SetStepBorrowRetriesParams{ID: run.ID, BorrowRetries: run.BorrowRetries}); err != nil {
		return false, err
	}
	if err := s.pipe.endLive(ctx, run.RequestID, "it does not see "+missing); err != nil {
		return false, err
	}
	if done == 0 {
		s.log().Warn("a request's container lacks the objects its store borrows; it is made again", "request", run.RequestID, "step run", run.ID, "missing", missing)
		run.Detail = ptr(clip(fmt.Sprintf("Attempt %d ran in a container that %s; the container is made again and the step runs again.", run.Attempt, strings.TrimPrefix(why, "its container "))))
		return true, s.again(ctx, run)
	}
	v, err := q.GetVolume(ctx, run.RequestID)
	if err != nil {
		return false, err
	}
	if err := s.pipe.moveOff(ctx, v); err != nil {
		return false, err
	}
	s.log().Warn("a request's new container lacks the objects its store borrows too; the request moves", "request", run.RequestID, "from", text(v.TargetID), "missing", missing)
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d ran in a new container that %s too; the request moves to another node.", run.Attempt, strings.TrimPrefix(why, "its container "))))
	return true, s.again(ctx, run)
}

// again queues run to run as a new attempt, under a new owner ref. The store
// clears memory_broken_at, log_tail and failures with the attempt
// (UpdateStepRun).
func (s *Service) again(ctx context.Context, run store.ReleaseStepRun) error {
	run.State, run.Attempt, run.LeaseID, run.OwnerRef, run.StartedAt, run.GrantedAt = apigen.ReleaseStepStateQueued.String(), run.Attempt+1, nil, nil, nil, nil
	run.TokenExpiresAt, run.ExitedAt, run.MemoryBrokenAt = nil, nil, nil
	return s.saveStep(ctx, run)
}

// fail fails a step for failure (FailMemory, …). When it belongs to the
// worktree's newest move, the worktree fails and the rest of that move is
// skipped, but the report step of a build that has something to report on
// (reportsAfter). That step's own failure changes nothing but itself.
func (s *Service) fail(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, failure, why string) error {
	after := afterFailure(*w, run)
	if after && failure == FailPlan {
		// It could not be started. Never a PLAN failure: that one plans the
		// whole build again once this service changed (replanStale).
		return s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), "Skipped: it could not run after the build failed: "+why)
	}
	if soft, err := s.failSoftly(ctx, *w, run, failure); err != nil {
		return err
	} else if soft {
		s.log().Warn("a bootstrap release's stage or publish step failed; its images are built without what it would have submitted",
			"request", w.RequestID, "worktree", w.Name, "step", run.Step, "failure", failure, "why", why)
		return s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), BootstrapSkipNote+failure+": "+why)
	}
	if err := s.queries().SetStepFailure(ctx, store.SetStepFailureParams{ID: run.ID, Failure: &failure}); err != nil {
		return err
	}
	if err := s.finish(ctx, run, apigen.ReleaseStepStateFailed.String(), why); err != nil {
		return err
	}
	if after || run.Generation != w.Generation || w.State == Left {
		return nil
	}
	keep, err := s.reportsAfter(ctx, run, failure)
	if err != nil {
		return err
	}
	skipped, err := s.queries().SkipQueued(ctx, store.SkipQueuedParams{
		WorktreeID: w.ID, Generation: w.Generation, Detail: clip("Skipped: " + run.Phase + "/" + run.Step + " failed."), At: s.now(), Keep: keep,
	})
	if err != nil {
		return err
	}
	for _, sk := range skipped {
		s.stepChanged(ctx, sk)
	}
	w.State, w.Detail = Failed, ptr(clip(run.Phase+"/"+run.Step+" failed: "+why))
	if err := s.setWorktree(ctx, *w); err != nil {
		return err
	}
	s.phasesEnded(*w, run.Generation)
	return nil
}

// overtaken says whether run is the publish step of an automation that ended
// because the request's fold moved before it started. The exit code alone does
// not say so: the release commit step uses the same one, and a repository's
// own script may exit with it.
func overtaken(run store.ReleaseStepRun, exit int) bool {
	_, publishes := automations.KindOfStep(run.Step)
	return exit == automations.ExitSuperseded && publishes &&
		run.Phase == string(dsl.Automation) && run.Owner == string(dsl.OwnerPlatform)
}

// endOvertaken ends an overtaken publish step as SUPERSEDED, which is no event
// (stepIsTold, qits-5603): nothing failed, and the new fold runs its own
// automations. Its worktree, of which it is the last step, ends as after a
// failure. kept is what is kept of its log.
func (s *Service) endOvertaken(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, kept string) error {
	const why = "superseded: the request's fold moved before it started"
	if kept != "" {
		if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(kept)}); err != nil {
			return err
		}
	}
	if err := s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), why); err != nil {
		return err
	}
	if run.Generation != w.Generation || w.State == Left {
		return nil
	}
	w.State, w.Detail = Failed, ptr(clip(run.Phase+"/"+run.Step+" "+why))
	return s.setWorktree(ctx, *w)
}

// BootstrapSkipNote starts the detail of a bootstrap release's stage or
// publish step that failed and was skipped instead (failSoftly).
const BootstrapSkipNote = "Skipped, not failed: this release builds release-tools, the image this step runs in, so its failure does not stop the image build (qits-3941). It failed with "

// softFailures are the failures of a step's own run: what a stale binary
// in release-tools does (exits non-zero, prints no record, hangs, dies).
// A plan, a lease or an image the platform cannot give fails any release
// alike and is no sign of the bootstrap.
var softFailures = []string{FailStep, FailMemory, FailTimeout, FailLeaseLost}

// failSoftly says whether run, failing for failure, is the platform's
// stage or publish step of a bootstrap release (bootstrapRelease), which
// is skipped rather than failed. A release that cannot be read fails as
// any other.
func (s *Service) failSoftly(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun, failure string) (bool, error) {
	if !stageOrPublish(run) || !slices.Contains(softFailures, failure) || run.Generation != w.Generation || w.State == Left {
		return false, nil
	}
	r, err := s.queries().GetRequest(ctx, w.RequestID)
	if err != nil {
		return false, err
	}
	soft, err := s.bootstrapRelease(ctx, r, w, run)
	if err != nil {
		s.log().Warn("whether a release is a bootstrap release is not known; the step fails", "request", w.RequestID, "step", run.Step, "error", err)
		return false, nil
	}
	return soft, nil
}

// stageOrPublish says whether run is the platform's stage or publish step.
func stageOrPublish(run store.ReleaseStepRun) bool {
	return run.Phase == string(dsl.Publish) && run.Owner == string(dsl.OwnerPlatform) &&
		(run.Step == dsl.StageArtifactsStep || run.Step == dsl.PublishArtifactsStep)
}

// stageSkipped says whether the stage step of run's move was skipped: then
// there is no record of what it staged for the publish step to hold the
// files to.
func (s *Service) stageSkipped(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: run.Generation})
	if err != nil {
		return false, err
	}
	for _, st := range runs {
		if st.Step == dsl.StageArtifactsStep && st.Phase == string(dsl.Publish) && st.Owner == string(dsl.OwnerPlatform) {
			return st.State == apigen.ReleaseStepStateSkipped.String(), nil
		}
	}
	return false, nil
}

// finish ends a step in a final state.
func (s *Service) finish(ctx context.Context, run store.ReleaseStepRun, state, detail string) error {
	run.State, run.FinishedAt, run.VolumeRefusedAt = state, ptr(s.now()), nil
	run.Detail = nil
	if detail != "" {
		run.Detail = ptr(clip(detail))
	}
	if err := s.saveStep(ctx, run); err != nil {
		return err
	}
	if isReport(run) {
		// It may be the last step of a build that failed before it.
		s.reportEnded(ctx, run)
	}
	return nil
}

// saveStep stores a step run and tells it: the live API always, qits-events if
// it is an event (stepIsTold).
func (s *Service) saveStep(ctx context.Context, run store.ReleaseStepRun) error {
	run.UpdatedAt, run.Detail = s.now(), safe(run.Detail)
	if !waitsForLease(run) {
		// It waits on its node no more (qits-4386).
		run.WaitOn, run.WaitRoomMb = nil, nil
		// No longer in the queue (qits-3996).
		if err := s.queueWait(ctx, run, false); err != nil {
			return err
		}
	}
	if err := s.queries().UpdateStepRun(ctx, store.UpdateStepRunParams{
		ID: run.ID, State: run.State, OwnerRef: run.OwnerRef, LeaseID: run.LeaseID, Attempt: run.Attempt,
		ExitCode: run.ExitCode, OomKilled: run.OomKilled, Detail: run.Detail, StartedAt: run.StartedAt,
		FinishedAt: run.FinishedAt, UpdatedAt: run.UpdatedAt, GrantedAt: run.GrantedAt, StartTimeouts: run.StartTimeouts,
		TimeoutSeconds: run.TimeoutSeconds, TokenExpiresAt: run.TokenExpiresAt, TokenRenewals: run.TokenRenewals,
		ExitedAt: run.ExitedAt, WaitOn: run.WaitOn, WaitRoomMb: run.WaitRoomMb, VolumeRefusedAt: run.VolumeRefusedAt,
		MemoryRetries: run.MemoryRetries, HeapRetries: run.HeapRetries,
	}); err != nil {
		return err
	}
	s.stepChanged(ctx, run)
	return nil
}

// settle gives the worktree the state of its newest move: the phase of its
// next step, READY when every step is done, unchanged when it failed, left
// or waits for its plan.
func (s *Service) settle(ctx context.Context, w store.ReleaseWorktree) error {
	if w.State == Left || w.State == Lent || w.State == Failed || w.Planned < w.Generation {
		return nil
	}
	live, err := s.queries().ListLiveStepsOfWorktree(ctx, w.ID)
	if err != nil {
		return err
	}
	state := Ready
	for _, run := range live {
		if run.Generation == w.Generation {
			state = map[string]string{string(dsl.Checkout): InCheckout, string(dsl.Dependencies): InDependencies, string(dsl.Automation): InAutomation}[run.Phase]
			if state == "" {
				state = InBuild
			}
			break
		}
	}
	if state == w.State {
		return nil
	}
	w.State, w.Detail = state, nil
	if err := s.setWorktree(ctx, w); err != nil {
		return err
	}
	if state == Ready {
		s.phasesEnded(w, w.Generation)
	}
	return nil
}

// unchanged says whether a step can be skipped:
//   - a read-only checkout origin check that already succeeded on any worktree
//     of this request at the exact same commit (never skipped on a release
//     worktree, where migration-versions also compares against main).
//
// A dependency step with a key is never skipped here: keyUnchanged tells it
// so through its environment, and it checks the worktree itself (qits-3976).
// A release in its fold's worktree is the one exception (keptFromFold).
func (s *Service) unchanged(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun, step dsl.PlanStep) (bool, string, error) {
	if isOriginCheck(run.Phase, run.Step) && w.Kind != apigen.ReleaseWorktreeKindRelease.String() {
		_, err := s.queries().LastGoodStepOfRequestAtSha(ctx, store.LastGoodStepOfRequestAtShaParams{
			RequestID: run.RequestID, Phase: run.Phase, Step: run.Step, Digest: run.Digest, Sha: run.Sha,
		})
		if err == nil {
			return true, "Skipped: already verified on this commit in another worktree.", nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, "", err
		}
	}
	return false, "", nil
}

// keyed says whether step is a dependency step with a key: one that may
// fetch nothing when its key did not change (dsl.DepsKeptEnv).
func keyed(step dsl.PlanStep) bool {
	return step.Phase == dsl.Dependencies && len(step.Key) > 0
}

// depsEnv tells a keyed dependency step that its key did not change since
// it last succeeded in its worktree (keyUnchanged). The step then checks
// that what that run left is all still in the worktree before it fetches
// nothing: the store's record cannot see the volume (qits-3976). Anything
// that cannot be read leaves the step to fetch.
func (s *Service) depsEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if !keyed(step) {
		return nil, nil
	}
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		s.log().Warn("a dependency step's worktree could not be read; it fetches", "step", run.ID, "error", err)
		return nil, nil
	}
	same, err := s.keyUnchanged(ctx, r, w, run, step)
	if err != nil {
		s.log().Warn("whether a dependency step's key changed could not be read; it fetches", "step", run.ID, "error", err)
		return nil, nil
	}
	if !same {
		return nil, nil
	}
	return map[string]string{dsl.DepsKeptEnv: "1"}, nil
}

// keyUnchanged says whether a keyed dependency step succeeded in this
// worktree doing what it does now, since the volume was held, with no key
// file changed since that commit.
func (s *Service) keyUnchanged(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun, step dsl.PlanStep) (bool, error) {
	since, err := s.heldSince(ctx, run.RequestID)
	if err != nil {
		return false, err
	}
	last, err := s.queries().LastGoodStep(ctx, store.LastGoodStepParams{WorktreeID: w.ID, Phase: run.Phase, Step: run.Step, Digest: run.Digest, Since: since})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if last.Sha == run.Sha {
		return true, nil
	}
	changes, err := s.Githost.Changes(ctx, r.RepoID, run.Sha, last.Sha)
	if err != nil || changes.Truncated {
		return false, nil
	}
	paths := make([]string, 0, len(changes.Files))
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
		if f.OldPath != nil {
			paths = append(paths, *f.OldPath)
		}
	}
	return !dsl.KeyTouched(step.Key, paths), nil
}

// stepOf finds a run's step in the plan of its commit. A step that is no
// longer there, or does something else now, is an error.
func (s *Service) stepOf(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) (dsl.PlanStep, error) {
	plan, err := s.planOf(ctx, r, run.Sha)
	if err != nil {
		return dsl.PlanStep{}, err
	}
	for _, ph := range plan.Phases {
		for _, step := range ph.Steps {
			if string(step.Phase) == run.Phase && step.Name == run.Step && dsl.StepDigest(step) == run.Digest {
				return step, nil
			}
		}
	}
	if w, err := s.queries().GetWorktree(ctx, run.WorktreeID); err == nil {
		var extra []dsl.PlanStep
		switch w.Kind {
		case apigen.ReleaseWorktreeKindAutomation.String():
			extra, err = s.automationSteps(w.Name)
		case apigen.ReleaseWorktreeKindReleaseCommit.String():
			extra = s.releaseCommitSteps()
		case apigen.ReleaseWorktreeKindRelease.String():
			if move, ok := releaseMove(plan); ok {
				extra = []dsl.PlanStep{move}
			}
		}
		if err == nil {
			for _, step := range extra {
				if string(step.Phase) == run.Phase && step.Name == run.Step && dsl.StepDigest(step) == run.Digest {
					return step, nil
				}
			}
		}
	}
	return dsl.PlanStep{}, notInPlan(fmt.Sprintf("the plan at %s has no step %s/%s doing what it did when it was planned", short(run.Sha), run.Phase, run.Step))
}

// notInPlan is stepOf's error for a step its commit's plan no longer has.
type notInPlan string

func (e notInPlan) Error() string { return string(e) }

// buildkitDetail is why a build step that builds images does not run.
const buildkitDetail = "Owed: this step builds an image through BuildKit (buildctl). It needs BUILDKIT_HOST, and a builder " +
	"that pulls the base images from the gated registries with a credential of its own: a build step gets no token or " +
	"credential, because it runs the repository's code. Feature qits-3379 provides that builder; until then the fold's " +
	"verdict is BLOCKED. The fold's other steps still run."

// automationBuildkitDetail is why an automation's run step that builds
// through BuildKit (cli-tapes) does not run: interim, until a tapes kit
// exists (qits-3750).
const automationBuildkitDetail = "Owed: this automation builds through BuildKit (buildctl). It needs BUILDKIT_HOST and a " +
	"credential, and a step that runs the repository's code is given neither. It is owed to the platform until a tapes " +
	"kit exists (qits-3750); a person, an admin agent or the delivery desk waives the fold's automations."

// runnable is the step as a container runs it: a builtin that reads the
// worktree (the lockfile origin check, the consistency check) becomes a
// 0-MB platform step that runs this service's binary in ToolsImage. It gets
// no token: getsToken names no builtin. The run step of a background
// automation gets its lower CPU priority here (qits-5541).
func (s *Service) runnable(step dsl.PlanStep, fresh map[string]bool) (dsl.PlanStep, error) {
	if _, ok := dsl.ToolCommand(step.Builtin); !ok {
		return automations.Prioritised(s.withOutputs(step, fresh)), nil
	}
	if s.ToolsImage == "" {
		return step, fmt.Errorf("the step %q cannot run: no image carries it (QITS_RELEASE_TOOLS_IMAGE is not set), "+
			"and no build may pass without it", step.Name)
	}
	return dsl.ToolStep(step, s.ToolsImage), nil
}

// redact replaces every bearer: a log line or an error never carries one
// into a detail.
func redact(s string) string { return tool.Redact(s) }

// buildTime is the time OwnBuildScript puts before a line of an image build
// (qits-5234), and buildQuiet starts the line it prints, after its time, for
// each minute without output.
var buildTime = regexp.MustCompile(`^\[\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ\] `)

const buildQuiet = "qits-release: no output for "

// failureExcerpt is why run failed: the last n lines of what its last attempt
// printed, or its detail when nothing of that was kept. A note that the log
// could not be read says nothing of why (UnreadLogPrefix).
func failureExcerpt(run store.ReleaseStepRun, n int) string {
	tail := text(run.LogTail)
	if lines := lastLines(tail, n); lines != "" && !strings.HasPrefix(tail, UnreadLogPrefix) {
		return lines
	}
	return text(run.Detail)
}

// lastLines are the last n lines of a log as a failure quotes them. An image
// build's come without their times, as a detail is cut after 1000 bytes
// (clip), and of the lines in a row that say it was silent only the last,
// which names the whole time: an hour of them would hide the reason.
func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	var out []string
	silent := false // the line after this one says so
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		l := lines[i]
		at := buildTime.FindString(l)
		l = l[len(at):]
		was := silent
		silent = at != "" && strings.HasPrefix(l, buildQuiet)
		if !silent || !was {
			out = append(out, l)
		}
	}
	slices.Reverse(out)
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func int32Of(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}

// The bounds of a step's log as this service reads it.
const (
	// maxLogPages is the most pages one read follows from the start
	// (256 KiB each): maxWholeLog, what every step keeps whole
	// (qits-4008). A longer log's end, where the failure is, is read by
	// seeking to it (logEnd), never page by page (qits-3984).
	maxLogPages = maxWholeLog / logPageBytes
	// logPageBytes is the most a page of a command's log holds.
	logPageBytes = 256 << 10
	// maxEndPages is the most pages read from wholeLogTail before the end
	// found: eight at 256 KiB, more on a runner with smaller pages.
	maxEndPages = 64
	// maxSeeks bounds the reads that look for a log's end: each reads at
	// most one page, and their offsets double, then halve.
	maxSeeks = 64
	// maxLogRead bounds one read of a log, all its pages, so a slow runner
	// holds the pass no longer.
	maxLogRead = 3 * time.Minute
	// maxLogTail is the most of a log's tail kept with a summary step's
	// run (a failed step keeps more: maxFailedLog).
	maxLogTail = 64 << 10
)

// readLog reads a step's log from the start, page by page, as far as
// internal/nodehome has it now: its newest part of at most maxLogTail bytes and
// what a failed step keeps of it (logKeeper), both redacted. A step that
// exited still has its container, so it is read before its lease ends. The log
// is redacted (tool.Pages) before any of them cuts it (qits-5633).
// internal/nodehome may drop lines at a page boundary (ticket qits-3497).
func (s *Service) readLog(ctx context.Context, leaseID string) (stepLog, error) {
	ctx, cancel := context.WithTimeout(ctx, maxLogRead)
	defer cancel()
	var b strings.Builder
	var k logKeeper
	whole := logKeeper{bounds: wholeBounds}
	cut := false
	var pages tool.Pages
	take := func(text string) {
		b.WriteString(text)
		k.write(text)
		whole.write(text)
	}
	done := func(err error) (stepLog, error) {
		take(pages.End())
		// A read that failed past its first page leaves the rest unread;
		// one that read nothing keeps nothing.
		if err != nil && b.Len() > 0 {
			k.unread, whole.unread = true, true
		}
		raw := b.String()
		all := whole.text()
		// The lines the archetypes print for this service alone are read, then left out.
		drop := func(log string) string { return failures.DropGoErrors(testcount.Drop(log)) }
		return stepLog{Tail: drop(logTail(raw)), Cut: cut || len(raw) > maxLogTail, Kept: drop(k.text()),
			Whole: drop(all), Tests: testcount.Of(all), GoErrors: failures.ReadGoErrors(all)}, err
	}
	after := ""
	for range maxLogPages {
		p, err := s.System.LogPage(ctx, leaseID, after)
		if err != nil {
			return done(err)
		}
		take(pages.Next(p.Text))
		if b.Len() > 2*maxLogTail {
			kept := rawTail(b.String(), maxLogTail)
			b.Reset()
			b.WriteString(kept)
			cut = true
		}
		if !p.Truncated || p.Next == "" || p.Next == after {
			return done(nil)
		}
		after = p.Next
	}
	// More pages than one read follows. Where the cursor is a byte offset
	// (a command's log), the end is read instead: the middle stays unread
	// (qits-3984).
	from, ok := byteCursor(after)
	if !ok || !s.seekable(leaseID) {
		k.unread, whole.unread, cut = true, true, true
		return done(nil)
	}
	start, err := s.logEnd(ctx, leaseID, from)
	if err != nil {
		k.unread, whole.unread, cut = true, true, true
		return done(nil)
	}
	// The end is read from wholeLogTail before it: what every step keeps
	// of it, and more than a failed step keeps (failedLogTail).
	start = max(from, start-wholeLogTail)
	cut = true
	b.Reset()
	if start > from {
		k.gap(cutLine("the middle of the log, unread,"))
		whole.gap(cutLine("the middle of the log, unread,"))
	}
	after = strconv.FormatInt(start, 10)
	for i := range maxEndPages {
		p, err := s.System.LogPage(ctx, leaseID, after)
		if err != nil {
			return done(err)
		}
		text := p.Text
		if i == 0 && start > from {
			// It starts inside a line: a line that ends on this page goes with the middle.
			pages, text = pagesFromLine(text)
		}
		take(pages.Next(text))
		if b.Len() > 2*maxLogTail {
			kept := rawTail(b.String(), maxLogTail)
			b.Reset()
			b.WriteString(kept)
		}
		if !p.Truncated || p.Next == "" || p.Next == after {
			return done(nil)
		}
		after = p.Next
	}
	k.unread, whole.unread = true, true
	return done(nil)
}

// seeker is a System whose log cursor for leaseID is a byte offset into
// the log, so a read may start anywhere in it: the pipeline's commands.
type seeker interface {
	Seekable(leaseID string) bool
}

func (s *Service) seekable(leaseID string) bool { return seekableOf(s.System, leaseID) }

func seekableOf(sys system.System, leaseID string) bool {
	sk, ok := sys.(seeker)
	return ok && sk.Seekable(leaseID)
}

// byteCursor reads a log cursor as the byte offset it is.
func byteCursor(after string) (int64, bool) {
	n, err := strconv.ParseInt(after, 10, 64)
	return n, err == nil && n >= 0
}

// logEnd finds, by seeking, an offset at which the read of a command's log
// reaches its end with text: the page at from has more after it. The
// offsets probed double from from until a page reaches the end, then
// halve between the last page that had more and the first past the end.
// Each probe reads one page, so a log of any size takes at most maxSeeks
// reads, never every page (qits-3984).
func (s *Service) logEnd(ctx context.Context, leaseID string, from int64) (int64, error) {
	return logEndOf(ctx, s.System, leaseID, from)
}

// logEndOf is logEnd, read through sys.
func logEndOf(ctx context.Context, sys system.System, leaseID string, from int64) (int64, error) {
	lo, hi, step := from, int64(-1), int64(logPageBytes)
	for range maxSeeks {
		x := lo + step
		if hi >= 0 {
			if hi-lo <= 1 {
				return lo, nil
			}
			x = lo + (hi-lo)/2
		}
		p, err := sys.LogPage(ctx, leaseID, strconv.FormatInt(x, 10))
		if err != nil {
			return 0, err
		}
		switch {
		case p.Truncated:
			lo, step = x, step*2
		case p.Text != "":
			return x, nil
		default:
			hi = x
		}
	}
	return lo, nil
}

// logTail is the newest whole lines of log, at most maxLogTail bytes,
// every bearer redacted, one that log ends inside too, with no NUL byte and
// nothing that is not UTF-8 (store.Text): a step's output is whatever its
// commands printed.
func logTail(log string) string { return store.Text(rawTail(tool.RedactCut(log), maxLogTail)) }

// summaryTail is what a summary step that succeeded keeps of its log
// (qits-3939): its output's tail, with every line that carries prefix
// taken out, and last the summary as the service read it from the lines
// bound to the run's nonce: prefix + summary. Its readers take the last
// prefix line, so they read that one and never a line the step's output
// merely printed. The output gives way to the summary within maxLogTail:
// a long output never pushes the summary out. Where output was left out
// (cut says the log read was already only its tail), a cutLine says so
// (qits-3944).
func summaryTail(log, prefix, summary string, cut bool) string {
	line := prefix + summary
	lines := strings.Split(log, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if !strings.Contains(l, prefix) {
			kept = append(kept, l)
		}
	}
	rest := strings.TrimRight(logTailOf(strings.Join(kept, "\n"), max(maxLogTail-len(line)-1, 0), cut), "\n")
	if rest == "" {
		return line
	}
	return rest + "\n" + line
}

// earlierCut is the cutLine at the start of a log kept as its tail.
var earlierCut = cutLine("earlier lines")

// logTailOf is logTail at most limit bytes, with a cutLine first when
// anything was left out: by this cut, or already (cut) by the read. When
// limit leaves no room for its tail, the cutLine stands alone.
func logTailOf(log string, limit int, cut bool) string {
	log = store.Text(redact(log))
	if !cut && len(log) <= limit {
		return log
	}
	if log == "" {
		return earlierCut + "\n"
	}
	rest := store.Text(rawTail(log, max(limit-len(earlierCut)-1, 0)))
	return earlierCut + "\n" + rest
}

// rawTail is the newest whole lines of log, at most limit bytes. A cut
// with no newline after it may start inside a character: store.Text
// mends that where it is stored.
func rawTail(log string, limit int) string {
	if len(log) <= limit {
		return log
	}
	return fromLine(log[len(log)-limit:])
}

// fromLine is text, which may start inside a line, from its first whole line
// on. Without one it starts behind what may be the rest of a bearer, which
// nothing would recognise as one (qits-5561).
func fromLine(text string) string {
	if _, rest, ok := strings.Cut(text, "\n"); ok {
		return rest
	}
	return strings.TrimLeftFunc(text, tool.InBearer)
}

// pagesFromLine is the page text of a log that is read from where a seek led,
// from its first whole line on, and the tool.Pages that redacts it and what
// follows. A page without a line end starts inside a word, for all that is known.
func pagesFromLine(text string) (tool.Pages, string) {
	if _, rest, ok := strings.Cut(text, "\n"); ok {
		return tool.Pages{}, rest
	}
	return tool.PagesInside(""), text
}

// tokenQueue is the part of a step token's life kept for its lease's wait
// in the queue. A lease that waits longer is asked for again with a new
// token (tokenTooShort).
const tokenQueue = 30 * time.Minute

// tokenLife is how long a step's token lives: the queue allowance, the
// start limit for every time a lease may be asked for again after one that
// never started, the step's run limit and its grace; at most the longest
// qits-idp gives its kind (a repo-read token: ReadCredentialMaxLife). The
// token is deleted when the step's lease ends too.
func (s *Service) tokenLife(step dsl.PlanStep) time.Duration {
	life := tokenQueue + time.Duration(MaxStartRetries+1)*s.startTimeout() +
		time.Duration(step.TimeoutSeconds)*time.Second + runGrace
	return min(life, maxTokenLife(step))
}

// maxTokenLife is the longest life qits-idp gives a step's token.
func maxTokenLife(step dsl.PlanStep) time.Duration {
	if fetchOnly(step) {
		return ReadCredentialMaxLife
	}
	return idptokens.MaxExpiresIn
}
