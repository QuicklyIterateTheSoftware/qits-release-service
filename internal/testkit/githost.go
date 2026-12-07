package testkit

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// Githost is a fake githost on the wire: repository rows, branches, text
// files and the merge API, as qits-githost-goservice answers them. Its
// merge folds by name: the fold of some heads is a sha made from them.
type Githost struct {
	URL string

	mu       sync.Mutex
	repos    map[string]githost.Repository
	branches map[string]map[string]string         // repo → branch → sha
	files    map[string]map[string]string         // repo → path → content
	conflict map[string]map[string]bool           // repo → branch that conflicts
	down     bool                                 // every merge answers 503
	merges   []githost.Merge                      // the merges asked, in order
	bearers  []string                             // the bearer of each call
	fold     map[string]map[string]githost.Branch // repo → fold branch → its commit
}

// NewGithost starts a fake githost for the test.
func NewGithost(t testing.TB) *Githost {
	t.Helper()
	g := &Githost{
		repos: map[string]githost.Repository{}, branches: map[string]map[string]string{},
		files: map[string]map[string]string{}, conflict: map[string]map[string]bool{},
		fold: map[string]map[string]githost.Branch{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /githost/api/repository-records/{id}", g.repository)
	mux.HandleFunc("GET /githost/api/projects/{project}/repositories", g.project)
	mux.HandleFunc("GET /githost/api/repositories/{id}/file", g.file)
	mux.HandleFunc("GET /githost/api/repositories/{id}/branches/{name...}", g.branch)
	mux.HandleFunc("POST /githost/api/repositories/{id}/merges", g.merge)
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
}

// AddRepository adds a repository with main at a first commit. An empty
// ShortSlug leaves the row without one.
func (g *Githost) AddRepository(r Repo) {
	g.mu.Lock()
	defer g.mu.Unlock()
	row := githost.Repository{ID: r.ID, ProjectID: r.ProjectID, ProjectSlug: r.ProjectSlug, Name: ptr(r.Name), MainBranch: ptr("main")}
	if r.ShortSlug != "" {
		row.ShortSlug = ptr(r.ShortSlug)
	}
	if r.Archetype != "" {
		row.Archetype = ptr(r.Archetype)
	}
	g.repos[r.ID] = row
	g.branches[r.ID] = map[string]string{"main": sha(r.ID, "main", "1")}
	g.files[r.ID] = map[string]string{}
	g.conflict[r.ID] = map[string]bool{}
	g.fold[r.ID] = map[string]githost.Branch{}
}

// Push moves a branch to a new commit, making it when it is not there.
func (g *Githost) Push(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := sha(repo, branch, g.branches[repo][branch])
	g.branches[repo][branch] = s
	return s
}

// Delete removes a branch.
func (g *Githost) Delete(repo, branch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.branches[repo], branch)
}

// Head is where a branch stands; "" when it is not there.
func (g *Githost) Head(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.branches[repo][branch]
}

// SetFile puts a text file on main.
func (g *Githost) SetFile(repo, path, content string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[repo][path] = content
}

// Conflict makes a branch conflict with the sources before it, or not.
func (g *Githost) Conflict(repo, branch string, on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.conflict[repo][branch] = on
}

// Down makes every merge answer 503, or not.
func (g *Githost) Down(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = on
}

// Merges are the merges asked so far.
func (g *Githost) Merges() []githost.Merge {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.merges)
}

// Bearers are the Authorization headers of the calls so far.
func (g *Githost) Bearers() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.bearers)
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
	p := r.PathValue("project")
	out := []githost.Repository{}
	for _, row := range g.repos {
		if row.ProjectID == p || row.ProjectSlug == p {
			out = append(out, row)
		}
	}
	answer(w, http.StatusOK, map[string]any{"repositories": out})
}

func (g *Githost) file(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	content, ok := g.files[r.PathValue("id")][r.URL.Query().Get("path")]
	if !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "not-found"})
		return
	}
	answer(w, http.StatusOK, map[string]any{"path": r.URL.Query().Get("path"), "binary": false, "content": content})
}

func (g *Githost) branch(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	repo, name := r.PathValue("id"), r.PathValue("name")
	if b, ok := g.fold[repo][name]; ok && g.branches[repo][name] == b.SHA {
		answer(w, http.StatusOK, b)
		return
	}
	s, ok := g.branches[repo][name]
	if !ok {
		answer(w, http.StatusNotFound, map[string]string{"error": "not-found"})
		return
	}
	answer(w, http.StatusOK, githost.Branch{Ref: "refs/heads/" + name, SHA: s, Parents: []string{}, Message: "a commit on " + name})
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
	var heads []string
	for _, src := range m.Sources {
		name := strings.TrimPrefix(src, "refs/heads/")
		s, ok := g.branches[repo][name]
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
	target := strings.TrimPrefix(m.Target, "refs/heads/")
	tip := heads[0]
	outcome := githost.FastForward
	parents := []string{}
	if len(heads) > 1 {
		tip, outcome, parents = sha(append([]string{repo}, heads...)...), githost.Merged, heads
	}
	if g.branches[repo][target] == tip {
		outcome = githost.Unchanged
	}
	g.branches[repo][target] = tip
	if len(heads) > 1 {
		g.fold[repo][target] = githost.Branch{Ref: m.Target, SHA: tip, Parents: parents, Message: m.Message}
	}
	answer(w, http.StatusOK, map[string]any{
		"target": m.Target, "sha": tip, "outcome": outcome, "parents": parents, "skipped": []string{},
		"resolved": []string{}, "resolvedVersions": []string{}, "resolvedGitlinks": []string{},
	})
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
