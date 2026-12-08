package requests

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The deployment verdicts of qits-deployments this service hears, as the
// Java flow hears them (DeploymentActiveListener, DeploymentFailedListener).
const (
	NameDeploymentActive = "DeploymentActive"
	NameDeploymentFailed = "DeploymentFailed"
)

// DeploymentsListenerID keys the deployment listener's claims and
// watermark. It is storage: never rename it.
const DeploymentsListenerID = "release-deployments"

// deploymentEvent is what the verdicts carry that is read here: the
// fields of Java's local records.
type deploymentEvent struct {
	ApplicationName string `json:"applicationName"`
	Version         string `json:"version"`
	Status          string `json:"status"`
	Detail          string `json:"detail"`
	Variant         string `json:"variant"`
}

// DeploymentsListener hears the deployment verdicts. A release waiting in
// DEPLOYING whose application and tag the verdict names passes or fails
// its deploy gate. A variant's verdict is not read: the main deployment
// decides (Java also waits for every declared variant; not ported).
func (s *Service) DeploymentsListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: DeploymentsListenerID,
		Names:      []string{NameDeploymentActive, NameDeploymentFailed},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e deploymentEvent
			if err := f.Decode(&e); err != nil {
				s.log().Warn("a deployment event that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			if e.ApplicationName == "" || e.Version == "" || e.Variant != "" {
				return nil
			}
			state, detail := PhasePassed, "Deployed: "+e.ApplicationName+" "+e.Version+" is active."
			if f.Name == NameDeploymentFailed {
				first, _, _ := strings.Cut(strings.TrimSpace(e.Detail), "\n")
				state, detail = PhaseFailed, clip(e.Status+": "+first)
			}
			return s.DeploymentVerdict(ctx, e.ApplicationName, e.Version, state, detail)
		},
	}
}

// DeploymentVerdict records the verdict on every release waiting for that
// application at that version, and moves a passed one on to main.
func (s *Service) DeploymentVerdict(ctx context.Context, application, version, state, detail string) error {
	q := s.queries()
	rows, err := q.ListReleasesDeploying(ctx, store.ListReleasesDeployingParams{Tag: version, Application: &application})
	if err != nil {
		return err
	}
	for _, rel := range rows {
		if err := q.SetReleaseDeploy(ctx, store.SetReleaseDeployParams{ID: rel.ID, DeployState: &state, DeployDetail: &detail, UpdatedAt: now()}); err != nil {
			return err
		}
		rel.DeployState, rel.DeployDetail, rel.DueAt = &state, &detail, nil
		if err := s.drive(ctx, rel); err != nil {
			return err
		}
	}
	return nil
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
