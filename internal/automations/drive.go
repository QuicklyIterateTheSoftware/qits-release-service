package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// drive moves one kind's row on: a waiting kind runs once the source kinds
// are fresh, a requested one starts its steps, a running one takes its
// steps' outcome.
func (s *Service) drive(ctx context.Context, a store.ReleaseAutomation, r store.ReleaseRequest) error {
	if r.MergedSha == nil || *r.MergedSha != a.Sha {
		// The next decision supersedes it.
		return nil
	}
	if !slices.Contains(s.States, r.State) {
		// A request that is no longer open (withdrawn, closed) folds no
		// more: its owed run is superseded, never started. One that folds
		// again (PENDING) to this very commit is owed it anew (resume).
		return s.update(ctx, a, Superseded, "its request is "+r.State+"; an automation runs only on a fold of an open request", nil, nil, nil)
	}
	switch a.State {
	case Waiting:
		rows, err := s.q().ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: a.Sha})
		if err != nil {
			return err
		}
		if !SourcesSettled(rows) {
			return nil
		}
		// The sources settled and the fold still adds nothing to main: its
		// request is withdrawn, never regenerated (qits-3995).
		empty, err := AddsNothing(ctx, s.q(), s.Githost, r, a.Sha)
		if err != nil {
			return err
		}
		if empty {
			if text(a.Detail) == EmptyFoldDetail {
				return nil
			}
			return s.update(ctx, a, Waiting, EmptyFoldDetail, nil, nil, nil)
		}
		if err := s.update(ctx, a, Requested, "the source automations are fresh; owed a run at this fold", nil, nil, nil); err != nil {
			return err
		}
		s.Kick()
		return nil
	case Requested:
		return s.start(ctx, a, r)
	case Running:
		return s.follow(ctx, a, r)
	}
	return nil
}

// start runs a requested kind. The estate pins are computed first: nothing
// to pin is fresh at once.
func (s *Service) start(ctx context.Context, a store.ReleaseAutomation, r store.ReleaseRequest) error {
	if a.Kind == "dependency-bump" {
		// The bump runs the request's current ask, not the list its row was
		// decided with: a newer ask replaced it (qits-3933). The row keeps
		// what this run plans, so the run's environment, the proof of its
		// commit and the next fold's carry-over all read that one list.
		bump, err := s.q().GetDependencyBump(ctx, r.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && !SameChanges(a.Changes, bump.Changes) {
			a.Changes = bump.Changes
			if err := s.update(ctx, a, a.State, text(a.Detail), a.Generation, a.ResultSha, a.Failure); err != nil {
				return err
			}
		}
	}
	changes := a.Changes
	skipped := ""
	if a.Kind == "estate-pins" {
		pins, err := s.pins(ctx, r, a.Sha)
		if err != nil {
			return err
		}
		if len(pins) == 0 {
			return s.update(ctx, a, Fresh, fmt.Sprintf("unchanged at fold %s: every gitlink is at its repository's newest release", short(a.Sha)), nil, nil, nil)
		}
		changes, _ = json.Marshal(pins)
	}
	if a.Kind == MemoryLimitKind {
		var refused *Refusal
		plan, err := s.planMemory(ctx, r, a.Sha)
		if errors.As(err, &refused) {
			return s.update(ctx, a, Failed, refused.Reason, nil, nil, nil)
		} else if err != nil {
			return err
		}
		if len(plan.edits) == 0 {
			why := "qits-maintenance proposes no change"
			if len(plan.notes) > 0 {
				why = strings.Join(plan.notes, "; ")
			}
			return s.update(ctx, a, Fresh, fmt.Sprintf("unchanged at fold %s: %s", short(a.Sha), why), nil, nil, nil)
		}
		changes, _ = json.Marshal(plan.edits)
		skipped = strings.Join(plan.notes, "; ")
	}
	if k, _ := KindOf(a.Kind); k.RunEnv {
		// What the run is told is planned first: a change list the service
		// refuses (a third-party coordinate, a tag that is not there) fails
		// the kind before any step runs.
		var refused *Refusal
		rules, err := s.Rules(ctx, r, a)
		if errors.As(err, &refused) {
			return s.update(ctx, a, Failed, refused.Reason, nil, nil, nil)
		} else if err != nil {
			return err
		}
		if skipped = rules.SkippedDetail(); skipped != "" && rules.Message == "" {
			// Every change was skipped: the fold pins each one newer (qits-3930)
			// or no longer pins it (qits-4033).
			return s.update(ctx, a, Fresh, fmt.Sprintf("unchanged at fold %s: %s", short(a.Sha), skipped), nil, nil, nil)
		}
	}
	gen, err := s.Runner.RunAutomation(ctx, r.ID, a.Kind, a.Sha)
	if err != nil {
		return err
	}
	a.Changes = changes
	return s.update(ctx, a, Running, withSkipped("its steps run", skipped), &gen, nil, nil)
}

// follow takes a running kind's outcome.
func (s *Service) follow(ctx context.Context, a store.ReleaseAutomation, r store.ReleaseRequest) error {
	if a.Generation == nil {
		return s.update(ctx, a, Requested, "owed a run at this fold", nil, nil, nil)
	}
	o, err := s.Runner.Outcome(ctx, r.ID, a.Kind, *a.Generation)
	if err != nil || !o.Done {
		return err
	}
	switch {
	case o.Left:
		return s.update(ctx, a, Requested, "its worktree was left before its steps ran; owed a run at this fold", nil, nil, nil)
	case o.Failure != nil:
		failure, _ := json.Marshal(o.Failure)
		why := o.Failure.Step + " failed"
		switch o.Failure.Reason {
		case "MEMORY":
			if o.Failure.NodeHeap {
				why += ": node ran out of its own JavaScript heap; raise its heap limit or, where none is set, the step's memory"
			} else {
				why += ": the kernel killed it for its memory"
			}
		case OwedBuildkit:
			why = o.Failure.Step + " is owed to the platform: it builds through BuildKit, which no release step is given " +
				"(qits-3750); a person, an admin agent or the delivery desk waives the fold's automations"
		}
		return s.update(ctx, a, Failed, why, a.Generation, nil, failure)
	case o.Summary == nil:
		return s.update(ctx, a, Failed, "its publish step left no summary of what it made", a.Generation, nil, nil)
	case o.Summary.Commit == nil:
		return s.update(ctx, a, Fresh, fmt.Sprintf("unchanged at fold %s: the %s regeneration changed nothing under the commit paths", short(a.Sha), a.Kind), a.Generation, nil, nil)
	}
	commit, paths, why, skipped, err := s.proven(ctx, r, a, *o.Summary.Commit)
	if err != nil {
		return err
	}
	if why != "" {
		return s.update(ctx, a, Failed, why, a.Generation, nil, nil)
	}
	a.Paths = paths
	if err := s.update(ctx, a, Committed, withSkipped("committed "+short(commit)+"; the next fold takes it in", skipped), a.Generation, &commit, nil); err != nil {
		return err
	}
	return s.Folder.OweFold(ctx, r.ID)
}

// proven is the commit a publish step pushed, as this service knows it, or
// why it is refused: a step's log is not proof. The kind's branch must stand
// at the commit the step reported, that commit's one parent must be the
// fold, and every path it changes against the fold must be one the kind's
// rules admit, read from the githost. The fold takes in that commit by its
// id, so a later push to the branch is never folded.
//
// skipped is what the bump's detail says of the changes it skipped.
func (s *Service) proven(ctx context.Context, r store.ReleaseRequest, a store.ReleaseAutomation, reported string) (commit string, paths []string, why, skipped string, err error) {
	b, err := s.Githost.Branch(ctx, r.RepoID, Branch(r.FoldBranch, a.Kind))
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return "", nil, "its publish step reported " + short(reported) + ", but its branch is not in the githost", "", nil
	case err != nil:
		return "", nil, "", "", githostErr("the branch of "+a.Kind, err)
	case b.SHA != reported:
		return "", nil, fmt.Sprintf("its publish step reported %s, but its branch stands at %s", short(reported), short(b.SHA)), "", nil
	case len(b.Parents) != 1 || b.Parents[0] != a.Sha:
		return "", nil, fmt.Sprintf("its commit %s is not one commit on the fold %s", short(b.SHA), short(a.Sha)), "", nil
	}
	rules, err := s.Rules(ctx, r, a)
	if err != nil {
		return "", nil, "", "", err
	}
	changes, err := githost.AllChanges(ctx, s.Githost, r.RepoID, b.SHA, a.Sha)
	if err != nil {
		return "", nil, "", "", githostErr("the changes of "+short(b.SHA), err)
	}
	if changes.Truncated {
		return "", nil, fmt.Sprintf("its commit %s changes more paths than the githost lists; an automation commits no such commit", short(b.SHA)), "", nil
	}
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
		for _, p := range []*string{&f.Path, f.OldPath} {
			if p == nil {
				continue
			}
			if f.Gitlink() {
				if want, ok := rules.Gitlinks[*p]; !ok || f.NewSha == nil || *f.NewSha != want {
					return "", nil, fmt.Sprintf("its commit %s moves the gitlink %s, which %s does not set so", short(b.SHA), *p, a.Kind), "", nil
				}
				continue
			}
			if !rules.allowed(*p) {
				return "", nil, fmt.Sprintf("its commit %s changes %s, which is outside what %s may commit", short(b.SHA), *p, a.Kind), "", nil
			}
		}
	}
	sort.Strings(paths)
	return b.SHA, paths, "", rules.SkippedDetail(), nil
}

// withSkipped adds what a bump skipped to a detail.
func withSkipped(detail, skipped string) string {
	if skipped == "" {
		return detail
	}
	return detail + "; " + skipped
}

func (s *Service) update(ctx context.Context, a store.ReleaseAutomation, state, detail string, gen *int64, result *string, failure []byte) error {
	paths := a.Paths
	if paths == nil {
		paths = []string{}
	}
	p := store.UpdateAutomationParams{ID: a.ID, State: state, Detail: &detail, Generation: gen,
		ResultSha: result, Paths: paths, Failure: failure, Changes: a.Changes, UpdatedAt: s.now()}
	var row store.ReleaseAutomation
	var err error
	if a.Kind == "dependency-bump" && (state == Fresh || state == Failed) {
		row, err = s.endBump(ctx, a, p)
	} else {
		row, err = s.q().UpdateAutomation(ctx, p)
	}
	if err != nil {
		return err
	}
	s.written()
	if row.State != a.State && Ended(row.State) {
		s.changed(ctx, row)
	}
	if row.State != a.State && (row.State == Fresh || row.State == Failed) {
		s.settled()
	}
	return nil
}

// endBump writes the end p of a bump that left no commit, or owes it a run
// again when a newer list was asked for since it was told its own
// (qits-5298): no fold follows that would compare the lists. The ask is read
// under the repository's lock, where it is stored.
func (s *Service) endBump(ctx context.Context, a store.ReleaseAutomation, p store.UpdateAutomationParams) (row store.ReleaseAutomation, err error) {
	r, err := s.q().GetRequest(ctx, a.RequestID)
	if err != nil {
		return row, err
	}
	err = s.locked(ctx, r.RepoID, func(q *store.Queries) error {
		bump, err := q.GetDependencyBump(ctx, a.RequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && !SameChanges(a.Changes, bump.Changes) {
			detail := "owed a run at this fold: newer versions were asked for while it ran"
			p = store.UpdateAutomationParams{ID: a.ID, State: Requested, Detail: &detail, Paths: []string{}, Changes: bump.Changes, UpdatedAt: p.UpdatedAt}
		}
		row, err = q.UpdateAutomation(ctx, p)
		return err
	})
	return row, err
}

// Pin is one gitlink the estate pins move: a sibling's newest release.
type Pin struct {
	Name string `json:"name"`
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
	Tag  string `json:"tag"`
}

// submodule is one .gitmodules entry.
type submodule struct{ name, path, url string }

// submodules reads .gitmodules: each section's path and url.
func submodules(gitmodules string) []submodule {
	var out []submodule
	var cur *submodule
	for _, line := range strings.Split(gitmodules, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[submodule") {
			out = append(out, submodule{name: strings.Trim(strings.TrimPrefix(line, "[submodule"), ` "]`)})
			cur = &out[len(out)-1]
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || cur == nil {
			continue
		}
		switch strings.TrimSpace(k) {
		case "path":
			cur.path = strings.TrimSpace(v)
		case "url":
			cur.url = strings.TrimSpace(v)
		}
	}
	return out
}

// pins are the wrapper's gitlinks not at their sibling's newest release
// (Java's estate pins, qits-1258): the sibling is the repository the url
// ../<name>.git names; its newest release is its highest version tag.
func (s *Service) pins(ctx context.Context, r store.ReleaseRequest, sha string) ([]Pin, error) {
	gitmodules, err := s.Githost.File(ctx, r.RepoID, sha, ".gitmodules")
	if err != nil {
		return nil, githostErr(".gitmodules", err)
	}
	all, err := s.Githost.Changes(ctx, r.RepoID, sha, githost.EmptyTree)
	if err != nil {
		return nil, githostErr("the fold's gitlinks", err)
	}
	links := map[string]string{}
	for _, f := range all.Files {
		if f.NewMode != nil && *f.NewMode == "160000" && f.NewSha != nil {
			links[f.Path] = *f.NewSha
		}
	}
	repos, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if err != nil {
		return nil, githostErr("the project's repositories", err)
	}
	byName := map[string]string{}
	for _, row := range repos {
		if row.Name != nil && !row.Archived {
			byName[*row.Name] = row.ID
		}
	}
	var pins []Pin
	for _, m := range submodules(gitmodules) {
		name := strings.TrimSuffix(path.Base(m.url), ".git")
		id, ok := byName[name]
		if !ok || !safePath(m.path) || !strings.HasPrefix(m.url, "../") {
			continue
		}
		tags, err := s.Githost.TagList(ctx, id)
		if err != nil {
			return nil, githostErr("the tags of "+name, err)
		}
		names := make([]string, 0, len(tags))
		for _, t := range tags {
			names = append(names, t.Name)
		}
		newest := parity.Newest(names)
		for _, t := range tags {
			if t.Name == newest && shaRule.MatchString(t.CommitSha) && links[m.path] != t.CommitSha {
				pins = append(pins, Pin{Name: name, Path: m.path, From: links[m.path], To: t.CommitSha, Tag: newest})
			}
		}
	}
	sort.Slice(pins, func(i, j int) bool { return pins[i].Path < pins[j].Path })
	return pins, nil
}

// Rules are what a kind's publish step may commit for row a.
func (s *Service) Rules(ctx context.Context, r store.ReleaseRequest, a store.ReleaseAutomation) (Rules, error) {
	k, ok := KindOf(a.Kind)
	if !ok {
		return Rules{}, fmt.Errorf("%q is no automation kind", a.Kind)
	}
	f, err := s.factsOf(ctx, r, a.Sha)
	if err != nil {
		return Rules{}, err
	}
	log, err := s.Githost.Log(ctx, r.RepoID, a.Sha, r.MainBranch)
	if err != nil {
		return Rules{}, githostErr("the fold's commits", err)
	}
	var subjects []string
	for _, c := range log.Commits {
		subject, _, _ := strings.Cut(c.Message, "\n")
		subjects = append(subjects, subject)
	}
	rules := Rules{Kind: k.Name, Paths: f.paths(k), Bump: k.Bump, Item: ItemOf(subjects), Gitlinks: map[string]string{},
		AllBaselines: k.SeedsStore && f.unseeded}
	// Every file is written where the store may lack some: before the first
	// release, when someone asked for the run, and when it runs again.
	if k.SeedsStore && !f.unseeded && a.Trigger != triggerManual && a.Attempt <= 1 && hasBaselines(f.tree) {
		rules.ChangedOnly = true
		rules.Run = map[string]string{EnvChangedOnly: "true"}
	}
	if k.Name == "dependency-bump" {
		return s.bumpRules(ctx, r, a, f, rules.Item)
	}
	if k.Name == MemoryLimitKind {
		return memoryRules(rules, a.Changes)
	}
	if k.Name == "estate-pins" {
		rules.Paths = nil
		var pins []Pin
		if err := json.Unmarshal(a.Changes, &pins); err != nil {
			return Rules{}, fmt.Errorf("the estate pins of %s are unreadable: %v", a.ID, err)
		}
		var body []string
		for _, p := range pins {
			rules.Gitlinks[p.Path] = p.To
			body = append(body, fmt.Sprintf("- gitlink %s %s -> %s (%s)", p.Name, short(p.From), p.Tag, p.Path))
		}
		rules.Message = BumpSubject(rules.Item, len(pins)) + "\n\n" + strings.Join(body, "\n") + "\n"
	}
	return rules, nil
}
