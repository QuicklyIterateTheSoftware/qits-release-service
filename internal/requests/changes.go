package requests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The reads of a request's fold: its commits, its changed files, one
// file's diff, and a submodule it moves. They answer what the Java
// ReleaseRequests answers (mergedCommits, foldChanges, foldFileDiff,
// foldSubmoduleChanges, foldSubmoduleFileDiff), with its names and its
// sentences. An empty answer is never an error: nothing folded yet, or a
// fold the githost no longer holds, is a sentence in detail on a 200.

// The sentences of the empty answers, as Java words them.
const (
	notFolded = "Nothing has been folded yet"
	foldGone  = "The fold is no longer in the repository's history"
)

// Commits is what the request's fold holds: the Java
// ReleaseRequestCommitsDto's names.
type Commits struct {
	MergedSha   *string      `json:"mergedSha"`
	Commits     []Commit     `json:"commits"`
	Detail      *string      `json:"detail"`
	FoldParents []FoldParent `json:"foldParents"`
	Sources     []FoldSource `json:"sources"`
}

// Commit is one commit, newest first in a list.
type Commit struct {
	Hash      string   `json:"hash"`
	ShortHash string   `json:"shortHash"`
	Author    *string  `json:"author"`
	Email     *string  `json:"email"`
	Date      *string  `json:"date"`
	Message   string   `json:"message"`
	Files     []string `json:"files"`
	Parents   []string `json:"parents"`
	// Fold marks the request's own fold commit.
	Fold bool `json:"fold"`
}

// FoldParent is one parent of the fold commit and the source it stands
// for: role SOURCE names the source, UNMATCHED names none.
type FoldParent struct {
	SHA    string  `json:"sha"`
	Role   string  `json:"role"`
	Source *string `json:"source"`
	Ref    *string `json:"ref"`
}

// FoldSource is one source of the fold and its commit in it.
type FoldSource struct {
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Ref    string  `json:"ref"`
	TipSha *string `json:"tipSha"`
}

// Changes is the files the fold changed: the Java ReleaseRequestChangesDto,
// and the githost's total.
type Changes struct {
	MergedSha *string      `json:"mergedSha"`
	Base      *string      `json:"base"`
	BaseTag   *string      `json:"baseTag"`
	Files     []FileChange `json:"files"`
	Truncated bool         `json:"truncated"`
	// Total counts every changed file, also past the cap.
	Total  int     `json:"total"`
	Detail *string `json:"detail"`
}

// FileChange is one changed path: the Java CommitFileChangeDto. Submodule
// labels a gitlink.
type FileChange struct {
	githost.FileChange
	Submodule *SubmoduleRef `json:"submodule"`
}

// SubmoduleRef is what a gitlink names: the Java SubmoduleRefDto. Detail
// says why it cannot be expanded; nil when it can.
type SubmoduleRef struct {
	RepositoryID *string `json:"repositoryId"`
	Name         *string `json:"name"`
	OldSha       *string `json:"oldSha"`
	NewSha       *string `json:"newSha"`
	Detail       *string `json:"detail"`
}

// FileDiff is one file's patch: the Java CommitFileDiffDto, and the
// githost's truncated (a patch over 1 MiB answers no text).
type FileDiff struct {
	Path       string `json:"path"`
	ChangeType string `json:"changeType"`
	Diff       string `json:"diff"`
	Truncated  bool   `json:"truncated"`
}

// SubmoduleChanges is one gitlink the fold moves, expanded: the Java
// SubmoduleChangesDto.
type SubmoduleChanges struct {
	Path         string       `json:"path"`
	RepositoryID *string      `json:"repositoryId"`
	Name         *string      `json:"name"`
	OldSha       *string      `json:"oldSha"`
	NewSha       *string      `json:"newSha"`
	Commits      []Commit     `json:"commits"`
	Files        []FileChange `json:"files"`
	Truncated    bool         `json:"truncated"`
	Detail       *string      `json:"detail"`
}

// Base is the commit a fold is read against.
type Base struct {
	// SHA is a commit.
	SHA string
	// Tag is the release SHA stands for; nil while the service has no
	// releases.
	Tag *string
}

// baseOf is the base of a fold: what its commits and changes are read
// against. Java reads a fold against its merge base with the newest
// earlier release, or the empty tree when there is none. This service has
// no releases yet (feature qits-3379), so the base is main as the fold took
// it: main's commit on the fold. Where the fold names none for main
// (another source contains it), it is main's head now. qits-3379 changes
// this one function to read the newest earlier release.
func (s *Service) baseOf(ctx context.Context, r store.ReleaseRequest, heads []head) (Base, error) {
	for _, h := range heads {
		if h.Branch == r.MainBranch && h.SHA != nil {
			return Base{SHA: *h.SHA}, nil
		}
	}
	b, err := s.Githost.Branch(ctx, r.RepoID, r.MainBranch)
	if errors.Is(err, githost.ErrNotFound) {
		return Base{}, githost.ErrNoSuchRev
	}
	return Base{SHA: b.SHA}, err
}

// fold is a request and the fold it reads.
type fold struct {
	r     store.ReleaseRequest
	heads []head
}

// folded reports whether the request holds a fold.
func (f fold) folded() bool { return f.r.MergedSha != nil }

func (f fold) sha() string { return *f.r.MergedSha }

// foldOf reads the request and the heads of its fold.
func (s *Service) foldOf(ctx context.Context, repoID, ref string) (fold, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil || r.MergedSha == nil {
		return fold{r: r}, err
	}
	landed, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: r.ID, Sha: r.MergedSha})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fold{}, err
	}
	var heads []head
	_ = json.Unmarshal(landed.Heads, &heads)
	return fold{r: r, heads: heads}, nil
}

// failed maps a githost read that failed: a missing repository is 404, a
// read the githost refuses 400, anything else 503.
func failed(r store.ReleaseRequest, err error) error {
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return refuse(http.StatusNotFound, "The githost has no repository %s.", r.RepoID)
	case errors.Is(err, githost.ErrRefused):
		return refuse(http.StatusBadRequest, "The githost refused the read: %s", err)
	}
	return errors.Join(ErrGithost, err)
}

// CommitsOf reads the commits the request's fold brings: base..fold,
// newest first, the fold commit leading and marked. sources are the fold's
// sources with the commit each brought, and foldParents name the fold
// commit's parents after them, so a reader can tell which source brought
// each commit.
func (s *Service) CommitsOf(ctx context.Context, repoID, ref string) (Commits, error) {
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return Commits{}, err
	}
	out := Commits{MergedSha: f.r.MergedSha, Commits: []Commit{}, FoldParents: []FoldParent{}, Sources: []FoldSource{}}
	if !f.folded() {
		out.Detail = ptr(notFolded)
		return out, nil
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	var log githost.Log
	if err == nil {
		log, err = s.Githost.Log(ctx, f.r.RepoID, f.sha(), base.SHA)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		out.Detail = ptr(foldGone)
		return out, nil
	case err != nil:
		return Commits{}, failed(f.r, err)
	case len(log.Commits) == 0:
		out.Detail = ptr("The fold brought nothing in: every source was already contained in what it was folded onto")
		return out, nil
	case log.Truncated:
		n := strconv.Itoa(len(log.Commits))
		out.Detail = ptr("The fold brings more than " + n + " commits; the newest " + n + " are listed")
	}
	tips := map[string]bool{}
	for _, h := range f.heads {
		out.Sources = append(out.Sources, FoldSource{Name: h.Branch, Kind: "BRANCH", Ref: "refs/heads/" + h.Branch, TipSha: h.SHA})
		if h.SHA != nil {
			tips[*h.SHA] = true
		}
	}
	for _, c := range log.Commits {
		merge := c.Hash == f.sha() && len(c.Parents) > 1 && !tips[c.Hash]
		out.Commits = append(out.Commits, commitOf(c, merge))
		if !merge {
			continue
		}
		for _, p := range c.Parents {
			out.FoldParents = append(out.FoldParents, parentOf(p, f.heads))
		}
	}
	return out, nil
}

// parentOf names a fold commit's parent after the first source on it.
func parentOf(sha string, heads []head) FoldParent {
	for _, h := range heads {
		if h.SHA != nil && *h.SHA == sha {
			return FoldParent{SHA: sha, Role: "SOURCE", Source: ptr(h.Branch), Ref: ptr("refs/heads/" + h.Branch)}
		}
	}
	return FoldParent{SHA: sha, Role: "UNMATCHED"}
}

func commitOf(c githost.Commit, fold bool) Commit {
	return Commit{
		Hash: c.Hash, ShortHash: c.ShortHash, Author: ptr(c.Author), Email: ptr(c.Email), Date: ptr(c.Date),
		Message: c.Message, Files: nonNil(c.Files), Parents: nonNil(c.Parents), Fold: fold,
	}
}

// ChangesOf reads the files the request's fold changed against its base.
// A gitlink is labelled with the repository the fold's .gitmodules names
// and its two pins.
func (s *Service) ChangesOf(ctx context.Context, repoID, ref string) (Changes, error) {
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{MergedSha: f.r.MergedSha, Files: []FileChange{}}
	if !f.folded() {
		out.Detail = ptr(notFolded)
		return out, nil
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	var res githost.Changes
	if err == nil {
		res, err = s.Githost.Changes(ctx, f.r.RepoID, f.sha(), base.SHA)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		out.Detail = ptr(foldGone)
		return out, nil
	case err != nil:
		return Changes{}, failed(f.r, err)
	}
	out.Base, out.BaseTag, out.Truncated, out.Total = &base.SHA, base.Tag, res.Truncated, res.Total
	if out.Files, err = s.label(ctx, f, res.Files); err != nil {
		return Changes{}, err
	}
	switch {
	case len(out.Files) == 0:
		out.Detail = ptr("The fold changed nothing over what it was folded onto")
	case res.Truncated:
		out.Detail = ptr("This release touches " + strconv.Itoa(res.Total) + " files; the first " + strconv.Itoa(len(out.Files)) + " are listed")
	}
	return out, nil
}

// label labels each gitlink of files, as Java's labelGitlinks: the fold's
// .gitmodules is read once, and only when a gitlink is there.
func (s *Service) label(ctx context.Context, f fold, files []githost.FileChange) ([]FileChange, error) {
	out := make([]FileChange, 0, len(files))
	var manifest map[string]gitmodule
	var repos map[string]string
	for _, file := range files {
		fc := FileChange{FileChange: file}
		out = append(out, fc)
		if !file.Gitlink() {
			continue
		}
		if manifest == nil {
			var err error
			if manifest, repos, err = s.manifestOf(ctx, f); err != nil {
				return nil, err
			}
		}
		ref := &SubmoduleRef{OldSha: file.OldSha, NewSha: file.NewSha}
		entry, declared := manifest[file.Path]
		name := entry.name()
		switch {
		case !declared:
			ref.Detail = ptr("The fold does not declare this path as a submodule")
		case name == "":
			ref.Detail = ptr("The fold's manifest gives this submodule no name to resolve")
		default:
			ref.Name = &name
			if id, ok := repos[name]; ok {
				ref.RepositoryID = &id
				ref.Detail = expandability(file)
			} else {
				ref.Detail = ptr("This submodule is not a repository of this project")
			}
		}
		out[len(out)-1].Submodule = ref
	}
	return out, nil
}

// manifestOf reads the fold's .gitmodules by path, and the project's
// repositories by name. A .gitmodules that is not there, or cannot be read,
// declares nothing, as in Java.
func (s *Service) manifestOf(ctx context.Context, f fold) (map[string]gitmodule, map[string]string, error) {
	content, err := s.Githost.File(ctx, f.r.RepoID, f.sha(), ".gitmodules")
	if err != nil && !errors.Is(err, githost.ErrNotFound) {
		s.log().Warn("the fold's .gitmodules could not be read", "request", f.r.QualifiedID, "error", err)
	}
	rows, err := s.Githost.ProjectRepositories(ctx, f.r.ProjectID)
	if err != nil {
		return nil, nil, failed(f.r, err)
	}
	repos := map[string]string{}
	for _, row := range rows {
		if row.Name != nil {
			repos[*row.Name] = row.ID
		}
	}
	return parseGitmodules(content), repos, nil
}

// expandability is nil when a gitlink moves from one pin to another, else
// why it cannot be expanded: it is added or removed. f is a gitlink.
func expandability(f githost.FileChange) *string {
	oldLink := f.OldMode != nil && *f.OldMode == "160000"
	newLink := f.NewMode != nil && *f.NewMode == "160000"
	switch {
	case oldLink && newLink:
		return nil
	case newLink:
		return ptr("Added by this release")
	}
	return ptr("Removed by this release")
}

// gitmodule is one section of a .gitmodules.
type gitmodule struct{ path, url string }

// name is the url's last segment without .git, else the path's last
// segment: Java's submoduleName.
func (g gitmodule) name() string {
	if tail := strings.TrimSuffix(lastSegment(g.url), ".git"); strings.TrimSpace(tail) != "" {
		return strings.TrimSpace(tail)
	}
	return lastSegment(g.path)
}

func lastSegment(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndexByte(s, '/')+1:])
}

// parseGitmodules maps each path a .gitmodules declares to its section;
// the first section that claims a path wins.
func parseGitmodules(content string) map[string]gitmodule {
	out := map[string]gitmodule{}
	var sections []*gitmodule
	var at *gitmodule
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "[submodule"):
			at = &gitmodule{}
			sections = append(sections, at)
		case strings.HasPrefix(line, "["):
			at = nil
		case at != nil:
			key, value, _ := strings.Cut(line, "=")
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "path":
				at.path = strings.TrimSpace(value)
			case "url":
				at.url = strings.TrimSpace(value)
			}
		}
	}
	for _, sec := range sections {
		if _, taken := out[sec.path]; sec.path != "" && !taken {
			out[sec.path] = *sec
		}
	}
	return out
}

// DiffOf reads the patch of path in the request's fold against its base.
// Nothing folded, or a fold the githost no longer holds, is an empty patch.
func (s *Service) DiffOf(ctx context.Context, repoID, ref, path string) (FileDiff, error) {
	if strings.TrimSpace(path) == "" {
		return FileDiff{}, refuse(http.StatusBadRequest, "path is required.")
	}
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return FileDiff{}, err
	}
	empty := FileDiff{Path: path, ChangeType: "MODIFIED"}
	if !f.folded() {
		return empty, nil
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	var d githost.FileDiff
	if err == nil {
		d, err = s.Githost.Diff(ctx, f.r.RepoID, f.sha(), base.SHA, path)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		return empty, nil
	case err != nil:
		return FileDiff{}, failed(f.r, err)
	}
	return FileDiff(d), nil
}

// SubmoduleOf reads the gitlink at path that the request's fold moves,
// expanded into the submodule's commits and files. The githost follows the
// chain from the path to the submodule; where it stops, detail says why.
func (s *Service) SubmoduleOf(ctx context.Context, repoID, ref, path string) (SubmoduleChanges, error) {
	if err := submodulePath(path); err != nil {
		return SubmoduleChanges{}, err
	}
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return SubmoduleChanges{}, err
	}
	stopped := func(detail string) (SubmoduleChanges, error) {
		return SubmoduleChanges{Path: path, Commits: []Commit{}, Files: []FileChange{}, Detail: &detail}, nil
	}
	if !f.folded() {
		return stopped(notFolded)
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	var sub githost.Submodule
	if err == nil {
		sub, err = s.Githost.Submodule(ctx, f.r.RepoID, f.sha(), base.SHA, path)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		return stopped(foldGone)
	case err != nil:
		return SubmoduleChanges{}, failed(f.r, err)
	}
	out := SubmoduleChanges{
		Path: sub.Path, RepositoryID: sub.RepositoryID, Name: sub.Name, OldSha: sub.OldSha, NewSha: sub.NewSha,
		Commits: make([]Commit, 0, len(sub.Commits)), Files: make([]FileChange, 0, len(sub.Files)),
		Truncated: sub.Truncated, Detail: sub.Detail,
	}
	for _, c := range sub.Commits {
		out.Commits = append(out.Commits, commitOf(c, false))
	}
	for _, file := range sub.Files {
		out.Files = append(out.Files, FileChange{FileChange: file})
	}
	return out, nil
}

// SubmoduleDiffOf reads the patch of file inside the submodule at path,
// between the two pins the fold moves it between. A chain that stops is an
// empty patch.
func (s *Service) SubmoduleDiffOf(ctx context.Context, repoID, ref, path, file string) (FileDiff, error) {
	if err := submodulePath(path); err != nil {
		return FileDiff{}, err
	}
	if strings.TrimSpace(file) == "" {
		return FileDiff{}, refuse(http.StatusBadRequest, "file is required.")
	}
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return FileDiff{}, err
	}
	empty := FileDiff{Path: file, ChangeType: "MODIFIED"}
	if !f.folded() {
		return empty, nil
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	var d githost.FileDiff
	if err == nil {
		d, err = s.Githost.SubmoduleDiff(ctx, f.r.RepoID, f.sha(), base.SHA, path, file)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		return empty, nil
	case err != nil:
		return FileDiff{}, failed(f.r, err)
	}
	return FileDiff(d), nil
}

// submodulePath refuses a path that addresses nothing, as Java does: blank,
// or one that would read as a flag.
func submodulePath(path string) error {
	if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "-") {
		return refuse(http.StatusBadRequest, "Invalid submodule path: %s", path)
	}
	return nil
}
