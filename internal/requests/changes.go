package requests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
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
	// noReleaseBefore is this service's own: an old request whose fold's
	// main was not kept, and no release to read it against.
	noReleaseBefore = "No release came before this one, and main's commit was not kept: its own commits cannot be told apart"
)

// Commits is what the request's fold holds: the Java
// ReleaseRequestCommitsDto's names.
type Commits = apigen.ReleaseRequestCommitsDto

// Commit is one commit, newest first in a list.
type Commit = apigen.CommitDto

// FoldParent is one parent of the fold commit and the source it stands
// for: role SOURCE names the source, UNMATCHED names none.
type FoldParent = apigen.FoldParentDto

// FoldSource is one source of the fold and its commit in it.
type FoldSource = apigen.FoldSourceDto

// Changes is the files the fold changed: the Java ReleaseRequestChangesDto,
// and the githost's total.
type Changes = apigen.ReleaseRequestChangesDto

// FileChange is one changed path: the Java CommitFileChangeDto. Submodule
// labels a gitlink.
type FileChange = apigen.CommitFileChangeDto

// SubmoduleRef is what a gitlink names: the Java SubmoduleRefDto. Detail
// says why it cannot be expanded; nil when it can.
type SubmoduleRef = apigen.SubmoduleRefDto

// FileDiff is one file's patch: the Java CommitFileDiffDto, and the
// githost's truncated (a patch over 1 MiB answers no text).
type FileDiff = apigen.CommitFileDiffDto

// SubmoduleChanges is one gitlink the fold moves, expanded: the Java
// SubmoduleChangesDto.
type SubmoduleChanges = apigen.SubmoduleChangesDto

// Base is the commit a fold is read against.
type Base struct {
	// SHA is a commit, or githost.EmptyTree.
	SHA string
	// Tag is the version of the release whose commit SHA is; nil when it is
	// no release's. Only namedBase reads it.
	Tag *string
}

// baseOf is the base of a fold: what its commits and changes are read
// against. It is main as the fold took it: main's commit on the fold. Where
// the fold names none for main (another source contains it), an open request
// is read against main's head now, and one that ended against main as the
// fold found it (baseAtEnd): main now may hold the fold itself (qits-5176).
func (s *Service) baseOf(ctx context.Context, r store.ReleaseRequest, heads []head) (Base, error) {
	for _, h := range heads {
		if h.Branch == r.MainBranch && h.SHA != nil {
			return Base{SHA: *h.SHA}, nil
		}
	}
	if slices.Contains(EndedStates, r.State) {
		return s.baseAtEnd(ctx, r)
	}
	b, err := s.Githost.Branch(ctx, r.RepoID, r.MainBranch)
	if errors.Is(err, githost.ErrNotFound) {
		return Base{}, githost.ErrNoSuchRev
	}
	return Base{SHA: b.SHA}, err
}

// namedBase is baseOf with the release it is the commit of.
func (s *Service) namedBase(ctx context.Context, r store.ReleaseRequest, heads []head) (Base, error) {
	b, err := s.baseOf(ctx, r, heads)
	if err != nil {
		return b, err
	}
	return s.name(ctx, r, b)
}

// name names b by the release of r's repository it is the commit of.
func (s *Service) name(ctx context.Context, r store.ReleaseRequest, b Base) (Base, error) {
	version, err := s.queries().ReleaseAt(ctx, store.ReleaseAtParams{RepoID: r.RepoID, Sha: b.SHA})
	if errors.Is(err, pgx.ErrNoRows) {
		return b, nil
	}
	b.Tag = &version
	return b, err
}

// releaseSubject starts the message of a release's own commit.
const releaseSubject = "release("

// baseAtEnd is the base of an ended request's fold that names no commit for
// main. The request's main source keeps the head the fold found there
// (SetSourceHead), and a release is only cut while main still stands on it
// (bound). A request without one, a legacy row (V0049) or one from before
// qits-3381, is read as Java read it, against the release before it: the
// newest fold main took before the request ended, or the release commit on
// it. A release that already holds this fold is passed over when it went
// out while the request was open: it shipped the same sources. Otherwise
// the fold added nothing, and is its own base. With no release before, the
// base is the empty tree.
func (s *Service) baseAtEnd(ctx context.Context, r store.ReleaseRequest) (Base, error) {
	q := s.queries()
	main, err := q.GetSource(ctx, store.GetSourceParams{RequestID: r.ID, Branch: r.MainBranch})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Base{}, err
	}
	if main.HeadSha != nil {
		return Base{SHA: *main.HeadSha}, nil
	}
	earlier, err := q.ListFoldsMergedBefore(ctx, r.ID)
	if err != nil {
		return Base{}, err
	}
	for _, e := range earlier {
		log, err := s.Githost.Log(ctx, r.RepoID, *r.MergedSha, e.MergedSha)
		if err != nil {
			return Base{}, err
		}
		if len(log.Commits) == 0 {
			if e.WhileOpen && r.State != Finalized {
				continue
			}
			return Base{SHA: *r.MergedSha}, nil
		}
		return Base{SHA: releaseOn(log, e.MergedSha)}, nil
	}
	return Base{SHA: githost.EmptyTree}, nil
}

// releaseOn is the commit of a release that log, released..tip, starts from:
// the release commit on the fold released, or that fold where the release
// wrote none. Where tip does not descend from released, it is where tip
// left the history they share, so a tree read against it shows tip's
// changes alone.
func releaseOn(log githost.Log, released string) string {
	descends := log.Truncated
	for _, c := range log.Commits {
		if !slices.Contains(c.Parents, released) {
			continue
		}
		if len(c.Parents) == 1 && strings.HasPrefix(c.Message, releaseSubject) {
			return c.Hash
		}
		descends = true
	}
	if at, ok := leftAt(log); ok && !descends {
		return at
	}
	return released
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
	if errors.Is(err, pgx.ErrNoRows) {
		// A legacy request (V0049) has no fold rows: its sources, by name.
		heads, err := s.sourceHeads(ctx, r)
		return fold{r: r, heads: heads}, err
	}
	if err != nil {
		return fold{}, err
	}
	var heads []head
	_ = json.Unmarshal(landed.Heads, &heads)
	return fold{r: r, heads: heads}, nil
}

// sourceHeads are the request's sources with the commit each last brought,
// where one is known; main first.
func (s *Service) sourceHeads(ctx context.Context, r store.ReleaseRequest) ([]head, error) {
	sources, err := s.queries().ListSources(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	heads := make([]head, 0, len(sources))
	for _, b := range branchesOf(sources, r.MainBranch) {
		for _, src := range sources {
			if src.Branch == b {
				heads = append(heads, head{Branch: b, SHA: src.HeadSha})
			}
		}
	}
	return heads, nil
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
	out := Commits{MergedSha: f.r.MergedSha, Commits: []Commit{}, FoldParents: []FoldParent{}, Sources: []FoldSource{}, Detail: nil}
	if !f.folded() {
		out.Detail = ptr(notFolded)
		return out, nil
	}
	base, err := s.baseOf(ctx, f.r, f.heads)
	if err == nil && base.SHA == githost.EmptyTree {
		// The githost lists commits against a commit only.
		out.Sources = sourcesOf(f.heads)
		out.Detail = ptr(noReleaseBefore)
		return out, nil
	}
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
	out.Sources = sourcesOf(f.heads)
	tips := map[string]bool{}
	for _, h := range f.heads {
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

// sourcesOf are the fold's sources as the API names them.
func sourcesOf(heads []head) []FoldSource {
	out := make([]FoldSource, 0, len(heads))
	for _, h := range heads {
		out = append(out, FoldSource{Name: h.Branch, Kind: "BRANCH", Ref: "refs/heads/" + h.Branch, TipSha: h.SHA})
	}
	return out
}

// parentOf names a fold commit's parent after the first source on it.
func parentOf(sha string, heads []head) FoldParent {
	for _, h := range heads {
		if h.SHA != nil && *h.SHA == sha {
			return FoldParent{Sha: sha, Role: "SOURCE", Source: ptr(h.Branch), Ref: ptr("refs/heads/" + h.Branch)}
		}
	}
	return FoldParent{Sha: sha, Role: "UNMATCHED", Source: nil, Ref: nil}
}

func commitOf(c githost.Commit, fold bool) Commit {
	return Commit{
		Hash: c.Hash, ShortHash: c.ShortHash, Author: ptr(c.Author), Email: ptr(c.Email), Date: ptr(c.Date),
		Message: c.Message, Files: nonNil(c.Files), Parents: nonNil(c.Parents), Fold: fold,
	}
}

// ChangesOf reads the files the request's fold changed against its base,
// from the offset-th on, one page of the githost's. A gitlink is labelled
// with the repository the fold's .gitmodules names and its two pins.
func (s *Service) ChangesOf(ctx context.Context, repoID, ref string, offset int) (Changes, error) {
	if offset < 0 {
		return Changes{}, refuse(http.StatusBadRequest, "offset is 0 or more.")
	}
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{MergedSha: f.r.MergedSha, Files: []FileChange{}, Base: nil, BaseTag: nil, Truncated: false, Total: 0, Detail: nil}
	if !f.folded() {
		out.Detail = ptr(notFolded)
		return out, nil
	}
	base, err := s.namedBase(ctx, f.r, f.heads)
	var res githost.Changes
	switch {
	case err != nil:
	case offset == 0:
		res, err = s.Githost.Changes(ctx, f.r.RepoID, f.sha(), base.SHA)
	default:
		res, err = s.Githost.ChangesFrom(ctx, f.r.RepoID, f.sha(), base.SHA, offset)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		out.Detail = ptr(foldGone)
		return out, nil
	case err != nil:
		return Changes{}, failed(f.r, err)
	}
	out.Base, out.BaseTag, out.Truncated, out.Total = &base.SHA, base.Tag, res.Truncated, int32(res.Total)
	if out.Files, err = s.label(ctx, f, res.Files); err != nil {
		return Changes{}, err
	}
	switch {
	case len(out.Files) == 0 && offset > 0:
		out.Detail = ptr("This release touches " + strconv.Itoa(res.Total) + " files; none is listed from " + strconv.Itoa(offset) + " on")
	case len(out.Files) == 0:
		out.Detail = ptr("The fold changed nothing over what it was folded onto")
	case offset > 0:
		out.Detail = ptr("This release touches " + strconv.Itoa(res.Total) + " files; " + strconv.Itoa(offset+1) + " to " + strconv.Itoa(offset+len(out.Files)) + " are listed")
	case res.Truncated:
		out.Detail = ptr("This release touches " + strconv.Itoa(res.Total) + " files; the first " + strconv.Itoa(len(out.Files)) + " are listed")
	}
	return out, nil
}

// label labels each gitlink of files, as Java's labelGitlinks: the fold's
// .gitmodules is read once, and only when a gitlink is there.
func (s *Service) label(ctx context.Context, f fold, files []githost.FileChange) ([]FileChange, error) {
	out := make([]FileChange, 0, len(files))
	var manifest map[string]githost.Gitmodule
	var repos map[string]bool
	for _, file := range files {
		fc := changeOf(file)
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
		ref := &SubmoduleRef{OldSha: file.OldSha, NewSha: file.NewSha, Name: nil, Detail: nil}
		entry, declared := manifest[file.Path]
		name := entry.Name()
		switch {
		case !declared:
			ref.Detail = ptr("The fold does not declare this path as a submodule")
		case name == "":
			ref.Detail = ptr("The fold's manifest gives this submodule no name to resolve")
		default:
			ref.Name = &name
			if repos[name] {
				ref.Detail = expandability(file)
			} else {
				ref.Detail = ptr("This submodule is not a repository of this project")
			}
		}
		out[len(out)-1].Submodule = ref
	}
	return out, nil
}

func changeOf(f githost.FileChange) FileChange {
	return FileChange{Path: f.Path, OldPath: f.OldPath, ChangeType: f.ChangeType, OldMode: f.OldMode, NewMode: f.NewMode,
		OldSha: f.OldSha, NewSha: f.NewSha, Submodule: nil}
}

// manifestOf reads the fold's .gitmodules by path, and the names of the
// project's repositories. A .gitmodules that is not there, or cannot be read,
// declares nothing, as in Java.
func (s *Service) manifestOf(ctx context.Context, f fold) (map[string]githost.Gitmodule, map[string]bool, error) {
	content, err := s.Githost.File(ctx, f.r.RepoID, f.sha(), ".gitmodules")
	if err != nil && !errors.Is(err, githost.ErrNotFound) {
		s.log().Warn("the fold's .gitmodules could not be read", "request", f.r.QualifiedID, "error", err)
	}
	rows, err := s.Githost.ProjectRepositories(ctx, f.r.ProjectID)
	if err != nil {
		return nil, nil, failed(f.r, err)
	}
	repos := map[string]bool{}
	for _, row := range rows {
		if row.Name != nil {
			repos[*row.Name] = true
		}
	}
	return githost.ParseGitmodules(content), repos, nil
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
	empty := FileDiff{Path: path, ChangeType: "MODIFIED", Diff: "", Truncated: false}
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
		return SubmoduleChanges{Path: path, Commits: []Commit{}, Files: []FileChange{}, Detail: &detail, RepositoryName: nil, Name: nil, OldSha: nil, NewSha: nil, Truncated: false}, nil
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
		Path: sub.Path, RepositoryName: sub.RepositoryName, Name: sub.Name, OldSha: sub.OldSha, NewSha: sub.NewSha,
		Commits: make([]Commit, 0, len(sub.Commits)), Files: make([]FileChange, 0, len(sub.Files)),
		Truncated: sub.Truncated, Detail: sub.Detail,
	}
	for _, c := range sub.Commits {
		out.Commits = append(out.Commits, commitOf(c, false))
	}
	for _, file := range sub.Files {
		out.Files = append(out.Files, changeOf(file))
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
	empty := FileDiff{Path: file, ChangeType: "MODIFIED", Diff: "", Truncated: false}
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
