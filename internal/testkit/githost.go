package testkit

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/projects"
)

// Githost is a fake githost on the wire: repository rows, branches, text
// files, the merge API and the reads of a commit against a base, as
// qits-githost-goservice answers them. It keeps a commit graph: a push adds
// a commit on the branch (a new branch starts from main), and a merge of
// several heads adds a merge commit whose parents are the heads.
type Githost struct {
	URL string

	mu        sync.Mutex
	repos     map[string]githost.Repository
	projects  map[string]string            // repo → its project's id
	branches  map[string]map[string]string // repo → branch → sha
	commits   map[string]map[string]commit // repo → sha → commit
	files     map[string]map[string]string // repo → path → content
	conflict  map[string]map[string]bool   // repo → branch that conflicts
	down      bool                         // every merge answers 503
	racing    int                          // the merges whose target a push moves first
	merges    []githost.Merge              // the merges asked, in order
	bearers   []string                     // the bearer of each call
	overrides map[string]override          // read → its fixed answer
	keptRefs  map[string]bool              // repo + a branch's kept ref
	deleted   []string                     // the branches deleted, repo/branch
	tags      map[string]map[string]string // repo → tag → commit
	committed map[string]map[string]string // commit → the files a commit API call wrote
	page      int                          // files a changes read answers; 0: every file
	contained bool                         // a merge leaves out a source another one contains
}

// commit is one commit of the fake's graph.
type commit struct {
	parents []string
	message string
	files   []string
	content map[string]string // path → what it holds; a path not in it always holds the same
}

// override is a fixed answer to one read.
type override struct {
	status int
	body   any
}

// The reads Answer can fix.
const (
	ReadLog           = "commits"
	ReadChanges       = "changes"
	ReadDiff          = "diff"
	ReadSubmodule     = "submodule"
	ReadSubmoduleDiff = "submodule/diff"
	ReadFile          = "file"
	ReadRepositories  = "repositories"
	ReadBranch        = "branch"
	ReadTree          = "tree"
	ReadTags          = "tags"
	ReadContains      = "contains"
	// The writes Answer can fix too.
	WriteDelete = "delete"
	WriteCommit = "commit"
	WriteTag    = "tag"
)

// NewGithost starts a fake githost for the test.
func NewGithost(t testing.TB) *Githost {
	t.Helper()
	g := &Githost{
		projects: map[string]string{},
		repos:    map[string]githost.Repository{}, branches: map[string]map[string]string{},
		commits: map[string]map[string]commit{}, files: map[string]map[string]string{},
		conflict: map[string]map[string]bool{}, overrides: map[string]override{},
		tags: map[string]map[string]string{}, committed: map[string]map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /githost/api/repository-records/{id}", g.repository)
	mux.HandleFunc("GET /githost/api/projects/{project}/repositories", g.project)
	mux.HandleFunc("GET /githost/api/repositories/{id}/file", g.file)
	mux.HandleFunc("GET /githost/api/repositories/{id}/branches/{name...}", g.branch)
	mux.HandleFunc("POST /githost/api/repositories/{id}/merges", g.merge)
	mux.HandleFunc("DELETE /githost/api/repositories/{id}/branches/{name...}", g.deleteBranch)
	mux.HandleFunc("POST /githost/api/repositories/{id}/commits", g.commit)
	mux.HandleFunc("POST /githost/api/repositories/{id}/tags", g.tag)
	mux.HandleFunc("GET /githost/api/repositories/{id}/tags", g.tagList)
	mux.HandleFunc("GET /githost/api/repositories/{id}/tree", g.tree)
	mux.HandleFunc("GET /githost/api/repositories/{id}/contains", g.contains)
	mux.HandleFunc("GET /githost/api/repositories/{id}/commits", g.log)
	mux.HandleFunc("GET /githost/api/repositories/{id}/commits/{sha}/changes", g.changes)
	mux.HandleFunc("GET /githost/api/repositories/{id}/commits/{sha}/diff", g.diff)
	mux.HandleFunc("GET /githost/api/repositories/{id}/commits/{sha}/submodule", g.submodule)
	mux.HandleFunc("GET /githost/api/repositories/{id}/commits/{sha}/submodule/diff", g.submoduleDiff)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.bearers = append(g.bearers, r.Header.Get("Authorization"))
		g.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.URL = srv.URL
	return g
}

// Repo is a repository row for AddRepository.
type Repo struct {
	ID, ProjectID, ProjectSlug, Name, ShortSlug, Archetype string
	Archived                                               bool
}

// AddRepository adds a repository with main at a first commit. An empty
// ShortSlug leaves the row without one. An empty ProjectSlug is that of the
// project's other repositories: the githost keeps one slug for a project.
func (g *Githost) AddRepository(r Repo) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, p := range g.projects {
		if r.ProjectSlug == "" && p == r.ProjectID {
			r.ProjectSlug = g.repos[id].ProjectSlug
		}
	}
	row := githost.Repository{ID: r.ID, ProjectSlug: r.ProjectSlug, Name: ptr(r.Name), MainBranch: ptr("main"), Archived: r.Archived}
	if r.ShortSlug != "" {
		row.ShortSlug = ptr(r.ShortSlug)
	}
	if r.Archetype != "" {
		row.Archetype = ptr(r.Archetype)
	}
	g.repos[r.ID], g.projects[r.ID] = row, r.ProjectID
	root := sha(r.ID, "main", "1")
	g.branches[r.ID] = map[string]string{"main": root}
	g.commits[r.ID] = map[string]commit{root: {parents: []string{}, message: "the first commit", files: []string{"README.md"}}}
	g.files[r.ID] = map[string]string{}
	g.conflict[r.ID] = map[string]bool{}
	delete(g.tags, r.ID)
}

// Projects are the projects of the repositories, as qits-projects lists them.
func (g *Githost) Projects(context.Context) ([]projects.Project, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out, seen := []projects.Project{}, map[string]bool{}
	for id, row := range g.repos {
		if p := g.projects[id]; row.ProjectSlug != "" && !seen[p] {
			seen[p] = true
			out = append(out, projects.Project{Slug: row.ProjectSlug, Name: row.ProjectSlug})
		}
	}
	return out, nil
}

// ProjectID is the id of the project with this slug, as qits-projects has it.
func (g *Githost) ProjectID(_ context.Context, slug string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, row := range g.repos {
		if row.ProjectSlug == slug {
			return g.projects[id], nil
		}
	}
	return "", projects.ErrNotFound
}

// SetArchived marks a repository archived or not.
func (g *Githost) SetArchived(repo string, archived bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if row, ok := g.repos[repo]; ok {
		row.Archived = archived
		g.repos[repo] = row
	}
}

// Rename gives a repository a new name.
func (g *Githost) Rename(repo, name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	row, ok := g.repos[repo]
	if !ok {
		panic("the fake githost has no repository " + repo)
	}
	row.Name = ptr(name)
	g.repos[repo] = row
}

// RemoveRepository drops a repository's row, as a delete from its project
// does: the row answers 404 from then on.
func (g *Githost) RemoveRepository(repo string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.repos, repo)
}

// Push adds a commit on a branch, making the branch off main when it is
// not there. The commit changes <branch>.txt.
func (g *Githost) Push(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.push(repo, branch)
}

// push is Push with the lock held.
func (g *Githost) push(repo, branch string) string {
	parent, ok := g.branches[repo][branch]
	if !ok {
		parent = g.branches[repo]["main"]
	}
	s := sha(repo, branch, parent, g.branches[repo][branch])
	g.commits[repo][s] = commit{parents: []string{parent}, message: "a commit on " + branch,
		files: []string{strings.ReplaceAll(branch, "/", "-") + ".txt"}}
	g.branches[repo][branch] = s
	return s
}

// PushFiles adds a commit on a branch that changes files, making the
// branch off main when it is not there.
func (g *Githost) PushFiles(repo, branch string, files ...string) string {
	s := g.Push(repo, branch)
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.commits[repo][s]
	c.files = files
	g.commits[repo][s] = c
	return s
}

// PushContent adds a commit on a branch that writes content to path, making
// the branch off main when it is not there: another content is another blob
// in the changes read.
func (g *Githost) PushContent(repo, branch, path, content string) string {
	s := g.PushFiles(repo, branch, path)
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.commits[repo][s]
	c.content = map[string]string{path: content}
	g.commits[repo][s] = c
	return s
}

// PushMessage adds a commit with message on a branch that changes files,
// making the branch off main when it is not there.
func (g *Githost) PushMessage(repo, branch, message string, files ...string) string {
	s := g.PushFiles(repo, branch, files...)
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.commits[repo][s]
	c.message = message
	g.commits[repo][s] = c
	return s
}

// PushAt is PushMessage on a branch that starts at the commit from, as an
// automation's own branch starts at the fold it ran on.
func (g *Githost) PushAt(repo, branch, from, message string, files ...string) string {
	g.mu.Lock()
	g.branches[repo][branch] = from
	g.mu.Unlock()
	return g.PushMessage(repo, branch, message, files...)
}

// Delete removes a branch.
func (g *Githost) Delete(repo, branch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.branches[repo], branch)
}

// GiveUp removes a branch and keeps its last commit, which it returns.
func (g *Githost) GiveUp(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	sha := g.branches[repo][branch]
	delete(g.branches[repo], branch)
	if g.keptRefs == nil {
		g.keptRefs = map[string]bool{}
	}
	g.keptRefs[repo+" refs/qits/given-up/"+branch+"/"+sha] = true
	return sha
}

// contains knows the kept refs only: each holds the commit its name ends on.
func (g *Githost) contains(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadContains) {
		return
	}
	commit, in := r.URL.Query().Get("commit"), r.URL.Query().Get("in")
	if !g.keptRefs[r.PathValue("id")+" "+in] || !strings.HasSuffix(in, "/"+commit) {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-commit", "detail": in})
		return
	}
	answer(w, http.StatusOK, map[string]any{"repoId": r.PathValue("id"), "commit": commit, "in": commit, "contains": true})
}

// Head is where a branch stands; "" when it is not there.
func (g *Githost) Head(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.branches[repo][branch]
}

// Forget drops a commit from the graph, as a githost that pruned it would.
func (g *Githost) Forget(repo, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.commits[repo], sha)
}

// Parents are a commit's parents.
func (g *Githost) Parents(repo, sha string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.commits[repo][sha].parents)
}

// SetFile puts a text file on main.
func (g *Githost) SetFile(repo, path, content string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[repo][path] = content
}

// SetFileAt puts a text file into commit sha, where the file read finds it
// before the one on main.
func (g *Githost) SetFileAt(repo, sha, path, content string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.rev(repo, sha) != sha {
		panic("no commit " + sha)
	}
	if g.committed[sha] == nil {
		g.committed[sha] = map[string]string{}
	}
	g.committed[sha][path] = content
}

// Conflict makes a branch conflict with the sources before it, or not.
func (g *Githost) Conflict(repo, branch string, on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.conflict[repo][branch] = on
}

// SkipContained makes a merge leave out a source another source contains,
// as the githost does: main folded with a branch that starts at its head is
// the branch's tip itself, and main is skipped. Off, every source is a parent.
func (g *Githost) SkipContained(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.contained = on
}

// Down makes every merge answer 503, or not.
func (g *Githost) Down(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = on
}

// Race makes the next n merges find their target moved: a push lands on
// it after the caller read it and before the merge is checked, as another
// writer's would.
func (g *Githost) Race(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.racing = n
}

// Answer fixes what every call of one read (ReadLog, ReadChanges, …)
// answers: status, and body as JSON. A status of 0 drops the fixed answer.
func (g *Githost) Answer(read string, status int, body any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if status == 0 {
		delete(g.overrides, read)
		return
	}
	g.overrides[read] = override{status, body}
}

// ChangesPage caps a changes read at n files a page, as the githost caps
// it at 2000; offset skips files, as qits-4002 does. 0 lifts the cap.
func (g *Githost) ChangesPage(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.page = n
}

// Merges are the merges asked so far.
func (g *Githost) Merges() []githost.Merge {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.merges)
}

// Deleted are the branches deleted so far, each repo/branch.
func (g *Githost) Deleted() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.deleted)
}

// Tag is the commit a tag points at; "" when there is none.
func (g *Githost) Tag(repo, name string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tags[repo][name]
}

// MoveTag points a tag at another commit, as someone else's tag of that
// name would.
func (g *Githost) MoveTag(repo, name, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tags[repo] == nil {
		g.tags[repo] = map[string]string{}
	}
	g.tags[repo][name] = sha
}

// Committed are the files a commit API call wrote in commit sha.
func (g *Githost) Committed(sha string) map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return maps.Clone(g.committed[sha])
}

// Bearers are the Authorization headers of the calls so far.
func (g *Githost) Bearers() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.bearers)
}

// fixed answers a read's fixed answer, if it has one. The lock is held.
func (g *Githost) fixed(w http.ResponseWriter, read string) bool {
	o, ok := g.overrides[read]
	if ok {
		answer(w, o.status, o.body)
	}
	return ok
}

func (g *Githost) repository(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	row, ok := g.repos[r.PathValue("id")]
	if !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "not-found", "detail": "no such repository"})
		return
	}
	answer(w, http.StatusOK, map[string]any{"repository": row})
}

func (g *Githost) project(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadRepositories) {
		return
	}
	p := r.PathValue("project")
	out := []githost.Repository{}
	for id, row := range g.repos {
		if g.projects[id] == p || row.ProjectSlug == p {
			out = append(out, row)
		}
	}
	answer(w, http.StatusOK, map[string]any{"repositories": out})
}

func (g *Githost) file(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadFile) {
		return
	}
	repo, path := r.PathValue("id"), r.URL.Query().Get("path")
	content, ok := g.files[repo][path]
	// A file a commit written through the fake wrote reads as written there.
	if written, at := g.committed[g.rev(repo, r.URL.Query().Get("rev"))][path]; at {
		content, ok = written, true
	}
	if !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "not-found"})
		return
	}
	answer(w, http.StatusOK, map[string]any{"path": r.URL.Query().Get("path"), "binary": false, "content": content})
}

func (g *Githost) branch(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadBranch) {
		return
	}
	repo, name := r.PathValue("id"), r.PathValue("name")
	s, ok := g.branches[repo][name]
	if !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "not-found"})
		return
	}
	c := g.commits[repo][s]
	answer(w, http.StatusOK, githost.Branch{Ref: "refs/heads/" + name, SHA: s, Parents: c.parents, Message: c.message})
}

func (g *Githost) merge(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	repo := r.PathValue("id")
	var m githost.Merge
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		answer(w, http.StatusBadRequest, map[string]string{"error": "bad-request"})
		return
	}
	g.merges = append(g.merges, m)
	if g.down {
		answer(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	if _, ok := g.repos[repo]; !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-repository"})
		return
	}
	target := strings.TrimPrefix(m.Target, "refs/heads/")
	if g.racing > 0 {
		g.racing--
		g.push(repo, target)
	}
	// The githost checks the expected target before a source or a conflict.
	if m.ExpectedTargetSha != "" {
		at, ok := g.branches[repo][target]
		if !ok {
			at = githost.NoSha
		}
		if at != m.ExpectedTargetSha {
			answer(w, http.StatusConflict, map[string]string{"error": "ref-moved", "detail": m.Target + " is at " + at + ", not " + m.ExpectedTargetSha})
			return
		}
	}
	var heads []string
	skipped := []string{}
	for _, src := range m.Sources {
		// A source is a branch ref, a tag ref, or a commit id, as the githost takes them.
		name := strings.TrimPrefix(src, "refs/heads/")
		s, ok := g.branches[repo][name]
		if !ok && strings.HasPrefix(src, "refs/tags/") {
			s, ok = g.tags[repo][strings.TrimPrefix(src, "refs/tags/")]
		}
		if _, held := g.commits[repo][src]; !ok && held {
			s, ok = src, true
		}
		if !ok {
			answer(w, http.StatusNotFound, map[string]string{"error": "no-such-source", "detail": src})
			return
		}
		if g.conflict[repo][name] {
			answer(w, http.StatusConflict, map[string]any{"error": "merge-conflict", "target": m.Target, "conflicts": []map[string]any{{
				"path": "README.md", "head": src, "headSha": s, "reason": "content", "kind": "content",
				"base": nil, "ours": nil, "theirs": nil, "declined": nil,
			}}})
			return
		}
		heads = append(heads, s)
	}
	if g.contained {
		heads, skipped = g.effective(repo, m.Sources, heads)
	}
	tip := heads[0]
	outcome := githost.FastForward
	parents := []string{}
	if len(heads) > 1 {
		tip, outcome, parents = sha(append([]string{repo}, heads...)...), githost.Merged, heads
		g.commits[repo][tip] = commit{parents: heads, message: m.Message, files: []string{}}
	}
	if g.branches[repo][target] == tip {
		outcome = githost.Unchanged
	}
	g.branches[repo][target] = tip
	answer(w, http.StatusOK, map[string]any{
		"target": m.Target, "sha": tip, "outcome": outcome, "parents": parents, "skipped": skipped,
		"resolved": []string{}, "resolvedVersions": []string{}, "resolvedGitlinks": []string{},
	})
}

// effective are the heads no other head contains, and the sources of the
// others. The lock is held.
func (g *Githost) effective(repo string, sources, heads []string) (kept, skipped []string) {
	skipped = []string{}
	for i, h := range heads {
		in := false
		for j, other := range heads {
			// Of two sources at one commit the first stays.
			if j != i && (h != other || j < i) && slices.Contains(g.rangeOf(repo, other, ""), h) {
				in = true
			}
		}
		if in {
			skipped = append(skipped, sources[i])
		} else {
			kept = append(kept, h)
		}
	}
	return kept, skipped
}

// rev resolves a commit or a branch of repo; "" when it is neither.
func (g *Githost) rev(repo, rev string) string {
	if _, ok := g.commits[repo][rev]; ok {
		return rev
	}
	if s, ok := g.branches[repo][rev]; ok {
		if _, held := g.commits[repo][s]; held {
			return s
		}
	}
	if s, ok := g.tags[repo][strings.TrimPrefix(rev, "refs/tags/")]; ok {
		return s
	}
	return ""
}

// rangeOf is base..tip, newest first in the order the walk meets them.
func (g *Githost) rangeOf(repo, tip, base string) []string {
	shipped := map[string]bool{}
	g.walk(repo, base, func(s string) bool { shipped[s] = true; return true })
	var out []string
	g.walk(repo, tip, func(s string) bool {
		if shipped[s] {
			return false
		}
		out = append(out, s)
		return true
	})
	return out
}

// walk visits from and its ancestors once each; visit says whether to go on
// past a commit.
func (g *Githost) walk(repo, from string, visit func(string) bool) {
	seen := map[string]bool{}
	queue := []string{from}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		c, ok := g.commits[repo][s]
		if seen[s] || !ok {
			continue
		}
		seen[s] = true
		if visit(s) {
			queue = append(queue, c.parents...)
		}
	}
}

// opened reads the repository, the commit and the base of a read of a
// commit; it answers 404 and returns false when one is not there.
func (g *Githost) opened(w http.ResponseWriter, r *http.Request, commitParam string) (repo, tip, base string, ok bool) {
	repo = r.PathValue("id")
	if _, held := g.repos[repo]; !held {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-repository"})
		return "", "", "", false
	}
	tip = g.rev(repo, commitParam)
	base = r.URL.Query().Get("parent")
	if base != githost.EmptyTree {
		base = g.rev(repo, base)
	}
	if tip == "" || base == "" {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-rev"})
		return "", "", "", false
	}
	return repo, tip, base, true
}

func (g *Githost) log(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadLog) {
		return
	}
	repo := r.PathValue("id")
	if _, held := g.repos[repo]; !held {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-repository"})
		return
	}
	tip := g.rev(repo, r.URL.Query().Get("branch"))
	rawParent := r.URL.Query().Get("parent")
	base := ""
	if rawParent != "" {
		if rawParent == githost.EmptyTree {
			base = githost.EmptyTree
		} else {
			base = g.rev(repo, rawParent)
		}
	}
	if tip == "" || (rawParent != "" && base == "") {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-rev"})
		return
	}
	out := []githost.Commit{}
	for _, s := range g.rangeOf(repo, tip, base) {
		c := g.commits[repo][s]
		out = append(out, githost.Commit{Hash: s, ShortHash: s[:7], Author: "qits test", Email: "test@qits.test",
			Date: "2026-01-01T00:00:00Z", Message: c.message, Files: c.files, Parents: c.parents})
	}
	answer(w, http.StatusOK, map[string]any{"branch": r.URL.Query().Get("branch"), "parent": rawParent,
		"commits": out, "truncated": false})
}

func (g *Githost) changes(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadChanges) {
		return
	}
	repo, tip, base, ok := g.opened(w, r, r.PathValue("sha"))
	if !ok {
		return
	}
	files := []githost.FileChange{}
	seen := map[string]bool{}
	for _, s := range g.rangeOf(repo, tip, base) {
		for _, f := range g.commits[repo][s].files {
			if !seen[f] {
				seen[f] = true
				blob := sha(f)
				if content, ok := g.commits[repo][s].content[f]; ok {
					blob = sha(f, content)
				}
				files = append(files, githost.FileChange{Path: f, ChangeType: "ADDED", NewMode: ptr("100644"), NewSha: ptr(blob)})
			}
		}
	}
	slices.SortFunc(files, func(a, b githost.FileChange) int { return strings.Compare(a.Path, b.Path) })
	total, truncated := len(files), false
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	files = files[min(offset, len(files)):]
	if g.page > 0 && len(files) > g.page {
		files, truncated = files[:g.page], true
	}
	answer(w, http.StatusOK, map[string]any{"commit": r.PathValue("sha"), "parent": r.URL.Query().Get("parent"),
		"files": files, "truncated": truncated, "total": total})
}

func (g *Githost) diff(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadDiff) {
		return
	}
	if _, _, _, ok := g.opened(w, r, r.PathValue("sha")); !ok {
		return
	}
	p := r.URL.Query().Get("path")
	answer(w, http.StatusOK, githost.FileDiff{Path: p, ChangeType: "ADDED", Diff: "diff --git a/" + p + " b/" + p + "\n"})
}

func (g *Githost) submodule(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadSubmodule) {
		return
	}
	if _, _, _, ok := g.opened(w, r, r.PathValue("sha")); !ok {
		return
	}
	answer(w, http.StatusOK, githost.Submodule{Path: r.URL.Query().Get("path"), Commits: []githost.Commit{},
		Files: []githost.FileChange{}, Detail: ptr("This release does not change this path")})
}

func (g *Githost) submoduleDiff(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadSubmoduleDiff) {
		return
	}
	if _, _, _, ok := g.opened(w, r, r.PathValue("sha")); !ok {
		return
	}
	answer(w, http.StatusOK, githost.FileDiff{Path: r.URL.Query().Get("file"), ChangeType: "MODIFIED"})
}

// Tokens is a token source with one fixed bearer.
type Tokens string

// Token answers the bearer.
func (t Tokens) Token(context.Context) (string, error) { return string(t), nil }

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func sha(parts ...string) string {
	h := sha1.Sum([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

func ptr[T any](v T) *T { return &v }

func (g *Githost) deleteBranch(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, WriteDelete) {
		return
	}
	repo, name := r.PathValue("id"), r.PathValue("name")
	if _, ok := g.branches[repo][name]; !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-branch", "detail": "refs/heads/" + name})
		return
	}
	delete(g.branches[repo], name)
	g.deleted = append(g.deleted, repo+"/"+name)
	w.WriteHeader(http.StatusNoContent)
}

func (g *Githost) commit(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, WriteCommit) {
		return
	}
	repo := r.PathValue("id")
	var body githost.CommitFiles
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		answer(w, http.StatusBadRequest, map[string]string{"error": "bad-request"})
		return
	}
	name := strings.TrimPrefix(body.Ref, "refs/heads/")
	head, ok := g.branches[repo][name]
	switch {
	case !ok && body.ExpectedOld == githost.NoSha && body.Parent != "":
		// 40 zeros create the ref on its parent, as the githost does.
	case !ok:
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-ref"})
		return
	case head != body.ExpectedOld:
		answer(w, http.StatusConflict, map[string]string{"error": "ref-moved"})
		return
	}
	var paths []string
	for p := range body.Files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	c := sha(repo, body.Parent, body.Message, strings.Join(paths, ","))
	g.commits[repo][c] = commit{parents: []string{body.Parent}, message: body.Message, files: paths}
	g.committed[c] = maps.Clone(body.Files)
	g.branches[repo][name] = c
	answer(w, http.StatusOK, map[string]string{"ref": body.Ref, "sha": c, "parent": body.Parent, "outcome": "committed"})
}

func (g *Githost) tag(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, WriteTag) {
		return
	}
	repo := r.PathValue("id")
	var body githost.NewTag
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		answer(w, http.StatusBadRequest, map[string]string{"error": "bad-request"})
		return
	}
	if at, ok := g.tags[repo][body.Name]; ok {
		answer(w, http.StatusConflict, map[string]string{"error": "tag-exists", "tag": "refs/tags/" + body.Name, "sha": at})
		return
	}
	if _, ok := g.commits[repo][body.SHA]; !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "no-such-commit"})
		return
	}
	if g.tags[repo] == nil {
		g.tags[repo] = map[string]string{}
	}
	g.tags[repo][body.Name] = body.SHA
	answer(w, http.StatusCreated, map[string]string{"tag": "refs/tags/" + body.Name, "sha": sha("tag", body.Name), "object": body.SHA})
}

func (g *Githost) tagList(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadTags) {
		return
	}
	tags := []map[string]string{}
	for name, c := range g.tags[r.PathValue("id")] {
		tags = append(tags, map[string]string{"name": name, "commitSha": c})
	}
	answer(w, http.StatusOK, map[string]any{"tags": tags})
}

// tree answers the repository's files, whatever the revision.
func (g *Githost) tree(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixed(w, ReadTree) {
		return
	}
	paths := []string{}
	for p := range g.files[r.PathValue("id")] {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	answer(w, http.StatusOK, map[string]any{"paths": paths})
}
