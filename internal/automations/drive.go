package automations

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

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
	switch a.State {
	case Waiting:
		rows, err := s.q().ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: a.Sha})
		if err != nil {
			return err
		}
		for _, o := range rows {
			if k, ok := KindOf(o.Kind); ok && k.Stage == StageSource && o.State != Fresh && o.State != NotApplicable {
				return nil
			}
		}
		return s.update(ctx, a, Requested, "the source automations are fresh; owed a run at this fold", nil, nil, nil)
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
	changes := a.Changes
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
	if k, _ := KindOf(a.Kind); k.Script == "" && a.Kind != "estate-pins" {
		return s.update(ctx, a, Failed, "qits-release does not run "+a.Kind+" yet; qits-maintenance's Java automation still does", nil, nil, nil)
	}
	gen, err := s.Runner.RunAutomation(ctx, r.ID, a.Kind, a.Sha)
	if err != nil {
		return err
	}
	a.Changes = changes
	return s.update(ctx, a, Running, "its steps run", &gen, nil, nil)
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
	case o.Failure != nil:
		failure, _ := json.Marshal(o.Failure)
		why := o.Failure.Step + " failed"
		if o.Failure.Reason == "MEMORY" {
			why += ": the kernel killed it for its memory"
		}
		return s.update(ctx, a, Failed, why, a.Generation, nil, failure)
	case o.Summary == nil:
		return s.update(ctx, a, Failed, "its publish step left no summary of what it made", a.Generation, nil, nil)
	case o.Summary.Commit == nil:
		return s.update(ctx, a, Fresh, fmt.Sprintf("unchanged at fold %s: the %s regeneration changed nothing under the commit paths", short(a.Sha), a.Kind), a.Generation, nil, nil)
	}
	a.Paths = o.Summary.Paths
	if err := s.update(ctx, a, Committed, "committed "+short(*o.Summary.Commit)+"; the next fold takes it in", a.Generation, o.Summary.Commit, nil); err != nil {
		return err
	}
	return s.Folder.OweFold(ctx, r.ID)
}

func (s *Service) update(ctx context.Context, a store.ReleaseAutomation, state, detail string, gen *int64, result *string, failure []byte) error {
	paths := a.Paths
	if paths == nil {
		paths = []string{}
	}
	_, err := s.q().UpdateAutomation(ctx, store.UpdateAutomationParams{ID: a.ID, State: state, Detail: &detail, Generation: gen,
		ResultSha: result, Paths: paths, Failure: failure, Changes: a.Changes, UpdatedAt: s.now()})
	return err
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
	rules := Rules{Kind: k.Name, Paths: f.paths(k), Bump: k.Bump, Item: ItemOf(subjects), Gitlinks: map[string]string{}}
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
