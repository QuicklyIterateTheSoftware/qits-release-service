package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The automations of a request (feature qits-3378), as the gates and the
// APIs read them from the rows the automations service writes.

// StoredAutomations is the automations gate and the approvals automation
// output needs, read from this service's own rows.
type StoredAutomations struct {
	Service *Service
}

// Gate passes when a person waived the fold or every owed kind is done;
// it fails when one failed, and is pending while one runs, waits or
// committed output the next fold takes in, or is owed to the platform (a
// run step owed a BuildKit builder, qits-3750) until a person waives it.
// A fold whose kinds are not decided yet is pending: the gate is
// fail-closed.
func (a StoredAutomations) Gate(ctx context.Context, r store.ReleaseRequest, sha string) (Gate, error) {
	q := a.Service.queries()
	if _, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: r.ID, MergedSha: sha}); err == nil {
		return Gate{State: GatePassed, Detail: "A person waived the automations for this fold."}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Gate{}, err
	}
	if _, err := q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: r.ID, Sha: sha}); errors.Is(err, pgx.ErrNoRows) {
		return Gate{State: GatePending, Detail: "The automations of this fold are not decided yet."}, nil
	} else if err != nil {
		return Gate{}, err
	}
	rows, err := q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: sha})
	if err != nil {
		return Gate{}, err
	}
	var failed, owed, waiting, checked []string
	for _, row := range rows {
		label := labelOf(row.Kind)
		switch row.State {
		case automations.Failed:
			if owedBuildkit(row.Failure) {
				owed = append(owed, label)
				continue
			}
			failed = append(failed, failedLabel(label, row.Detail))
		case automations.Requested, automations.Running, automations.Committed, automations.Superseded, automations.Waiting:
			waiting = append(waiting, label)
		case automations.Deferred:
			checked = append(checked, row.Kind)
		}
	}
	switch {
	case len(failed) > 0:
		// Each failed kind quotes why (its row's detail): a kind refused
		// before any step ran has no step log to read it from. The whole is
		// clipped, as the gate stores it and the request's REJECTED detail
		// quotes it (varchar(4000)).
		return Gate{State: GateFailed, Detail: clip("Failed: " + strings.Join(failed, "; ") + ".")}, nil
	case len(waiting) > 0:
		return Gate{State: GatePending, Detail: "Waiting for: " + strings.Join(waiting, ", ") + "."}, nil
	case len(owed) > 0:
		// Interim (qits-3750): owed to the platform, not broken code. It stays
		// pending, fail-closed, until a person waives the fold's automations.
		return Gate{State: GatePending, Detail: "Owed to the platform: " + strings.Join(owed, ", ") + " (needs a BuildKit builder no " +
			"release step is given, qits-3750); a person waives the automations of this fold."}, nil
	case len(checked) > 0:
		return Gate{State: GatePassed, Detail: "QA checks: " + strings.Join(checked, ", ") + "."}, nil
	}
	return Gate{State: GatePassed, Detail: "No automation is owed on this fold."}, nil
}

// failedDetailLen bounds the detail one failed kind quotes in the gate.
const failedDetailLen = 400

// failedLabel is a failed kind as the gate names it: its label and, when
// its row says why, the reason, e.g. "Dependency bump (refusing to bump
// ${x}: it is defined in pom.xml, not in a/pom.xml)".
func failedLabel(label string, detail *string) string {
	why := strings.TrimSpace(text(detail))
	if why == "" {
		return label
	}
	return label + " (" + clipTo(why, failedDetailLen) + ")"
}

// owedBuildkit says a FAILED row's run step was owed a BuildKit builder
// rather than failed (qits-3750).
func owedBuildkit(failure []byte) bool {
	var f automations.Failure
	return len(failure) > 0 && json.Unmarshal(failure, &f) == nil && f.Reason == automations.OwedBuildkit
}

func labelOf(kind string) string {
	if k, ok := automations.KindOf(kind); ok {
		return k.Label
	}
	return kind
}

// Requirements are an automation:<kind> requirement for each kind whose
// output the fold changes and that needs an approval (Java
// AutomationContentSource): an agent or a person, authors not excluded,
// at most 20 paths named in its detail, all of them in its items.
func (a StoredAutomations) Requirements(ctx context.Context, r store.ReleaseRequest, sha string, changed []string) ([]Requirement, error) {
	var reqs []Requirement
	for i, k := range automations.Kinds {
		if len(k.Admits) == 0 {
			continue
		}
		globs := k.Paths
		if k.Name == "entity-exposure" {
			path, err := a.entities(ctx, r, sha)
			if err != nil {
				return nil, err
			}
			globs = []string{path}
		}
		var hit []string
		for _, p := range changed {
			if slices.ContainsFunc(globs, func(g string) bool { return dsl.MatchGlob(g, p) }) {
				hit = append(hit, p)
			}
		}
		if len(hit) == 0 {
			continue
		}
		reason := k.Label + " changed"
		detail := hit
		if len(hit) > 20 {
			reason += fmt.Sprintf(" (20 of %d changed paths listed)", len(hit))
			detail = hit[:20]
		}
		reqs = append(reqs, Requirement{ID: "automation:" + k.Name, Reason: reason, Admits: slices.Clone(k.Admits),
			Detail: detail, Items: hit, Position: 600 + i})
	}
	return reqs, nil
}

// entities is the entity map's path at sha (release.yml's
// contracts.entities, else docs/entities.json).
func (a StoredAutomations) entities(ctx context.Context, r store.ReleaseRequest, sha string) (string, error) {
	content, err := a.Service.Githost.File(ctx, r.RepoID, sha, dsl.ReleasePath)
	if errors.Is(err, githost.ErrNotFound) {
		return automations.DefaultEntitiesPath, nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrGithost, dsl.ReleasePath, err)
	}
	if p := automations.EntitiesPath([]byte(content)); p != "" {
		return p, nil
	}
	return automations.DefaultEntitiesPath, nil
}

// AutomationView is one kind at the request's fold, as Java answers it.
type AutomationView = apigen.ReleaseRequestAutomationDto

// AutomationsView is the request's kinds at its fold.
type AutomationsView = apigen.ReleaseAutomationsDto

// AutomationList lists the kinds of the request's fold.
func (s *Service) AutomationList(ctx context.Context, repoID, ref string) (AutomationsView, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return AutomationsView{}, err
	}
	out := AutomationsView{RequestQualifiedID: r.QualifiedID, FoldSha: r.MergedSha, Automations: []AutomationView{}}
	if r.MergedSha == nil {
		return out, nil
	}
	rows, err := q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: *r.MergedSha})
	if err != nil {
		return out, err
	}
	// runIds: the kind's step runs at the fold (its run and publish steps,
	// each attempt), oldest first; the CLI shows the newest.
	steps, err := q.ListAutomationStepRuns(ctx, store.ListAutomationStepRunsParams{RequestID: r.ID, Sha: *r.MergedSha})
	if err != nil {
		return out, err
	}
	runs := map[string][]string{}
	for _, st := range steps {
		kind, _ := automations.KindOfStep(st.Step)
		runs[kind] = append(runs[kind], strconv.FormatInt(st.ID, 10))
	}
	waiver, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: r.ID, MergedSha: *r.MergedSha})
	waived := err == nil
	for _, row := range rows {
		v := AutomationView{Kind: row.Kind, Label: labelOf(row.Kind), State: row.State, Detail: row.Detail, RunIds: append([]string{}, runs[row.Kind]...),
			ResultSha: row.ResultSha, UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339Nano),
			BumpID: nil, Branch: nil, Failure: nil, Reason: nil}
		if row.ResultSha != nil {
			v.Branch = ptr(strings.TrimPrefix(strings.TrimSuffix(r.FoldBranch, "/fold"), "") + "/auto/" + row.Kind)
		}
		if len(row.Failure) > 0 {
			var f automations.Failure
			if json.Unmarshal(row.Failure, &f) == nil {
				v.Failure = &apigen.ReleaseAutomationFailureDto{Step: f.Step, Image: f.Image, ExitCode: f.ExitCode, Excerpt: f.Excerpt, Reason: f.Reason}
				if f.Reason != "" {
					v.Reason = ptr(f.Reason)
				}
			}
		}
		if waived && row.State == automations.Failed {
			v.State, v.Reason = "WAIVED", ptr(waiver.Reason)
		}
		out.Automations = append(out.Automations, v)
	}
	return out, nil
}

// Foldless refuses a rerun on a request whose sources do not fold
// (qits-5232, qits-5237): no step of its fold, sources or automations starts
// before a new fold lands (checkout.worktreeRunnable), so a rerun would only
// restart its release time. state is the one the caller read: a fold that
// lands meanwhile makes the refusal old, and the caller asks again; a fold
// that fails right after the check leaves the rerun taken, and it runs with
// the next fold.
func Foldless(qualifiedID, state string, detail *string) error {
	var repair string
	switch state {
	case SourceMissing:
		repair = "Push the missing branch again, or take it out of the request."
	case Conflicted:
		repair = "Solve the conflict and push the branch."
	default:
		return nil
	}
	why := strings.TrimSpace(text(detail))
	if why != "" {
		why += " "
	}
	return refuse(http.StatusConflict, "Release request %s is %s: its sources do not fold, so nothing of it can be run again. %s%s", qualifiedID, state, why, repair)
}

// Regenerate owes one kind of the request's fold a run again (Java
// regenerate): 404 for an unknown kind, 409 when the request is not open,
// has no fold or none now, the kind does not apply or already runs. The
// memory limit is taken without a fold now: the ask is kept for the next.
func (s *Service) Regenerate(ctx context.Context, repoID, ref, kind string, c Caller) (string, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return "", err
	}
	if err := c.admitRequest(ctx, q, ruleRerun, r, ""); err != nil {
		return "", err
	}
	kind = strings.ToLower(kind)
	if _, ok := automations.KindOf(kind); !ok {
		return "", refuse(http.StatusNotFound, "No automation kind %s.", kind)
	}
	// THE FOLD IS READ UNDER THE REPOSITORY'S LOCK (qits-5298), where folds
	// land and are decided: read before it, a fold decided in between left the
	// ask on the commit the request had moved off, and it was lost.
	id := ""
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		id, err = regenerate(ctx, q, r, kind, c)
		return err
	})
	return id, err
}

// regenerate is Regenerate's write, under the repository's lock.
func regenerate(ctx context.Context, q *store.Queries, r store.ReleaseRequest, kind string, c Caller) (string, error) {
	if !isOpen(r) {
		return "", refuse(http.StatusConflict, "Release request %s is %s; an automation runs only on an open request.", r.QualifiedID, r.State)
	}
	if kind != automations.MemoryLimitKind {
		if err := Foldless(r.QualifiedID, r.State, r.Detail); err != nil {
			return "", err
		}
	}
	if r.MergedSha == nil {
		return "", refuse(http.StatusConflict, "Release request %s has no fold yet; an automation runs on a fold.", r.QualifiedID)
	}
	row, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: kind})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(http.StatusConflict, "The automations of %s's fold are not decided yet; ask again shortly.", r.QualifiedID)
	}
	if err != nil {
		return "", err
	}
	// The memory limit applies only to a request asked for it (qits-3831):
	// on a fold that deploys, regenerate is that ask. It is stored on the
	// request, so every later fold owes the kind a run too.
	asking := kind == automations.MemoryLimitKind && row.State == automations.NotApplicable && text(row.Detail) == automations.MemoryLimitUnasked
	switch {
	case row.State == automations.Requested || row.State == automations.Running || row.State == automations.Waiting:
		return "", refuse(http.StatusConflict, "%s of %s already runs (%s); it cannot be asked for again until it ends.", labelOf(kind), r.QualifiedID, row.State)
	case row.State == automations.NotApplicable && !asking:
		return "", refuse(http.StatusConflict, "%s does not apply to %s: %s.", labelOf(kind), r.QualifiedID, text(row.Detail))
	}
	detail := "asked again by " + c.name()
	if kind == automations.MemoryLimitKind {
		if _, err := q.UpsertAutomationAsk(ctx, store.UpsertAutomationAskParams{RequestID: r.ID, Kind: kind, AskedBy: c.name(), AskedAt: now(), AskedByAgentID: c.agentID()}); err != nil {
			return "", err
		}
		if asking {
			detail = "owed a run at this fold: " + c.name() + " asked for a memory limit"
		}
	}
	if _, err := q.RequestAutomationAgain(ctx, store.RequestAutomationAgainParams{ID: row.ID, Detail: detail, At: now()}); err != nil {
		return "", err
	}
	return row.ID, nil
}

// Waive lets the request's fold ship without its automations (Java
// waiveAutomations): a person, an admin agent or the platform's delivery desk, names the
// fold it looked at and why.
func (s *Service) Waive(ctx context.Context, repoID, ref, foldSha, reason string, c Caller) (View, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return View{}, err
	}
	if !c.Admin() && !c.approvingDesk() {
		return View{}, refuse(http.StatusForbidden, "Only a person, an admin agent or the platform's delivery desk waives the automations.")
	}
	if strings.TrimSpace(foldSha) == "" || strings.TrimSpace(reason) == "" {
		return View{}, refuse(http.StatusBadRequest, "A waiver names the fold (foldSha) and the reason.")
	}
	switch {
	case r.State == Ready || !isOpen(r):
		return View{}, refuse(http.StatusConflict, "Release request %s is %s; there is no automations gate left to waive.", r.QualifiedID, r.State)
	case r.MergedSha == nil:
		return View{}, refuse(http.StatusConflict, "Release request %s has no fold yet; there is nothing to waive.", r.QualifiedID)
	case *r.MergedSha != foldSha:
		return View{}, refuse(http.StatusConflict, "Release request %s is on %s now, not %s; re-read it and waive the fold you are looking at.", r.QualifiedID, short(*r.MergedSha), short(foldSha))
	}
	g, err := StoredAutomations{s}.Gate(ctx, r, foldSha)
	if err != nil {
		return View{}, err
	}
	if g.State == GatePassed {
		return View{}, refuse(http.StatusConflict, "The automations gate of %s has passed at this fold; there is nothing to waive.", r.QualifiedID)
	}
	if err := q.InsertWaiver(ctx, store.InsertWaiverParams{ID: uuid.NewString(), RequestID: r.ID, MergedSha: foldSha,
		Actor: c.name(), Reason: clip(strings.TrimSpace(reason)), WaivedAt: now(), ActorAgentID: c.agentID()}); err != nil {
		return View{}, err
	}
	if err := s.EvaluateAll(ctx); err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// DependencyChange is one change a dependency bump applied (Java
// DependencyChangeView).
type DependencyChange struct {
	CommitSha          *string  `json:"commitSha"`
	Ecosystem          string   `json:"ecosystem"`
	ManifestPath       string   `json:"manifestPath"`
	Name               string   `json:"name"`
	From               *string  `json:"from"`
	To                 string   `json:"to"`
	UpstreamRepository *string  `json:"upstreamRepository"`
	Versions           []string `json:"versions"`
	// Location and Changelog are what qits-maintenance's change carries
	// (Java pending.Change, CiClient.changes): where in the manifest, and
	// the changelogs the move pulls in.
	Location  *string                `json:"location,omitempty"`
	Changelog *automations.Changelog `json:"changelog,omitempty"`
}

// DependencyChanges are what the bump qits-maintenance asked for applies
// at the request's fold.
func (s *Service) DependencyChanges(ctx context.Context, repoID, ref string) (apigen.ReleaseRequestDependencyChangesDto, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	out := apigen.ReleaseRequestDependencyChangesDto{MergedSha: r.MergedSha, Dependencies: []apigen.ReleaseDependencyChangeDto{}, Detail: nil}
	if err != nil {
		return out, err
	}
	bump, err := q.GetDependencyBump(ctx, r.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		out.Detail = ptr("qits-maintenance asked for no dependency bump on this request.")
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var changes []DependencyChange
	_ = json.Unmarshal(bump.Changes, &changes)
	var commit *string
	if r.MergedSha != nil {
		if row, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: "dependency-bump"}); err == nil {
			commit = row.ResultSha
			out.Detail = row.Detail
		}
	}
	for _, c := range changes {
		c.CommitSha = commit
		if c.Changelog != nil && c.UpstreamRepository == nil && c.Versions == nil {
			c.UpstreamRepository, c.Versions = &c.Changelog.Repository, c.Changelog.Versions
		}
		if c.Versions == nil {
			c.Versions = []string{}
		}
		d := apigen.ReleaseDependencyChangeDto{CommitSha: c.CommitSha, Ecosystem: c.Ecosystem, ManifestPath: c.ManifestPath, Name: c.Name,
			From: c.From, To: c.To, UpstreamRepository: c.UpstreamRepository, Versions: c.Versions, Location: text(c.Location)}
		if c.Changelog != nil {
			d.Changelog = &apigen.ReleaseChangelogDto{Repository: c.Changelog.Repository, Versions: c.Changelog.Versions}
		}
		out.Dependencies = append(out.Dependencies, d)
	}
	return out, nil
}

// name is the caller as a waiver or a run names it.
func (c Caller) name() string {
	for _, n := range []string{c.Principal, c.Subject} {
		if n != "" {
			return n
		}
	}
	return "unknown"
}

// OweFold owes the request a fold and folds it soon: an automation
// committed output the fold takes in.
func (s *Service) OweFold(ctx context.Context, requestID string) error {
	if err := s.queries().OweFold(ctx, requestID); err != nil {
		return err
	}
	s.Kick()
	return nil
}

// AskBump is qits-maintenance asking for a request that carries an owed
// dependency bump (Java's open with changes): the branch goes on the
// active request as Open puts it, and the request owes the bump its
// changes name. Only the platform (qits:system) asks, and always by
// itself: the request is automatic.
func (s *Service) AskBump(ctx context.Context, repoID, rawBranch, rawPriority string, changes json.RawMessage, c Caller) (Asked, error) {
	if !c.has(roleSystem) {
		return Asked{}, refuse(http.StatusForbidden, "Only the platform (qits:system) asks for a dependency bump.")
	}
	var list []DependencyChange
	dec := json.NewDecoder(strings.NewReader(string(changes)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil || len(list) == 0 || len(changes) > 256<<10 {
		return Asked{}, refuse(http.StatusBadRequest, "changes is a list of the dependencies the bump moves (ecosystem, manifestPath, name, from, to).")
	}
	for _, d := range list {
		if d.Ecosystem == "" || d.Name == "" || d.To == "" || !safeManifest(d.ManifestPath) {
			return Asked{}, refuse(http.StatusBadRequest, "A dependency change names its ecosystem, a manifest path inside the repository, its name and the version it moves to.")
		}
		// A bump moves the platform's own dependencies only (owner ruling):
		// a third-party coordinate, or a value the bump step would refuse,
		// is refused here.
		if err := automations.CheckChange(automations.Change{Ecosystem: d.Ecosystem, ManifestPath: d.ManifestPath, Name: d.Name,
			From: d.From, To: d.To, Location: d.Location, Changelog: d.Changelog}, s.GoModulePrefix); err != nil {
			return Asked{}, refuse(http.StatusBadRequest, "%s.", err.Error())
		}
	}
	stored, _ := json.Marshal(list)
	// A REQUEST THE ASK OPENS IS NEVER SEEN WITHOUT IT (qits-3995): its ask
	// is stored in the transaction that creates it, so no automations pass
	// decides its fold as "asked for no bump" in between.
	a, err := s.open(ctx, repoID, rawBranch, rawPriority, c, true, func(ctx context.Context, q *store.Queries, id string) error {
		_, err := q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: id, Changes: stored, AskedBy: c.name(),
			AskedAt: now(), Opened: true})
		return err
	})
	if err != nil || a.Placement.Outcome == Created {
		return a, err
	}
	var changed []store.ReleaseAutomation
	err = s.tx(ctx, repoID, func(q *store.Queries) error {
		changed, err = s.reask(ctx, q, a, stored, c)
		return err
	})
	if err != nil {
		return a, err
	}
	for _, row := range changed {
		_ = s.Events.Publish(ctx, events.NameAutomationChanged, row.UpdatedAt, automations.AutomationEvent(row, a.Request.QualifiedID))
	}
	if len(changed) > 0 && s.KickAutomations != nil {
		s.KickAutomations()
	}
	return a, nil
}

// BumpRestarts is how often a newer ask may run a request's bump again once
// it ran (qits-3933, owner decision): past it the request keeps the list it
// has and ships, and the newer versions wait for the next request.
const BumpRestarts = 3

// bumpWaits is the note a bump's detail carries once a newer ask no longer
// restarts it.
var bumpWaits = fmt.Sprintf("qits-maintenance asked for newer versions; they wait for the next request, as this request's bump "+
	"already ran again for %d newer asks", BumpRestarts)

// reask stores the ask on the request and, when it is a newer list than the
// one stored, owes the current fold's bump a run with it (qits-3933): a
// bump that has not started just runs the newer list; one that ran is
// owed a run again, and one that runs is left to end, the next fold
// running it again (its carry-over compares the lists). Either counts as a
// restart, and past BumpRestarts the stored list stays as it is and the
// bump's detail says the newer versions wait. It answers the rows it
// changed. While no fold has landed it only stores the list, within the same
// limit.
func (s *Service) reask(ctx context.Context, q *store.Queries, a Asked, stored []byte, c Caller) ([]store.ReleaseAutomation, error) {
	params := store.UpsertDependencyBumpParams{RequestID: a.Request.ID, Changes: stored, AskedBy: c.name(), AskedAt: now(),
		Opened: a.Placement.Outcome == Created}
	prev, err := q.GetDependencyBump(ctx, a.Request.ID)
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return nil, err
	}
	if !first && automations.SameChanges(prev.Changes, stored) {
		_, err = q.UpsertDependencyBump(ctx, params)
		return nil, err
	}
	r, err := q.GetRequest(ctx, a.Request.ID)
	if err != nil {
		return nil, err
	}
	// THE FIRST ASK MAY COME WHILE NO FOLD LANDS (qits-5296): the next one may
	// land on the commit decided last, the bump not applicable, and is not
	// decided again then. So the bump is owed a run at that commit now: the
	// gate waits for it as the fold lands, or its run is owed anew there
	// (automations.resume), and a fold on another commit decides it anyway.
	// A newer list never touches the row then, as a fold may be taking in its
	// commit: the fold that lands runs the bump again (landNewerBump).
	landed := slices.Contains(GateStates, r.State)
	var row *store.ReleaseAutomation
	if r.MergedSha != nil && (landed || isFoldable(r)) {
		got, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: "dependency-bump"})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			row = &got
		}
	}
	if first {
		if _, err := q.UpsertDependencyBump(ctx, params); err != nil {
			return nil, err
		}
		// THE FIRST ASK CAME AFTER THE FOLD WAS DECIDED (qits-3995): the ask
		// joined a request whose fold a pass had already decided, the bump not
		// applicable. Left so, the request carried no commit. The bump is owed
		// a run at that fold. (A request the ask opens carries its ask from
		// the start, and a decision reads the ask under this same lock.)
		if row == nil || row.State != automations.NotApplicable {
			return nil, nil
		}
		again, err := q.RequestBumpAgain(ctx, store.RequestBumpAgainParams{ID: row.ID, Was: row.State, Changes: stored, At: now(),
			Detail: "owed a run at this fold: " + c.name() + " asked for a bump"})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []store.ReleaseAutomation{again}, nil
	}
	// A row that has not started runs whatever is stored when it starts; a
	// fold not decided yet decides with it.
	restart := row != nil && slices.Contains([]string{automations.Running, automations.Committed, automations.Fresh, automations.Failed}, row.State)
	if restart && prev.Restarts >= BumpRestarts {
		noted, err := q.NoteOnAutomation(ctx, store.NoteOnAutomationParams{ID: row.ID, Note: bumpWaits, At: now()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return []store.ReleaseAutomation{noted}, err
	}
	if _, err := q.UpsertDependencyBump(ctx, params); err != nil {
		return nil, err
	}
	if !landed {
		return nil, nil
	}
	if row == nil || row.State == automations.Running {
		// A running bump ends with the list it was told; the fold its commit
		// makes runs it again with this one, or its end does when it made none
		// (automations.update).
		if restart {
			_, err = q.CountBumpRestart(ctx, r.ID)
		}
		return nil, err
	}
	switch row.State {
	case automations.Requested, automations.Waiting:
	case automations.Committed, automations.Fresh, automations.Failed:
		if _, err := q.CountBumpRestart(ctx, r.ID); err != nil {
			return nil, err
		}
	default:
		return nil, nil
	}
	again, err := q.RequestBumpAgain(ctx, store.RequestBumpAgainParams{ID: row.ID, Was: row.State, Changes: stored, At: now(),
		Detail: "owed a run at this fold: " + c.name() + " asked for newer versions"})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []store.ReleaseAutomation{again}, nil
}

// landNewerBump owes the bump at the commit a fold lands on a run when it
// ended there with another list than the one stored: a newer one was asked
// for while no fold had landed (qits-5298), or the request came back to a
// commit decided under an older list. It runs in the transaction that lands
// the fold, so the gate is never open in between; a commit not decided yet
// has no row, and its decision reads the list. A bump under way runs the
// stored list when it starts or once it ended, and a committed one is taken in
// by the fold it owes, whose decision compares the lists. A fold a person
// waived ships as it is. r is the request before it lands.
func (s *Service) landNewerBump(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string, box *outbox) error {
	bump, err := q.GetDependencyBump(ctx, r.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: r.ID, Sha: sha, Kind: "dependency-bump"})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ran := row.State == automations.Fresh || row.State == automations.Failed
	if !ran && row.State != automations.NotApplicable || automations.SameChanges(row.Changes, bump.Changes) {
		return nil
	}
	if _, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: r.ID, MergedSha: sha}); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Coming back to an older commit is no restart by a newer ask.
	if ran && text(r.MergedSha) == sha {
		if _, err := q.CountBumpRestart(ctx, r.ID); err != nil {
			return err
		}
	}
	again, err := q.RequestBumpAgain(ctx, store.RequestBumpAgainParams{ID: row.ID, Was: row.State, Changes: bump.Changes, At: now(),
		Detail: "owed a run at this fold: " + bump.AskedBy + " asked for newer versions before it landed"})
	if err != nil {
		return err
	}
	box.add(func(ctx context.Context) {
		_ = s.Events.Publish(ctx, events.NameAutomationChanged, again.UpdatedAt, automations.AutomationEvent(again, r.QualifiedID))
		if s.KickAutomations != nil {
			s.KickAutomations()
		}
	})
	return nil
}

// safeManifest is a relative path that stays inside the repository.
func safeManifest(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
