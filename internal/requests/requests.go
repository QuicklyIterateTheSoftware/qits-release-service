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
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/queue"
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
	// Rejected: the fold's build is red, an automation failed, or an
	// approver declined it (qits-3377). A push folds again; a decline is
	// also lifted by the same approver's approval.
	Rejected = "REJECTED"
	// Ready: the fold passed every gate and waits for its release, which
	// feature qits-3379 makes (the Java state READY). A push folds again.
	Ready = "READY"
	// Withdrawn is the end: nothing more happens.
	Withdrawn = "WITHDRAWN"
)

var (
	// OpenStates are the states a source may join, move or leave in. A
	// FAILED release is open: a new fold re-arms it (Java UNRELEASED).
	OpenStates = []string{Queued, Pending, Folded, Conflicted, SourceMissing, Rejected, Ready, Failed}
	// ListedOpenStates are the states a default listing treats as open:
	// OpenStates plus RELEASED, whose tag is cut and whose publish, deploy
	// and merge to main are still in flight (Java ReleaseRequestRepository.OPEN).
	ListedOpenStates = append(slices.Clone(OpenStates), Released)
	// FoldStates are the states a request folds in.
	FoldStates = []string{Pending, Folded, Conflicted, SourceMissing, Rejected, Ready, Failed}
	// VolumeStates are the states a request keeps its volume in: open, or
	// RELEASED, whose publish phase runs on it.
	VolumeStates = append(slices.Clone(OpenStates), Released)
	// GateStates are the states whose fold's gates are read: a fold landed.
	GateStates = []string{Folded, Rejected, Ready}
	// AllStates are every state, for the list filter.
	AllStates = []string{Queued, Pending, Folded, Conflicted, SourceMissing, Rejected, Ready, Failed, Released, Finalized, Obsolete, Withdrawn}
)

// RecentFinalizedLimit is how many recently finalized requests a default
// listing appends behind the open ones (Java ReleaseRequests.RECENT_RELEASED).
const RecentFinalizedLimit = 10

// ProjectEndedLimit is how many ended requests (FINALIZED, OBSOLETE,
// WITHDRAWN), the newest, a project-wide list answers without a limit
// (qits-5112); its open requests are never cut. A limit, or a repository,
// reads further.
const ProjectEndedLimit = 200

// Priorities, lowest first. A source that states none is MEDIUM.
var Priorities = queue.Priorities

// DefaultPriority is the priority of a source that states none.
const DefaultPriority = "MEDIUM"

// Rank is the request's priority as internal/nodehome's lease priority, higher
// first (qits-3950): the index in Priorities of the highest priority of
// its sources, LOWEST 0 to BLOCKING 5.
func Rank(sources []store.ReleaseRequestSource) int {
	return slices.Index(Priorities, priorityOfSources(sources))
}

// The fold's commit author.
var foldAuthor = githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}

// Githost is what this package asks the githost. *githost.Client is one.
type Githost interface {
	Repository(ctx context.Context, repoID string) (githost.Repository, error)
	ProjectRepositories(ctx context.Context, project string) ([]githost.Repository, error)
	File(ctx context.Context, repoID, rev, path string) (string, error)
	Branch(ctx context.Context, repoID, name string) (githost.Branch, error)
	Merge(ctx context.Context, repoID string, m githost.Merge) (githost.MergeResult, error)
	Log(ctx context.Context, repoID, tip, base string) (githost.Log, error)
	Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error)
	// ChangesFrom is Changes from its offset-th file on (qits-4002).
	ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (githost.Changes, error)
	Diff(ctx context.Context, repoID, commit, base, path string) (githost.FileDiff, error)
	// DiffFrom is Diff of a file that was oldPath in base (qits-3639).
	DiffFrom(ctx context.Context, repoID, commit, base, path, oldPath string) (githost.FileDiff, error)
	Submodule(ctx context.Context, repoID, commit, base, path string) (githost.Submodule, error)
	SubmoduleDiff(ctx context.Context, repoID, commit, base, path, file string) (githost.FileDiff, error)
	// KeepsGivenUp tells whether commit is kept as the last one of the branch,
	// which was given up.
	KeepsGivenUp(ctx context.Context, repoID, branch, commit string) (bool, error)
	// DeleteBranch deletes an ended request's refs.
	DeleteBranch(ctx context.Context, repoID, name, projectID, repoName string) error
}

// Service runs the release requests.
type Service struct {
	DB *db.Pool
	// Queue reads where steps and requests stand in the order the platform
	// runs them (qits-3953); one on DB that names no target when nil.
	Queue         *queue.Reader
	queueOnce     sync.Once
	fallbackQueue *queue.Reader
	Githost       Githost
	// ImagePublished, when set, is told of each image that a release published.
	ImagePublished func(ctx context.Context, name, version string)
	Events         *events.Publisher
	Log            *slog.Logger
	// Lifetime is the process's lifetime; once it ends, a cancelled pass is
	// the shutdown and is logged at INFO. Nil: never shutting down.
	Lifetime context.Context
	// OnChange, when set, is called after each commit of a request's rows
	// (internal/feed); it must not wait.
	OnChange func()
	// GoModulePrefix is what the Go modules a bump moves start with.
	GoModulePrefix string
	// Domain is QITS_DOMAIN, used for links in release notes and metadata
	// (qits-6230); falls back to RegistryChangelogPublisher.Domain when empty.
	Domain string
	// Tickets reads work-item titles for release notes (qits-6230); falls back
	// to RegistryChangelogPublisher.Tickets or Work when nil.
	Tickets TicketReader
	// ReportExporters overrides the default dynamic report exporter registry
	// used to generate docs/release-notes/<version>/* report files (qits-6230).
	ReportExporters []ReportExporter
	// The seams of the gates (qits-3377); each is a stand-in when nil:
	// NoAutomations, UnknownDownstream and HoldAtReady.
	Automations Automations
	Downstream  Downstream
	Releaser    Releaser
	// KickAutomations asks the automations service to pass now: a newer
	// bump ask owed a fold's bump a run (qits-3933). nil waits for its tick.
	KickAutomations func()
	// Work files the ticket of a review thread nobody could be told about
	// (qits-3639); nil files none.
	Work Work
	// Projects finds a project by its name (names.go); nil finds only the ones
	// that have a request, by id and slug.
	Projects Projects
	// ApprovalCarry decides whether a REQUEST approval of an earlier fold
	// still holds at the current one (qits-4032, carry.go); nil carries
	// every one.
	ApprovalCarry ApprovalCarryPolicy

	// opened, when set, runs once Open committed and folded the request it
	// placed the branch on: a test's automations pass in between.
	opened func(ctx context.Context, requestID string)

	// The release (qits-3379). Releases is the githost's release writes;
	// nil plans no release. Publish runs a tagged release's publish phase;
	// PublishOwed when nil. ChangelogPublisher generates and publishes
	// per-release Markdown release notes after artifacts pass and before
	// SoftwareRelease fires (qits-6109); nil skips changelog publishing.
	Releases           ReleaseGithost
	Publish            PublishPhase
	ChangelogPublisher ChangelogPublisher
	// Clock is the moment a release's version is stamped from; the time now
	// when nil. The golden masters set it, since a version is no instant they
	// could freeze.
	Clock func() time.Time
	// Committer makes the release commit in the request's store (the
	// pipeline runner, qits-3545); nil: the githost writes it.
	Committer ReleaseCommitter
	// Deployments reads qits-deployments' deployment requests for a
	// released version on single-request reads (Java DeploymentRequests);
	// nil falls back to the stored deploy verdict only.
	Deployments DeploymentRequests
	// Deployer asks qits-deployments to deploy a released version again,
	// after its missing artifacts were published again (qits-5285).
	Deployer Deployer

	// The stall thresholds (qits-4035, stall.go): how long a request may
	// stand in PENDING or FOLDED, in READY and in RELEASED before
	// StallPass announces it. Zero turns that check off.
	StallPending, StallReady, StallReleased time.Duration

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
	// Error is the code of a refusal the Java services raise as a
	// CodedRefusalException, answered as {"message", "error"}.
	ErrorCode string
}

func (p *Problem) Error() string { return p.Message }

// Answer is p as the API answers it, beside its status.
func (p *Problem) Answer() apigen.APIError {
	return apigen.APIError{Message: p.Message, Code: p.Code, Error: p.ErrorCode}
}

// The codes of a 404 that says the thing asked for is not there. Callers end what they hold for it
// on them, so a 404 for any other reason must not carry one (qits-4385).
const (
	NoSuchReleaseRequest = "NO_SUCH_RELEASE_REQUEST"
	NoSuchStepRun        = "NO_SUCH_STEP_RUN"
)

// Missing is the 404 whose code names what is not there.
func Missing(code, format string, args ...any) *Problem {
	return &Problem{Status: http.StatusNotFound, Code: code, Message: fmt.Sprintf(format, args...)}
}

func refuse(status int, format string, args ...any) *Problem {
	return &Problem{Status: status, Message: fmt.Sprintf(format, args...)}
}

// ErrGithost wraps a githost read that failed: a 503 at the API.
var ErrGithost = errors.New("the githost could not be read")

// Caller is who calls, as its bearer says.
type Caller struct {
	// Principal is the caller's name: preferred_username, else sub.
	Principal string
	// Subject is the token's sub.
	Subject string
	// AgentID is the id of the agent that calls: the token's claim agent_id,
	// else agent, whichever is a UUID; "" for anyone else (qits-5274). It is
	// for display and links only: no rule reads it.
	AgentID string
	// TwoAgents: the token's claims agent_id and agent are both there and
	// differ. Without a project claim such a token is no agent's (qits-5427).
	TwoAgents bool
	// Roles are the token's groups.
	Roles []string
	// Project is an agent token's project claim.
	Project string
	// NoProject: the token was read and has no project claim (absent, null or
	// blank). False for a claim that is no string, whose Project is "" too.
	NoProject bool
	// GitRefs are the refs an agent token may push.
	GitRefs []string
	// ContextKind is a commissioned token's context_kind (workspace,
	// desk-delivery, …); "" for a person's.
	ContextKind string
	// CredentialType is the idp's credential_type ("cli" for a person's
	// sign-in from the CLI).
	CredentialType string
	// PlatformProject is the id of the project PlatformProject, read for a
	// desk's request only; "" when it could not be read.
	PlatformProject string
}

// CallerFrom reads the caller off the checked claims of the request.
func CallerFrom(ctx context.Context) Caller {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return Caller{}
	}
	out := Caller{Principal: c.Subject, Subject: c.Subject, Roles: c.Groups}
	out.PlatformProject, _ = ctx.Value(platformKey{}).(string)
	parts := strings.Split(c.Raw, ".")
	if len(parts) != 3 {
		return out
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return out
	}
	var claims struct {
		Username       string   `json:"preferred_username"`
		AgentID        any      `json:"agent_id"`
		Agent          any      `json:"agent"`
		Project        string   `json:"project"`
		GitRefs        []string `json:"git_refs"`
		ContextKind    string   `json:"context_kind"`
		CredentialType string   `json:"credential_type"`
	}
	if json.Unmarshal(raw, &claims) == nil {
		if claims.Username != "" {
			out.Principal = claims.Username
		}
		for _, claim := range []any{claims.AgentID, claims.Agent} {
			if id, ok := claim.(string); ok && agentID.MatchString(id) {
				out.AgentID = strings.ToLower(id)
				break
			}
		}
		out.TwoAgents = twoAgents(claims.AgentID, claims.Agent)
		// A project claim that is no string fails the Unmarshal.
		out.NoProject = strings.TrimSpace(claims.Project) == ""
		out.Project, out.GitRefs = claims.Project, claims.GitRefs
		out.ContextKind, out.CredentialType = claims.ContextKind, claims.CredentialType
	}
	return out
}

// twoAgents says whether both claims name an agent, and not the same one.
// UUIDs are compared without case; null and a blank string name none.
func twoAgents(a, b any) bool {
	none := func(v any) bool {
		s, text := v.(string)
		return v == nil || text && strings.TrimSpace(s) == ""
	}
	if none(a) || none(b) {
		return false
	}
	x, xText := a.(string)
	y, yText := b.(string)
	return !xText || !yText || !strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(y))
}

// SystemCaller is this service acting on its own, as principal, with
// qits:system: a caller no agent or desk rule binds.
func SystemCaller(principal string) Caller {
	return Caller{Principal: principal, Subject: principal, Roles: []string{roleSystem}}
}

func (c Caller) principal() *string {
	if c.Principal == "" {
		return nil
	}
	p := c.Principal
	return &p
}

// agentID is AgentID, nil for none.
func (c Caller) agentID() *string {
	if c.AgentID == "" {
		return nil
	}
	id := c.AgentID
	return &id
}

// who is the one who did a thing, as it is stored: the name and, for an
// agent, its id (qits-5274).
type who struct{ name, agentID *string }

func (c Caller) who() who { return who{c.principal(), c.agentID()} }

// learnAgent gives the rows of the request that name by without an agent id
// its id: they were written before ids were stored.
func learnAgent(ctx context.Context, q *store.Queries, requestID string, by who) error {
	if by.agentID == nil || by.name == nil {
		return nil
	}
	return q.LearnAgentID(ctx, store.LearnAgentIDParams{RequestID: requestID, Principal: *by.name, AgentID: *by.agentID})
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
	q := store.Open(tx)
	if err := q.EnsureCounter(ctx, repoID); err != nil {
		return err
	}
	if _, err := q.LockRepository(ctx, repoID); err != nil {
		return err
	}
	if err := fn(q); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if s.OnChange != nil {
		s.OnChange()
	}
	return nil
}

// act is tx for a write of c on r.
func (s *Service) act(ctx context.Context, r store.ReleaseRequest, c Caller, fn func(q *store.Queries) error) error {
	return s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		if err := learnAgent(ctx, q, r.ID, c.who()); err != nil {
			return err
		}
		return fn(q)
	})
}

func (s *Service) queries() *store.Queries { return store.Open(s.DB) }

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
		return r, Missing(NoSuchReleaseRequest, "No release request %s in repository %s.", ref, repoID)
	}
	return r, err
}

func open(state string) bool { return slices.Contains(OpenStates, state) }

func foldable(state string) bool { return slices.Contains(FoldStates, state) }

// taggedFailed reports whether r is a request whose tag was cut (version != nil)
// and whose publish or deploy phase subsequently failed (state == FAILED).
func taggedFailed(r store.ReleaseRequest) bool {
	return r.State == Failed && r.Version != nil
}

// isOpen reports whether r may still gather sources, fold, or take review
// threads: an OpenStates request whose tag has not been cut yet.
func isOpen(r store.ReleaseRequest) bool {
	return open(r.State) && r.Version == nil
}

// isFoldable reports whether r may still fold: a FoldStates request whose tag
// has not been cut yet.
func isFoldable(r store.ReleaseRequest) bool {
	return foldable(r.State) && r.Version == nil
}

func ptr[T any](v T) *T { return &v }

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// stampedAt is the moment a version made now is stamped from (Clock).
func (s *Service) stampedAt() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return now()
}
