// Package events is the one place this service publishes events.
//
// A payload names a thing by its readable id beside its technical one
// (qits-4876): projectSlug, repoName, releaseRequestQualifiedId, targetName.
// Such a field is left out when the service does not know it, never sent
// empty, and an event of before qits-4876 may lack it: a reader lives with
// its absence. A slug and a qualified id never change; repoName and
// targetName are the names the service held when the event was written. In
// SCMRelease, SoftwareRelease and ApprovalRequirementChanged projectId is
// itself the project's slug (its id where the slug is not known), so they
// carry no projectSlug.
//
// A technical id that nobody reads any more is dropped (qits-4928): the
// request's in ReleaseRequestStateChanged, ReleaseRequestStalled,
// ApprovalRequirementChanged, SCMRelease, BranchDeliveryChanged and
// ReleaseRequestThreadCommented, the repository's in
// ReleaseRequestStateChanged, SCMRelease, SoftwareRelease (whose repoId
// stays), BranchDeliveryChanged and ReleaseRequestThreadCommented. The last
// two always name their repository, by its id where the name is not known.
// The other three leave the name out then, and must: their consumers store it
// as a real name. Only a request from before the githost named every
// repository can lack one.
//
// ReleaseRequestStateChanged, ReleaseRequestStalled, BranchDeliveryChanged
// and ReleaseRequestThreadCommented name their project by projectSlug alone,
// and by projectId only where the slug is not known (IDWithoutSlug): each
// names it exactly one way. ReleaseRequestChanged, ReleaseRequestSourceMoved,
// ReleaseRequestStepChanged and ReleaseRequestThreadResolved still send both:
// qits-workspaces accepts a wait that names their projectId, and such a wait
// would never fire without it.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/shutdown"
)

// The event names, the Java flow's, so its consumers read them unchanged.
const (
	NameChanged      = "ReleaseRequestChanged"
	NameStateChanged = "ReleaseRequestStateChanged"
	NameSourceMoved  = "ReleaseRequestSourceMoved"

	// The standing checkout's events (qits-3376) are new; the Java flow has
	// none like them.
	NameStepChanged = "ReleaseRequestStepChanged"

	// NamePhaseEnded is new (qits-5566): the build or the publish phase of one
	// move of a worktree ended.
	NamePhaseEnded = "ReleaseRequestPhaseEnded"

	// NameAutomationChanged is new (qits-3378): one automation kind ended at
	// one fold. qits-maintenance publishes nothing like it;
	// its ReleaseRequestAutomation is a trigger for qits-ci, not a state.
	NameAutomationChanged = "ReleaseRequestAutomationChanged"

	// NameApprovalRequirementChanged is the Java event of an approval
	// requirement's state on one fold (qits-3377).
	NameApprovalRequirementChanged = "ApprovalRequirementChanged"

	// NameRelease is a release's tag (feature qits-3379): the Java flow's
	// SCMRelease, which qits-ci, qits-maintenance and the frontends read.
	NameRelease = "SCMRelease"

	// NameSoftwareRelease is one artifact a release published (feature
	// qits-3379): qits-ci's SoftwareRelease, one event per artifact.
	NameSoftwareRelease = "SoftwareRelease"

	// The review threads' events (qits-3639) are new; the Java flow has
	// none. NameThreadCommented goes out once per comment write (a new
	// thread, a reply, an edit), NameThreadResolved once per toggle, and
	// once with requestEnded for every unresolved thread of a request that
	// ended.
	NameThreadCommented = "ReleaseRequestThreadCommented"
	NameThreadResolved  = "ReleaseRequestThreadResolved"

	// NameBranchDeliveryChanged is the Java branch-delivery ledger event
	// (qits-1719, qits-3381): read by qits wait branch and qits-workspaces.
	NameBranchDeliveryChanged = "BranchDeliveryChanged"

	// NameStalled is new (qits-4035): the request has stood in one state on
	// one fold past that state's threshold. It goes out once per stay; the
	// Java flow has none like it.
	NameStalled = "ReleaseRequestStalled"

	// The signing key's events (qits-4180) are new: SigningKeyCreated from
	// a generate or an import, SigningKeyExported from every export.
	NameSigningKeyCreated  = "SigningKeyCreated"
	NameSigningKeyExported = "SigningKeyExported"
)

// Names are every name this service publishes. A test holds the list to
// the Name constants above.
//
// A new one keeps the rule (qits-5566): an event says that something happened
// that another part or a person acts on. Progress, measurements and settings
// are none; they are read from the service that has them.
var Names = []string{
	NameChanged, NameStateChanged, NameSourceMoved, NameStepChanged, NamePhaseEnded,
	NameAutomationChanged, NameApprovalRequirementChanged, NameRelease, NameSoftwareRelease,
	NameThreadCommented, NameThreadResolved, NameBranchDeliveryChanged, NameStalled,
	NameSigningKeyCreated, NameSigningKeyExported,
}

// keeps is how long qits-events keeps each event. The publisher decides; the
// events consumers rebuild their state from are for good; at least 8 days,
// as waits read 7 days back (qits-5391). A name missing here is not published.
var keeps = map[string]eventstream.Keep{
	NameStateChanged:    eventstream.KeepForever,
	NameSoftwareRelease: eventstream.KeepForever,

	NameStepChanged:       eventstream.KeepDays(10),
	NamePhaseEnded:        eventstream.KeepDays(10),
	NameAutomationChanged: eventstream.KeepDays(10),

	NameChanged:                    eventstream.KeepDays(30),
	NameSourceMoved:                eventstream.KeepDays(30),
	NameApprovalRequirementChanged: eventstream.KeepDays(30),
	NameRelease:                    eventstream.KeepDays(30),
	NameThreadCommented:            eventstream.KeepDays(30),
	NameThreadResolved:             eventstream.KeepDays(30),
	NameBranchDeliveryChanged:      eventstream.KeepDays(30),
	NameStalled:                    eventstream.KeepDays(30),
	NameSigningKeyCreated:          eventstream.KeepDays(30),
	NameSigningKeyExported:         eventstream.KeepDays(30),
}

// SigningKeyCreated is a signing key stored: generated or imported
// (qits-4180). createdBy is the caller's principal name.
type SigningKeyCreated struct {
	Kind              string `json:"kind"`
	CertificateSha256 string `json:"certificateSha256"`
	Source            string `json:"source"`
	CreatedBy         string `json:"createdBy"`
}

// SigningKeyExported is a signing key handed to an admin (qits-4180).
// exportedBy is the caller's principal name, as a request's requestedBy is.
type SigningKeyExported struct {
	Kind              string `json:"kind"`
	CertificateSha256 string `json:"certificateSha256"`
	ExportedBy        string `json:"exportedBy"`
	ExportedAt        string `json:"exportedAt"`
}

// Release is SCMRelease, field for field as Java's (qits-projects
// bus/SCMRelease.java) and as its consumers read it: qits-ci
// (ScmReleaseListener), qits-maintenance (ScmReleasePayload), the events
// frontend and the landing app; but without the ids of the repository and the
// request (qits-4928). projectId is the project's slug where the request has
// one, as Java sends it. RepositoryName is left out where it is not known,
// never the id: qits-maintenance records the release under it.
// deployHold is left out unless the request holds its deploy.
type Release struct {
	ProjectID                 string  `json:"projectId"`
	RepositoryName            *string `json:"repositoryName,omitempty"`
	Branch                    string  `json:"branch"`
	Version                   string  `json:"version"`
	CommitSha                 string  `json:"commitSha"`
	OccurredAt                string  `json:"occurredAt"`
	Priority                  string  `json:"priority"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId"`
	DeployHold                *bool   `json:"deployHold,omitempty"`
}

// SoftwareRelease is qits-ci's SoftwareRelease (ci-events
// SoftwareRelease.java), field for field but repository, which was repoId
// again (qits-4928), absent fields left out as Java's CanonicalJson leaves a
// null out. RepoName is left out where it is not known, never the id:
// qits-artifacts stores it as the origin's name. Its consumers read:
// qits-artifacts (SoftwareReleaseOriginListener: repoName, repoId, projectId,
// version, packageType, packageName, releaseRequestQualifiedId), qits-deployments
// (PdSoftwareReleaseSubscriber: repoId, projectId, repoName, version,
// packageType, packageName, priority, deployHold,
// releaseRequestQualifiedId; docker only), qits-maintenance
// (SoftwareReleaseListener: repoName, version, packageType,
// packageName, projectId, section, runId), qits-observability (repoId,
// projectId, repoName, version, packageType, packageName), qits-system
// (repoName, version, packageType, packageName; docker only) and the
// frontends (version, packageType, packageName, repoName). runId is
// qits-ci's run and has no counterpart here: it is left out.
type SoftwareRelease struct {
	ProjectID                 string  `json:"projectId,omitempty"`
	RepoID                    string  `json:"repoId"`
	RepoName                  *string `json:"repoName,omitempty"`
	Version                   string  `json:"version"`
	PackageType               string  `json:"packageType"`
	PackageName               string  `json:"packageName"`
	Priority                  string  `json:"priority,omitempty"`
	Section                   string  `json:"section,omitempty"`
	RunID                     string  `json:"runId,omitempty"`
	DeployHold                *bool   `json:"deployHold,omitempty"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId,omitempty"`
}

// Bus publishes an event. *eventstream.Bus is one.
type Bus interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Publisher sends this service's events.
type Publisher struct {
	Bus Bus
	Log *slog.Logger
	// Lifetime is the process's lifetime; once it ends, a cancelled pass is
	// the shutdown and is logged at INFO. Nil: never shutting down.
	Lifetime context.Context
}

// Publish sends one event, kept as long as keeps says for its name; a name
// keeps lacks is an error. A failure is logged and returned: the work it
// reports has already been stored.
func (p *Publisher) Publish(ctx context.Context, name string, at time.Time, payload any) error {
	return p.PublishAs(ctx, "", name, at, payload)
}

// PublishAs is Publish under an id the caller makes, a UUID: an event sent
// again with the same id, time and payload stays one event at qits-events. A
// new id when empty.
func (p *Publisher) PublishAs(ctx context.Context, id, name string, at time.Time, payload any) error {
	if p == nil || p.Bus == nil {
		return nil
	}
	keep, ok := keeps[name]
	if !ok {
		err := fmt.Errorf("event %s declares no keep", name)
		p.log().Error("an event was not published", "event", name, "error", err)
		return err
	}
	if _, err := p.Bus.Publish(ctx, eventstream.Event{ID: id, Name: name, OccurredAt: at, Payload: payload, Keep: keep}); err != nil {
		shutdown.Log(p.log(), p.Lifetime, ctx, err, "an event was neither delivered nor stored", "event", name, "error", err)
		return err
	}
	return nil
}

func (p *Publisher) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// Changed is ReleaseRequestChanged: the request's fold has a new tip.
// Fields and names are the Java record's; a nil field is left out.
type Changed struct {
	ProjectID                 string  `json:"projectId"`
	ProjectSlug               string  `json:"projectSlug,omitempty"`
	RepoID                    string  `json:"repoId"`
	RepoName                  *string `json:"repoName,omitempty"`
	ReleaseRequestID          string  `json:"releaseRequestId"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId"`
	BackingBranch             string  `json:"backingBranch"`
	MergedSha                 string  `json:"mergedSha"`
	ChangedAt                 string  `json:"changedAt"`
	Priority                  string  `json:"priority"`
	// PreRun is PENDING: the automations of qits-3378 have not settled the
	// fold, so nothing may build it yet (qits-ci builds on DONE only).
	PreRun string `json:"preRun"`
}

// StateChanged is ReleaseRequestStateChanged: the request's state moved.
// RepoName is left out where it is not known, never the id: qits-maintenance
// records a finalized release under it.
type StateChanged struct {
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ProjectID                 string   `json:"projectId,omitempty"`
	ProjectSlug               string   `json:"projectSlug,omitempty"`
	RepoName                  *string  `json:"repoName,omitempty"`
	BackingBranch             string   `json:"backingBranch"`
	State                     string   `json:"state"`
	PreviousState             string   `json:"previousState,omitempty"`
	ChangedAt                 string   `json:"changedAt"`
	MergedSha                 *string  `json:"mergedSha,omitempty"`
	Detail                    *string  `json:"detail,omitempty"`
	Branches                  []string `json:"branches"`
	// Version is the release's version once it is tagged (Java's field).
	Version *string `json:"version,omitempty"`
}

// Stalled is ReleaseRequestStalled: the request has stood in State since
// Since, past the threshold of that state, and the stall was announced at
// StalledAt. Detail is the request's; for RELEASED, where the request holds
// none, its newest release's.
type Stalled struct {
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ProjectID                 string   `json:"projectId,omitempty"`
	ProjectSlug               string   `json:"projectSlug,omitempty"`
	RepoID                    string   `json:"repoId"`
	RepoName                  *string  `json:"repoName,omitempty"`
	BackingBranch             string   `json:"backingBranch"`
	Branches                  []string `json:"branches"`
	State                     string   `json:"state"`
	MergedSha                 *string  `json:"mergedSha,omitempty"`
	Detail                    *string  `json:"detail,omitempty"`
	Version                   *string  `json:"version,omitempty"`
	Since                     string   `json:"since"`
	StalledAt                 string   `json:"stalledAt"`
}

// SourceMoved is ReleaseRequestSourceMoved: a source moved to the request
// queued behind its own.
type SourceMoved struct {
	ProjectID       string  `json:"projectId"`
	ProjectSlug     string  `json:"projectSlug,omitempty"`
	RepoID          string  `json:"repoId"`
	RepoName        *string `json:"repoName,omitempty"`
	Branch          string  `json:"branch"`
	FromRequestID   string  `json:"fromRequestId"`
	FromQualifiedID string  `json:"fromQualifiedId"`
	ToRequestID     string  `json:"toRequestId"`
	ToQualifiedID   string  `json:"toQualifiedId"`
	Minted          bool    `json:"minted"`
	MovedBy         string  `json:"movedBy,omitempty"`
	Reason          string  `json:"reason"`
	MovedAt         string  `json:"movedAt"`
}

// StepChanged is ReleaseRequestStepChanged: a step run of the request's
// standing checkout changed state. LEASED, STARTING and ENDING are not told
// (qits-5566), but for a step that ran and waits for its lease again.
type StepChanged struct {
	ReleaseRequestID string `json:"releaseRequestId"`
	// The request's project, repository and qualified id, and the step's
	// target and memory, so a project's views follow its steps live
	// (qits-3953). TargetName is absent while the target's name is unknown.
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId,omitempty"`
	ProjectID                 string  `json:"projectId,omitempty"`
	ProjectSlug               string  `json:"projectSlug,omitempty"`
	RepoID                    string  `json:"repoId,omitempty"`
	RepoName                  string  `json:"repoName,omitempty"`
	TargetID                  *string `json:"targetId,omitempty"`
	TargetName                string  `json:"targetName,omitempty"`
	MemoryMB                  *int32  `json:"memoryMb,omitempty"`
	StepRunID                 int64   `json:"stepRunId"`
	// PipelineID is the pipeline of the step's fold and JobID the job of
	// its worktree's move it runs in (qits-4251). A step stored before
	// steps had jobs (qits-3601) names neither.
	PipelineID *int64  `json:"pipelineId,omitempty"`
	JobID      *int64  `json:"jobId,omitempty"`
	WorktreeID int64   `json:"worktreeId"`
	Generation int64   `json:"generation"`
	Phase      string  `json:"phase"`
	Step       string  `json:"step"`
	Sha        string  `json:"sha"`
	State      string  `json:"state"`
	Attempt    int32   `json:"attempt"`
	LeaseID    *string `json:"leaseId,omitempty"`
	ExitCode   *int32  `json:"exitCode,omitempty"`
	OOMKilled  *bool   `json:"oomKilled,omitempty"`
	Detail     *string `json:"detail,omitempty"`
	ChangedAt  string  `json:"changedAt"`
}

// PhaseEnded is ReleaseRequestPhaseEnded: every step of a phase of one move
// of a worktree ended, State SUCCEEDED or FAILED. Phase is build or publish.
// It goes out once per worktree, generation and phase; a phase that was
// superseded, is owed or never began is not told.
type PhaseEnded struct {
	ReleaseRequestQualifiedID string `json:"releaseRequestQualifiedId"`
	ProjectID                 string `json:"projectId,omitempty"`
	ProjectSlug               string `json:"projectSlug,omitempty"`
	RepoName                  string `json:"repoName,omitempty"`
	WorktreeID                int64  `json:"worktreeId"`
	WorktreeKind              string `json:"worktreeKind"`
	Generation                int64  `json:"generation"`
	Phase                     string `json:"phase"`
	Sha                       string `json:"sha"`
	State                     string `json:"state"`
	ChangedAt                 string `json:"changedAt"`
}

// AutomationChanged is ReleaseRequestAutomationChanged: an automation kind
// of a request's fold ended (FRESH, COMMITTED, FAILED), or is owed a run
// after it waited or was superseded (REQUESTED); no other state is told
// (qits-5566). Thin: ids, the kind, the fold and the state; the rows are read
// through the APIs.
type AutomationChanged struct {
	ReleaseRequestID          string  `json:"releaseRequestId"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId,omitempty"`
	AutomationID              string  `json:"automationId"`
	Kind                      string  `json:"kind"`
	FoldSha                   string  `json:"foldSha"`
	State                     string  `json:"state"`
	Detail                    *string `json:"detail,omitempty"`
	ResultSha                 *string `json:"resultSha,omitempty"`
	ChangedAt                 string  `json:"changedAt"`
}

// ApprovalRequirementChanged is ApprovalRequirementChanged: one approval
// requirement of one fold moved to OPEN, SATISFIED, DECLINED or VOID. It
// goes out once per request, fold, requirement and state. The Java record's
// fields but the request's id; projectId is the project's slug where the
// request has one.
type ApprovalRequirementChanged struct {
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ProjectID                 string   `json:"projectId"`
	RepoID                    string   `json:"repoId"`
	RepoName                  *string  `json:"repoName,omitempty"`
	MergedSha                 string   `json:"mergedSha"`
	RequirementID             string   `json:"requirementId"`
	Reason                    string   `json:"reason"`
	Admits                    []string `json:"admits"`
	ExcludesAuthors           bool     `json:"excludesAuthors"`
	Authors                   []string `json:"authors"`
	State                     string   `json:"state"`
	ChangedAt                 string   `json:"changedAt"`
}

// ThreadCommented is ReleaseRequestThreadCommented: one comment write on a
// review thread (qits-3639). Excerpt is the comment's first 200 characters,
// untrusted text. Recipients are every principal to tell, the author left
// out, one entry per principal with each rule that names it (starter,
// participant, mention, anchor); a mention counts there only when it names
// a principal literally, roster names and @desk are left to the consumers,
// which read Mentions. AnchorBranches are the fold's sources whose change
// covers the anchored lines. RepoName is the repository's id where the name
// is not known.
type ThreadCommented struct {
	ProjectID                 string         `json:"projectId,omitempty"`
	ProjectSlug               string         `json:"projectSlug,omitempty"`
	RepoName                  string         `json:"repoName"`
	ReleaseRequestQualifiedID string         `json:"releaseRequestQualifiedId"`
	ThreadID                  string         `json:"threadId"`
	CommentID                 string         `json:"commentId"`
	Revision                  int            `json:"revision"`
	First                     bool           `json:"first"`
	Edited                    bool           `json:"edited"`
	Author                    string         `json:"author"`
	StartedBy                 string         `json:"startedBy"`
	Anchor                    *ThreadAnchor  `json:"anchor"`
	Excerpt                   string         `json:"excerpt"`
	Mentions                  []string       `json:"mentions"`
	Recipients                []Recipient    `json:"recipients"`
	AnchorBranches            []AnchorBranch `json:"anchorBranches"`
}

// ThreadAnchor is where a thread stands in the request's current fold.
type ThreadAnchor struct {
	Path      string `json:"path"`
	LineStart int    `json:"lineStart"`
	LineEnd   int    `json:"lineEnd"`
	Outdated  bool   `json:"outdated"`
}

// Recipient is one principal a comment is told to, and why.
type Recipient struct {
	Principal string   `json:"principal"`
	Rules     []string `json:"rules"`
}

// AnchorBranch is a source of the fold whose change covers the anchored
// lines: who added it, and the work item a ticket/ or epic/ branch names
// ("" otherwise).
type AnchorBranch struct {
	Branch          string `json:"branch"`
	AddedBy         string `json:"addedBy"`
	WorkQualifiedID string `json:"workQualifiedId"`
}

// ThreadResolved is ReleaseRequestThreadResolved: a thread was resolved or
// opened again (By is the principal, "" for the platform), or its request
// ended while it was unresolved (RequestEnded, Resolved false).
type ThreadResolved struct {
	ProjectID                 string `json:"projectId"`
	ProjectSlug               string `json:"projectSlug,omitempty"`
	RepoID                    string `json:"repoId"`
	RepoName                  string `json:"repoName,omitempty"`
	RequestID                 string `json:"requestId"`
	ReleaseRequestQualifiedID string `json:"releaseRequestQualifiedId"`
	ThreadID                  string `json:"threadId"`
	StartedBy                 string `json:"startedBy"`
	Resolved                  bool   `json:"resolved"`
	By                        string `json:"by"`
	RequestEnded              bool   `json:"requestEnded"`
}

// BranchDeliveryChanged is Java's BranchDeliveryChanged (qits-1719) without the
// ids of the requests and the repository (qits-4928): announced whenever a tracked branch moves to a
// new delivery position.
// Optional fields use omitempty so nulls are absent, matching Java CanonicalJson.
// Repository is the repository's name (its id where the name is not known).
// ProjectSlug is not in Java's (qits-4876).
type BranchDeliveryChanged struct {
	ProjectID           string  `json:"projectId,omitempty"`
	ProjectSlug         string  `json:"projectSlug,omitempty"`
	Repository          string  `json:"repository"`
	Branch              string  `json:"branch"`
	QualifiedID         string  `json:"qualifiedId"`
	FoldSha             *string `json:"foldSha,omitempty"`
	FoldAttempt         *string `json:"foldAttempt,omitempty"`
	Step                string  `json:"step"`
	PreviousQualifiedID *string `json:"previousQualifiedId,omitempty"`
	Failure             *string `json:"failure,omitempty"`
	RunID               *string `json:"runId,omitempty"`
	Version             *string `json:"version,omitempty"`
	Everywhere          *string `json:"everywhere,omitempty"`
	ChangedAt           string  `json:"changedAt"`
	AddedBy             *string `json:"addedBy,omitempty"`
}

// IDWithoutSlug is the projectId of an event that names its project by
// projectSlug: "", which leaves it out, or the project's id where the slug is
// not known, since the event would name no project at all then. Consumers read
// projectId where projectSlug is missing.
func IDWithoutSlug(id, slug string) string {
	if slug != "" {
		return ""
	}
	return id
}

// Raw is t as Instant writes it, in JSON: the document's Instant.
func Raw(t time.Time) json.RawMessage { return json.RawMessage(`"` + Instant(t) + `"`) }

// Instant writes t as Java's Instant.toString does: UTC, and the fraction
// in groups of three digits, none when it is zero.
func Instant(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	ns := t.Nanosecond()
	switch {
	case ns == 0:
		return base + "Z"
	case ns%1_000_000 == 0:
		return fmt.Sprintf("%s.%03dZ", base, ns/1_000_000)
	case ns%1_000 == 0:
		return fmt.Sprintf("%s.%06dZ", base, ns/1_000)
	}
	return fmt.Sprintf("%s.%09dZ", base, ns)
}
