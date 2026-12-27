package contracts_test

import (
	"context"
	"sync"
	"testing"

	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	workspacesgoldenmasters "qits.wohlben.eu/qits-workspaces-golden-masters"
)

// The message pacts of the durable listeners (qits-5245): per event each
// listener hears, the payload its provider recorded, handed to the listener's
// REAL eventstream.Listener.Handle. The handlers write through the service's
// own pool, so they run on the requests.Service of a testkit environment
// (an empty schema of the embedded Postgres, the fake githost), started on
// the first payload only: TestEveryCallHasAPact builds the pacts but hands
// them nothing.

// listenerService is the requests.Service the listeners' Handle runs on,
// started once per set of pacts. Its Work files nothing (noWork): the
// unattended thread of the recording is not one this schema holds.
func listenerService(t *testing.T) func() *requests.Service {
	var once sync.Once
	var svc *requests.Service
	return func() *requests.Service {
		once.Do(func() {
			svc = testkit.Start(t).Deps.Requests
			svc.Work = noWork{}
		})
		return svc
	}
}

// noWork is a Work that files and comments nothing.
type noWork struct{}

func (noWork) CreateTicket(context.Context, projects.Ticket) (string, error) { return "", nil }
func (noWork) Comment(context.Context, string, string) error                 { return nil }

// handleWith hands the payload to the listener of the service, under the
// event's name, as the eventstream would.
func handleWith(service func() *requests.Service, listener func(*requests.Service) eventstream.Listener, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		return listener(service()).Handle(ctx, nil, eventstream.Frame{ID: "contract-event", Name: name, Payload: string(payload)})
	}
}

// githostEventsPact is what the release-branch-moves listener reads of the
// githost's SCMPublishCommit and SCMDeleteBranch (repoId, branch,
// and the sha a deleted branch stood at), and the
// release-repository-renames listener of its RepositoryRenamed
// (repositoryId), from the payloads the githost recorded.
func githostEventsPact(t *testing.T, service func() *requests.Service) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	moves := func(s *requests.Service) eventstream.Listener { return s.Listener() }
	return contracts.Merge(t,
		// A fold's commit moves a branch: the requests carrying it owe a fold.
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NamePublishCommit, State: "a repository with a branch to fold", OperationID: "mergeBranches",
			Listener: requests.ListenerID,
			Consumes: []string{"repoId", "branch"},
			Handle:   handleWith(service, moves, requests.NamePublishCommit),
		}),
		// A deleted branch leaves the requests carrying it.
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameDeleteBranch, State: "a repository with a side branch", OperationID: "deleteBranch",
			Listener: requests.ListenerID,
			Consumes: []string{"repoId", "branch", "sha"},
			Handle:   handleWith(service, moves, requests.NameDeleteBranch),
		}),
		// A rename: the stored names follow the githost's.
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameRepositoryRenamed, State: "a project with a wrapper repository", OperationID: "renameProjectRepository",
			Listener: requests.RenamesListenerID,
			Consumes: []string{"repositoryId"},
			Handle: handleWith(service, func(s *requests.Service) eventstream.Listener { return s.RenamesListener() },
				requests.NameRepositoryRenamed),
		}),
	)[0]
}

// deploymentEventsPact is what the release-deployments listener reads of
// qits-deployments' verdicts (applicationName, version, and status, detail,
// variant and finishedAt where the verdict carries them), from the payloads its
// scenarios recorded. projectId is not read: no verdict carries it for a
// deployed release.
func deploymentEventsPact(t *testing.T, service func() *requests.Service) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	verdicts := func(s *requests.Service) eventstream.Listener { return s.DeploymentsListener() }
	return contracts.Merge(t,
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameDeploymentActive, Scenario: "a-release-is-deployed",
			Listener: requests.DeploymentsListenerID,
			Consumes: []string{"applicationName", "version"},
			Handle:   handleWith(service, verdicts, requests.NameDeploymentActive),
		}),
		// A variant's verdict is not the release's: the main deployment decides.
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameDeploymentActive, Scenario: "a-release-with-a-variant-is-deployed", Occurrence: 2,
			Listener: requests.DeploymentsListenerID,
			Consumes: []string{"applicationName", "version", "variant"},
			Handle:   handleWith(service, verdicts, requests.NameDeploymentActive),
		}),
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameDeploymentFailed, Scenario: "a-release-has-no-image",
			Listener: requests.DeploymentsListenerID,
			Consumes: []string{"applicationName", "version", "status", "detail", "finishedAt"},
			Handle:   handleWith(service, verdicts, requests.NameDeploymentFailed),
		}),
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameDeploymentSkipped, Scenario: "a-retired-application-is-released",
			Listener: requests.DeploymentsListenerID,
			Consumes: []string{"applicationName", "version", "detail"},
			Handle:   handleWith(service, verdicts, requests.NameDeploymentSkipped),
		}),
	)[0]
}

// workspacesEventsPact is what the review threads' listeners read of
// qits-workspaces' events (qits-3639): ReleaseRequestThreadUnattended
// (threadId, commentId, revision, branches) and AgentRemoved (tokenSubject;
// its occurredAt is the frame's, never the payload's), from the payloads it
// recorded.
func workspacesEventsPact(t *testing.T, service func() *requests.Service) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, workspacesgoldenmasters.FS, "qits-workspaces-goservice")
	return contracts.Merge(t,
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameThreadUnattended, Scenario: "thread-unattended",
			Listener: requests.UnattendedListenerID,
			Consumes: []string{"threadId", "commentId", "revision", "branches"},
			Handle: handleWith(service, func(s *requests.Service) eventstream.Listener { return s.UnattendedListener() },
				requests.NameThreadUnattended),
		}),
		gm.EventPact(t, "qits-release-service", contracts.GoldenEvent{
			Event: requests.NameAgentRemoved, State: "an agent waiting for a workspace slot", OperationID: "discardAgent",
			Listener: requests.ReadsGCListenerID,
			Consumes: []string{"tokenSubject"},
			Handle: handleWith(service, func(s *requests.Service) eventstream.Listener { return s.ReadsGCListener() },
				requests.NameAgentRemoved),
		}),
	)[0]
}
