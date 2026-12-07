// Package requests is the release request: open one for a branch, join,
// move and withdraw sources, and fold them in the githost.
//
// A request is <short slug>-rr-<n>, numbered from 1 per repository. Its
// sources are main and the branches put on it. The githost folds them onto
// rel/<qualified id>/fold, rebuilt from the sources on every fold. Every
// write on a repository's requests first locks that repository's counter
// row, so two writes on one repository never interleave.
package requests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The states of a request. Later features add theirs (built, approved,
// released); the open states are the ones a source may still change in.
const (
	// Queued waits behind a frozen request and folds nothing.
	Queued = "QUEUED"
	// Pending is open, and no fold has landed since its sources changed.
	Pending = "PENDING"
	// Folded holds the fold's sha.
	Folded = "FOLDED"
	// Conflicted: the fold conflicted; the request names the source.
	Conflicted = "CONFLICTED"
	// SourceMissing: a source is not in the githost.
	SourceMissing = "SOURCE_MISSING"
	// Withdrawn is the end: nothing more happens.
	Withdrawn = "WITHDRAWN"
)

var (
	// OpenStates are the states a source may join, move or leave in.
	OpenStates = []string{Queued, Pending, Folded, Conflicted, SourceMissing}
	// FoldStates are the states a request folds in.
	FoldStates = []string{Pending, Folded, Conflicted, SourceMissing}
	// AllStates are every state, for the list filter.
	AllStates = []string{Queued, Pending, Folded, Conflicted, SourceMissing, Withdrawn}
)

// Priorities, lowest first. A source that states none is MEDIUM.
var Priorities = []string{"LOWEST", "LOW", "MEDIUM", "HIGH", "HIGHER", "BLOCKING"}

// DefaultPriority is the priority of a source that states none.
const DefaultPriority = "MEDIUM"

// The fold's commit author.
var foldAuthor = githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}

// Githost is what this package asks the githost. *githost.Client is one.
type Githost interface {
	Repository(ctx context.Context, repoID string) (githost.Repository, error)
	ProjectRepositories(ctx context.Context, project string) ([]githost.Repository, error)
	File(ctx context.Context, repoID, rev, path string) (string, error)
	Branch(ctx context.Context, repoID, name string) (githost.Branch, error)
	Merge(ctx context.Context, repoID string, m githost.Merge) (githost.MergeResult, error)
}

// Service runs the release requests.
type Service struct {
	DB      *db.Pool
	Githost Githost
	Events  *events.Publisher
	Log     *slog.Logger

	// folding serialises the folds of one request in this process.
	folding sync.Map
	kick    chan struct{}
	once    sync.Once
}

// Problem is a refusal with its HTTP status, a sentence and, where the
// refusal has a name, a code.
type Problem struct {
	Status  int
	Code    string
	Message string
}

func (p *Problem) Error() string { return p.Message }

func refuse(status int, format string, args ...any) *Problem {
	return &Problem{Status: status, Message: fmt.Sprintf(format, args...)}
}

// ErrGithost wraps a githost read that failed: a 503 at the API.
var ErrGithost = errors.New("the githost could not be read")

// Caller is who calls, as its bearer says.
type Caller struct {
	// Principal is the caller's name: preferred_username, else sub.
	Principal string
	Roles     []string
	// Project is an agent token's project claim.
	Project string
	// GitRefs are the refs an agent token may push.
	GitRefs []string
}

// CallerFrom reads the caller off the checked claims of the request.
func CallerFrom(ctx context.Context) Caller {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return Caller{}
	}
	out := Caller{Principal: c.Subject, Roles: c.Groups}
	parts := strings.Split(c.Raw, ".")
	if len(parts) != 3 {
		return out
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return out
	}
	var claims struct {
		Username string   `json:"preferred_username"`
		Project  string   `json:"project"`
		GitRefs  []string `json:"git_refs"`
	}
	if json.Unmarshal(raw, &claims) == nil {
		if claims.Username != "" {
			out.Principal = claims.Username
		}
		out.Project, out.GitRefs = claims.Project, claims.GitRefs
	}
	return out
}

// The roles the bindings read.
const (
	roleAdmin      = "qits:admin"
	roleAdminAgent = "qits:admin-agent"
	roleSystem     = "qits:system"
	roleDeskAdmin  = "qits:desk-admin"
	roleDesk       = "qits:desk"
	roleAgent      = "qits:agent"
)

func (c Caller) has(role string) bool { return slices.Contains(c.Roles, role) }

// boundAgent: an agent with no wider role works only on its own project and
// its own branches, as in the Java flow.
func (c Caller) boundAgent() bool {
	return c.has(roleAgent) && !c.has(roleAdmin) && !c.has(roleAdminAgent) && !c.has(roleSystem)
}

// desk: the delivery desk never opens or joins a request.
func (c Caller) desk() bool { return c.has(roleDesk) && !c.has(roleAdmin) && !c.has(roleSystem) }

// coversBranch: an exact refs/heads/<branch>, or a pattern whose only star
// is last and matches at least one character.
func (c Caller) coversBranch(branch string) bool {
	if strings.TrimSpace(branch) == "" {
		return false
	}
	ref := "refs/heads/" + branch
	for _, g := range c.GitRefs {
		if g == ref {
			return true
		}
		if strings.Count(g, "*") == 1 && strings.HasSuffix(g, "*") {
			prefix := strings.TrimSuffix(g, "*")
			if strings.HasPrefix(ref, prefix) && len(ref) > len(prefix) {
				return true
			}
		}
	}
	return false
}

func (c Caller) requireProject(projectID string) error {
	if c.boundAgent() && c.Project != projectID {
		return refuse(http.StatusForbidden, "An agent may act only in its own project.")
	}
	return nil
}

func (c Caller) requireBranch(branch string) error {
	if c.boundAgent() && !c.coversBranch(branch) {
		return refuse(http.StatusForbidden, "An agent may ask to release only a branch in its git_refs; %s is not.", branch)
	}
	return nil
}

func (c Caller) refuseDesk(what string) error {
	if c.desk() {
		return refuse(http.StatusForbidden, "The delivery desk does not %s; the work's own agent does.", what)
	}
	return nil
}

func (c Caller) principal() *string {
	if c.Principal == "" {
		return nil
	}
	p := c.Principal
	return &p
}

// branchName is the branch a body names, without refs/heads/. It refuses a
// blank name, one git would refuse, and the release flows' own branches.
func branchName(raw string) (string, error) {
	b := strings.TrimPrefix(strings.TrimSpace(raw), "refs/heads/")
	if b == "" {
		return "", refuse(http.StatusBadRequest, "branch is required.")
	}
	if !validBranch(b) {
		return "", refuse(http.StatusBadRequest, "%q is not a valid branch name.", raw)
	}
	if strings.HasPrefix(b, "rel/") || strings.HasPrefix(b, "release/") {
		return "", refuse(http.StatusBadRequest, "%s is a release flow's own branch; it is never a source.", b)
	}
	return b, nil
}

var badBranch = regexp.MustCompile(`[\x00-\x20~^:?*\[\\\x7f]|\.\.|@\{|//|/\.|\.lock(/|$)`)

func validBranch(b string) bool {
	return len(b) <= 255 && !badBranch.MatchString(b) && !strings.HasPrefix(b, "/") &&
		!strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".") && !strings.HasPrefix(b, "-") && b != "@"
}

// priorityOf reads a stated priority; "" is none.
func priorityOf(raw string) (string, error) {
	p := strings.ToUpper(strings.TrimSpace(raw))
	if p == "" {
		return "", nil
	}
	if !slices.Contains(Priorities, p) {
		return "", refuse(http.StatusBadRequest, "priority must be one of %s, not %q.", strings.Join(Priorities, ", "), raw)
	}
	return p, nil
}

// workItem is a work-item id in a branch name: qits-1660 in ticket/qits-1660.
var workItem = regexp.MustCompile(`(^|/)[a-z][a-z0-9]*-[0-9]+($|[-/])`)

// counts says whether a branch counts toward the feature freeze: it names a
// work item, and is neither main nor an automation's branch.
func counts(branch, main string) bool {
	if branch == main || strings.HasPrefix(branch, "maintenance/") {
		return false
	}
	return workItem.MatchString(branch)
}

// tx runs fn in one transaction, after locking repoID's counter row.
func (s *Service) tx(ctx context.Context, repoID string, fn func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.New(tx)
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

func (s *Service) queries() *store.Queries { return store.New(s.DB) }

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// outbox collects the events of one write, published after its commit.
type outbox []func(ctx context.Context)

func (o *outbox) add(f func(ctx context.Context)) { *o = append(*o, f) }

func (o outbox) send(ctx context.Context) {
	for _, f := range o {
		f(ctx)
	}
}

// resolve finds a request of repoID by its id or qualified id.
func resolve(ctx context.Context, q *store.Queries, repoID, ref string) (store.ReleaseRequest, error) {
	r, err := q.GetRequest(ctx, ref)
	if err == nil && r.RepoID == repoID {
		return r, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	r, err = q.GetRequestByQualifiedID(ctx, store.GetRequestByQualifiedIDParams{RepoID: repoID, QualifiedID: ref})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, refuse(http.StatusNotFound, "No release request %s in repository %s.", ref, repoID)
	}
	return r, err
}

func open(state string) bool { return slices.Contains(OpenStates, state) }

func foldable(state string) bool { return slices.Contains(FoldStates, state) }

func ptr[T any](v T) *T { return &v }

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
