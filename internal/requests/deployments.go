package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The deployment verdicts of qits-deployments this service hears: two as the
// Java flow hears them (DeploymentActiveListener, DeploymentFailedListener),
// and DeploymentSkipped, a release that is not deployed on purpose, since its
// application is retired and nobody asked for it (qits-5142, no Java).
const (
	NameDeploymentActive  = "DeploymentActive"
	NameDeploymentFailed  = "DeploymentFailed"
	NameDeploymentSkipped = "DeploymentSkipped"
)

// DeploymentsListenerID keys the deployment listener's claims and
// watermark. It is storage: never rename it.
const DeploymentsListenerID = "release-deployments"

// deploymentEvent is what the verdicts carry that is read here: the
// fields of Java's local records. A skip carries its reason as detail and
// no status.
type deploymentEvent struct {
	ApplicationName string `json:"applicationName"`
	Version         string `json:"version"`
	Status          string `json:"status"`
	Detail          string `json:"detail"`
	Variant         string `json:"variant"`
	FinishedAt      string `json:"finishedAt"`
}

// DeploymentsListener hears the deployment verdicts. A verdict counts for
// the release waiting in DEPLOYING for exactly the application and version
// (the tag) it names, until one settled it, as in Java
// (qits-projects ReleaseFinalization.java:378-393, 474-481): a failure is
// recorded while nothing went live, and a live verdict after a failure
// clears it (qits-1690) and the next release pass merges. A skip counts as a
// live verdict does: nothing more will come. After either nothing counts;
// one for another version or with no version changes nothing, nor does the
// failure of a deployment that ended before the newest rerun (qits-5295). It is recorded
// through the service's own pool. A variant's verdict is not read: the main
// deployment decides (Java also waits for every declared variant; not ported).
//
// The environment is not bound. The release names none: qits-deployments
// deploys a version to its entry tier, and the estate has one standing
// environment, dev. Java's rule stands (ReleaseFinalization.java:205-208:
// "Any environment counts, and the first one wins"), because every tier
// pulls the same immutable coordinate.
//
// The names are the plain ones: an event this service publishes in shadow
// carries the prefix and is another name, and this service never
// publishes a deployment verdict itself.
func (s *Service) DeploymentsListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: DeploymentsListenerID,
		Names:      []string{NameDeploymentActive, NameDeploymentFailed, NameDeploymentSkipped},
		// The tx is the eventstream's, in its own database, which has none
		// of this service's tables: the verdict is written through the
		// service's pool, as every other listener here does. It is
		// idempotent, so a claim that is not committed repeats it safely.
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e deploymentEvent
			if err := f.Decode(&e); err != nil {
				s.log().Warn("a deployment event that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			if strings.TrimSpace(e.ApplicationName) == "" || strings.TrimSpace(e.Version) == "" || e.Variant != "" {
				return nil
			}
			state, detail := PhasePassed, "Deployed: "+e.ApplicationName+" "+e.Version+" is active."
			first, _, _ := strings.Cut(strings.TrimSpace(e.Detail), "\n")
			switch f.Name {
			case NameDeploymentFailed:
				state, detail = PhaseFailed, clip(e.Status+": "+first)
			case NameDeploymentSkipped:
				if first == "" {
					first = "qits-deployments skipped " + e.ApplicationName + " " + e.Version + " and gave no reason."
				}
				state, detail = PhaseSkipped, clip("Not deployed: "+first)
			}
			var ended *time.Time
			if at, err := time.Parse(time.RFC3339Nano, e.FinishedAt); err == nil {
				ended = &at
			}
			return s.verdict(ctx, s.queries(), e.ApplicationName, e.Version, state, detail, ended)
		},
	}
}

// DeploymentVerdict records the verdict, in q, on every release waiting
// for that application at that version that is not settled, and asks
// for a release pass.
func (s *Service) DeploymentVerdict(ctx context.Context, q *store.Queries, application, version, state, detail string) error {
	return s.verdict(ctx, q, application, version, state, detail, nil)
}

// verdict is DeploymentVerdict of a deployment that ended at ended, nil when
// that is not known.
func (s *Service) verdict(ctx context.Context, q *store.Queries, application, version, state, detail string, ended *time.Time) error {
	rows, err := q.ListReleasesDeploying(ctx, store.ListReleasesDeployingParams{Tag: version, Application: &application})
	if err != nil {
		return err
	}
	counted := 0
	for _, rel := range rows {
		n, err := q.SetReleaseDeploy(ctx, store.SetReleaseDeployParams{ID: rel.ID, Tag: version, Application: &application,
			DeployState: &state, DeployDetail: &detail, UpdatedAt: now(), FinishedAt: ended})
		if err != nil {
			return err
		}
		if n > 0 && state == PhaseFailed {
			if req, err := q.GetRequest(ctx, rel.RequestID); err == nil {
				s.recordDeliveryGateFailure(ctx, req, rel.Tag, DeliveryFailureDeployment)
			}
		}
		counted += int(n)
	}
	if counted == 0 {
		s.log().Info("a deployment verdict no release waits for is dropped", "application", application, "version", version, "verdict", state)
		return nil
	}
	s.Kick()
	return nil
}

// deploymentSettled says whether the release's deployment has its last
// verdict: it went live (PASSED), or it is not deployed on purpose (SKIPPED).
// Either way the release goes on into main. A FAILED one is not settled: a
// later deployment may still go live, or a successor supersedes it.
func deploymentSettled(rel store.ReleaseRelease) bool {
	return text(rel.DeployState) == PhasePassed || text(rel.DeployState) == PhaseSkipped
}

// DeploymentRequestView is one deployment request returned by qits-deployments
// (GET /deployments/api/deployment-requests?repoId=...&version=...), newest
// first (Java DeploymentRequests.DeploymentRequestView).
type DeploymentRequestView struct {
	ID               string
	DeploymentStatus *string
	CreatedAt        *string
	QualityGate      *string
	GateSettledAt    *string
	GateDetail       *string
	DeployHold       *bool
	DeclinedBy       *string
	DeclinedAt       *string
	Variants         []string
}

// DeploymentRequests reads qits-deployments' deployment requests for a
// released version (Java DeploymentRequests.forRelease).
type DeploymentRequests interface {
	ForRelease(ctx context.Context, repoID, version string) ([]DeploymentRequestView, error)
}

// Redeployment is a released version to deploy again.
type Redeployment struct {
	RepoID, ProjectID, RepoName, Application, Version, Priority, RequestQualifiedID string
	DeployHold                                                                      bool
	// IdempotencyKey is the same for every ask of one rerun, so that
	// qits-deployments starts one deployment for them (qits-5297); empty when
	// no rerun is on record.
	IdempotencyKey string
}

// Deployer asks qits-deployments to deploy a released version.
type Deployer interface {
	// Deploy answers once qits-deployments took the ask; the deployment runs
	// later, and its verdict arrives as an event. ErrDeployRefused: the same
	// ask never will be taken.
	Deploy(ctx context.Context, d Redeployment) error
}

// ErrDeployRefused is a deployment qits-deployments refused for good.
var ErrDeployRefused = errors.New("qits-deployments refused the deployment")

// refused says whether qits-deployments settled d without a deployment and
// without a person's decline: it refused the version, or skipped it since its
// application is retired (qits-5550). gateSettledAt alone does not say so: an
// accepted request has it too, also when its status could not be read.
func refused(d DeploymentRequestView) bool {
	return d.DeploymentStatus == nil && d.DeclinedAt == nil && d.GateSettledAt != nil && text(d.QualityGate) == "UNMET"
}

// overBefore says whether d is a deployment that failed, or was refused or
// declined, before the rerun at rerun: it says nothing of the deployment the
// rerun waits for (qits-5295). A zero rerun is none.
func overBefore(d DeploymentRequestView, rerun time.Time) bool {
	switch {
	case d.DeclinedAt != nil:
		return parsed(sent(d.DeclinedAt)).Before(rerun)
	case refused(d):
		return parsed(sent(d.GateSettledAt)).Before(rerun)
	case d.DeploymentStatus != nil && failedDeploymentStatus(*d.DeploymentStatus):
		return parsed(sent(d.CreatedAt)).Before(rerun)
	}
	return false
}

// rerunAt is when a person or an agent last asked to publish or to deploy the
// request's version again; zero when nobody did, or when it cannot be read.
func (s *Service) rerunAt(ctx context.Context, requestID string) time.Time {
	rerun, err := s.queries().GetNewestDeployRerun(ctx, requestID)
	if err != nil {
		return time.Time{}
	}
	return rerun.At
}

// standing is the deployment of rel that a new ask would only repeat
// (qits-5295): one under way or held for a manual start, one that is live, or
// one this rerun already led to, whose answer was lost. nil when there is
// none, so that qits-deployments is to be asked, with the idempotency key of
// the rerun it was held against (qits-5297); without a rerun that is empty.
func (s *Service) standing(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (*DeploymentRequestView, string, error) {
	var rows []DeploymentRequestView
	if s.Deployments != nil {
		var err error
		if rows, err = s.Deployments.ForRelease(ctx, r.RepoID, rel.Tag); err != nil {
			return nil, "", err
		}
	}
	if len(rows) > 0 {
		if d := rows[0]; d.DeploymentStatus == nil && d.DeclinedAt == nil && !refused(d) {
			if d.GateSettledAt != nil {
				return nil, "", errors.New("it accepted a deployment and names no status of it")
			}
			return &rows[0], "", nil
		}
		switch text(rows[0].DeploymentStatus) {
		case "QUEUED", "STARTING", "ACTIVE":
			return &rows[0], "", nil
		}
	}
	rerun, err := s.queries().GetNewestDeployRerun(ctx, r.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("its newest rerun could not be read: %w", err)
	}
	// One that ended while the release still published its artifacts again
	// is not the deployment of what it published.
	if len(rows) > 0 && rerun.Phase == "DEPLOY" {
		if at := parsed(sent(rows[0].CreatedAt)); !at.IsZero() && !at.Before(rerun.At) {
			return &rows[0], "", nil
		}
	}
	return nil, fmt.Sprintf("%s/%s/%d", r.QualifiedID, rerun.Phase, rerun.ID), nil
}

// deployAgain asks qits-deployments for the deployment of a release that
// published its missing artifacts again (qits-5285), or whose DEPLOY phase
// runs again (qits-5295). The SoftwareRelease events alone start none:
// qits-deployments acts on a version's first only. It is asked with the
// release in DEPLOYING, so no verdict comes too early, and again on a later
// pass until it took the ask. A deployment that stands already is waited for
// instead, and a live one is the verdict: somebody else may have started it.
// Every ask of one rerun carries the same idempotency key, for which the door
// starts one deployment, so an answer lost on the way does not deploy twice
// (qits-5297). While the rerun cannot be read nothing is asked.
func (s *Service) deployAgain(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) error {
	app := text(rel.Application)
	set := store.SetReleaseRedeployParams{ID: rel.ID, UpdatedAt: now()}
	stands, key, err := s.standing(ctx, r, rel)
	switch {
	case err != nil:
		set.Redeploy, set.DueAt = true, ptr(set.UpdatedAt.Add(releaseRetry))
		set.DeployDetail = ptr(clip("Is to be deployed again; qits-deployments did not say whether " + app + " " + rel.Tag + " is being deployed already, and is asked again: " + err.Error()))
		return s.queries().SetReleaseRedeploy(ctx, set)
	case stands != nil && text(stands.DeploymentStatus) == "ACTIVE":
		return s.DeploymentVerdict(ctx, s.queries(), app, rel.Tag, PhasePassed, "Deployed: "+app+" "+rel.Tag+" is active.")
	case stands != nil:
		how := "which is under way already."
		switch {
		case refused(*stands):
			how = "which qits-deployments refused: " + text(stands.GateDetail)
		case stands.DeploymentStatus == nil:
			how = "which is held for a manual start in qits-deployments."
		}
		set.DeployDetail = ptr(clip("Waits for the deployment of " + app + " " + rel.Tag + ", " + how))
		return s.queries().SetReleaseRedeploy(ctx, set)
	}
	d := Redeployment{RepoID: r.RepoID, ProjectID: r.ProjectID, RepoName: text(r.RepoName), Application: app,
		Version: rel.Tag, RequestQualifiedID: r.QualifiedID, DeployHold: r.DeployHold, IdempotencyKey: key}
	if d.Priority, err = s.priorityOf(ctx, r.ID); err != nil {
		d.Priority = DefaultPriority
	}
	if err = errors.New("this service has no qits-deployments client"); s.Deployer != nil {
		err = s.Deployer.Deploy(ctx, d)
	}
	set.UpdatedAt = now()
	switch {
	case errors.Is(err, ErrDeployRefused):
		why := clip("It could not be deployed again: " + err.Error())
		set.DeployDetail = &why
		if err := s.queries().SetReleaseRedeploy(ctx, set); err != nil {
			return err
		}
		return s.DeploymentVerdict(ctx, s.queries(), app, rel.Tag, PhaseFailed, why)
	case err != nil:
		set.Redeploy, set.DueAt = true, ptr(set.UpdatedAt.Add(releaseRetry))
		set.DeployDetail = ptr(clip("Is to be deployed again; qits-deployments did not take the deployment of " + app + " " + rel.Tag + " and is asked again: " + err.Error()))
	default:
		set.DeployDetail = ptr("Waits for the deployment of " + app + " " + rel.Tag + ", asked for again.")
		if r.DeployHold {
			set.DeployDetail = ptr("Waits for the deployment of " + app + " " + rel.Tag + ", asked for again and held for a manual start unless an earlier one of this version was approved.")
		}
	}
	return s.queries().SetReleaseRedeploy(ctx, set)
}

// applicationOf is the application a deployments.yml names, else the
// repository's name (qits-ci's CiReleaseConsistency rule).
func applicationOf(deployments string, r store.ReleaseRequest) string {
	var d struct {
		Application string `yaml:"application"`
	}
	if yaml.Unmarshal([]byte(deployments), &d) == nil && strings.TrimSpace(d.Application) != "" {
		return strings.TrimSpace(d.Application)
	}
	return text(r.RepoName)
}
