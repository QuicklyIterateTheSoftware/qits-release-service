// Package contracts_test holds this service to the platform's contract
// tooling (qits-integrations-golib contracts): the consumers' published
// pacts, the golden masters of its API, the OpenAPI document, this
// service's own consumer pacts and the call guard. The service declares;
// the library does the work.
package contracts_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/matchers"
	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/deployments"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	"qits.wohlben.eu/qits-system-golib/leasepact"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// start runs the service with the provider states and a bearer that holds
// every role a consumer's call may need. The steps' leases have ended, as
// they have in every recorded state, so a step's log is its stored tail.
func start(t *testing.T) (*testkit.Env, *states, func(*http.Request)) {
	env := testkit.Start(t)
	env.Deps.Checkout.System = endedLeases{}
	// A person's sign-in (the approvals and the review threads are a
	// person's), who also holds qits:system (a dependency bump's ask).
	bearer := env.Idp.MintWith(t, map[string]any{"preferred_username": person, "credential_type": "cli"}, "qits:admin", "qits:system")
	st := &states{t: t, env: env}
	// A state may name another caller for its request (an agent's ignore,
	// parity_states_test.go); its own set-up still asks as the person.
	prepare := func(r *http.Request) {
		if st.caller != "" {
			r.Header.Set("Authorization", st.caller)
			return
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	st.prepare = func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+bearer) }
	// The places and predictions of the request and step reads, at a
	// fixed clock (qits-3953).
	st.useQueueClock()
	return env, st, prepare
}

// TestConsumerPacts verifies the pacts the consumers PUBLISHED for the
// provider .config/qits/release.yml names (this repository,
// qits-release-service): every deployed and rollback version of
// qits-landing-app and the qits CLI, which build them from golden-masters/.
// Each interaction runs in the provider state it names, from nothing, as
// the person TestGoldenMasters records. An event a consumer reads is published
// again, by the recorded request or scenario (golden).
func TestConsumerPacts(t *testing.T) {
	env, s, prepare := start(t)
	var mu sync.Mutex
	var lastParams map[string]any
	handlers := models.StateHandlers{}
	for name, setup := range s.handlers() {
		handlers[name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				return nil, nil
			}
			s.t = t
			s.reset()
			p := setup()
			mu.Lock()
			lastParams = p
			mu.Unlock()
			return models.ProviderStateResponse(p), nil
		}
	}
	contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{
		ProviderBaseURL: env.URL,
		StateHandlers:   handlers,
		RequestFilter: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				prepare(r)
				if r.Body != nil && strings.Contains(r.Header.Get("Content-Type"), "application/json") {
					raw, err := io.ReadAll(r.Body)
					_ = r.Body.Close()
					if err == nil && bytes.Contains(raw, []byte("{")) {
						mu.Lock()
						p := lastParams
						mu.Unlock()
						body := string(raw)
						for _, key := range []string{"mergedSha", "foldSha", "upstreamRequestId"} {
							if val, ok := p[key].(string); ok && val != "" {
								body = strings.ReplaceAll(body, `"{`+key+`}"`, `"`+val+`"`)
							}
						}
						raw = []byte(body)
						r.ContentLength = int64(len(raw))
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
				}
				next.ServeHTTP(w, r)
			})
		},
	}, Golden: s.golden(prepare)})
}

// TestGoldenMasters keeps golden-masters/ (contracts.golden-masters of
// release.yml) current: this service's answers in the provider states its
// consumers name (states_test.go) and in the states of the rest of its API
// (flows_test.go), one golden master at least for every operation of
// docs/openapi.yml.
func TestGoldenMasters(t *testing.T) {
	_, s, prepare := start(t)
	contracts.CheckGoldenMasters(t, s.golden(prepare))
}

// golden is how the golden masters are replayed: the requests of index.json
// with the events each publishes, and the scenarios of the events no request
// publishes (scenarios_test.go).
func (s *states) golden(prepare func(*http.Request)) contracts.GoldenOptions {
	return contracts.GoldenOptions{
		BaseURL:         s.env.URL,
		Prepare:         prepare,
		Setup:           s.setUp,
		PublishedEvents: s.takeEvents,
		Scenarios:       s.scenarios(),
	}
}

// takeEvents are the events published since the last call.
func (s *states) takeEvents() []contracts.PublishedEvent {
	var out []contracts.PublishedEvent
	for _, e := range s.env.Bus.Take() {
		out = append(out, contracts.PublishedEvent{Name: e.Name, Payload: e.Payload})
	}
	return out
}

// setUp empties the service and brings it into one state of the golden masters.
func (s *states) setUp(t *testing.T, state string) map[string]any {
	setup, ok := s.handlers()[state]
	if !ok {
		t.Fatalf("no provider state %q", state)
	}
	s.t = t
	s.reset()
	return setup()
}

// A recorded request holds its query parameters in query, never behind a ?
// in its path (qits-5566): the web app matches a recording by its path and
// builds its pact's query from query alone.
func TestARecordedPathHoldsNoQuery(t *testing.T) {
	raw, err := os.ReadFile("../../golden-masters/index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string `json:"name"`
			Operations []struct {
				OperationID string `json:"operationId"`
				Path        string `json:"path"`
			} `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.States) == 0 {
		t.Fatal("the index names no states")
	}
	for _, s := range index.States {
		for _, op := range s.Operations {
			if strings.Contains(op.Path, "?") {
				t.Errorf("%s in the state %q: %s holds its query; move it to query", op.OperationID, s.Name, op.Path)
			}
		}
	}
}

// TestRoles holds the roles docs/openapi.yml names to the running service.
func TestRoles(t *testing.T) {
	env, s, _ := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: env.URL, Setup: s.setUp},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.MintWith(t, callerClaims(roles), roles...)
		},
		Exceptions: roleExceptions,
	})
}

// roleExceptions are the rules a role alone cannot meet. internal/requests
// tests them with whole callers. A desk's token holds qits:agent and
// qits:desk, and each call here holds one role.
var roleExceptions = map[string]string{
	"approveReleaseRequest qits:agent":                "the recorded request waits for a person's approval",
	"approveReleaseRequest qits:desk-admin":           "a desk decides only with qits:agent and qits:desk beside it",
	"declineReleaseRequest qits:agent":                "the recorded request waits for a person's approval",
	"declineReleaseRequest qits:desk-admin":           "the delivery desk does not decline",
	"waiveReleaseRequestAutomations qits:desk":        "a desk's token holds qits:agent too",
	"waiveReleaseRequestAutomations qits:desk-admin":  "a desk waives only with qits:agent and qits:desk beside it",
	"overrideReleaseRequestUpstream qits:desk":        "a desk's token holds qits:agent too",
	"overrideReleaseRequestUpstream qits:desk-admin":  "a desk lifts a gate only with qits:agent and qits:desk beside it",
	"editReleaseRequestThreadComment qits:agent":      "only the author edits a comment, here a person",
	"editReleaseRequestThreadComment qits:desk-admin": "only the author edits a comment, here a person",
	"setReleaseRequestThreadResolved qits:agent":      "an agent resolves only a thread it started, here a person's",
	"putImageBuilder qits:desk-admin":                 "a desk changes a node only with qits:agent and qits:desk beside it",
	"deleteImageBuilder qits:desk-admin":              "a desk changes a node only with qits:agent and qits:desk beside it",
	"putPlacementNodes qits:desk-admin":               "a desk changes the list only with qits:agent and qits:desk beside it",
	"setReleaseRequestThreadResolved qits:desk-admin": "a desk resolves only with qits:agent and qits:desk beside it",
}

// callerClaims are the claims the idp gives a caller with these roles: a
// person's sign-in, or a token of the desk or an agent, bound to the
// project of the states.
func callerClaims(roles []string) map[string]any {
	bound := func(sub, kind string) map[string]any {
		return map[string]any{"sub": sub, "context_kind": kind, "project": projectID, "git_refs": []string{"refs/heads/*"}}
	}
	switch {
	case slices.Contains(roles, "qits:admin"), slices.Contains(roles, "qits:admin-agent"):
		return map[string]any{"preferred_username": person, "credential_type": "cli"}
	case slices.Contains(roles, "qits:desk"), slices.Contains(roles, "qits:desk-admin"):
		return bound("desk-delivery", "desk-delivery")
	case slices.Contains(roles, "qits:agent"):
		return bound("tok-workspace-agent-1", "workspace")
	}
	return nil
}

// TestOpenAPI keeps the OpenAPI document in step with the routes.
func TestOpenAPI(t *testing.T) {
	env := testkit.Start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(m contracts.Mux) { env.Register(app.Mux(m)) },
	})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters (their modules in go.mod): the platform
// libraries' kits, and this service's own calls to the githost.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	// The listeners' handlers run on one service, started on the first
	// payload (listener_pacts_test.go).
	listeners := listenerService(t)
	return contracts.Merge(t,
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate (qits-3260): a caller's client pair, and a qits_tok_ value.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: requests.ListenerID, Names: []string{requests.NamePublishCommit, requests.NameDeleteBranch}},
				{ConsumerID: requests.DeploymentsListenerID, Names: []string{requests.NameDeploymentActive, requests.NameDeploymentFailed, requests.NameDeploymentSkipped}},
				// The review threads (qits-3639).
				{ConsumerID: requests.UnattendedListenerID, Names: []string{requests.NameThreadUnattended}},
				{ConsumerID: requests.ReadsGCListenerID, Names: []string{requests.NameAgentRemoved}},
				{ConsumerID: requests.RenamesListenerID, Names: []string{requests.NameRepositoryRenamed}},
			},
		}),
		githostPact(t),
		idpTokensPact(t),
		systemPact(t),
		projectsPact(t),
		artifactsPact(t),
		deploymentsPact(t),
		maintenancePact(t),
		nodesControlPact(t),
		// The durable listeners' messages (qits-5245).
		githostEventsPact(t, listeners),
		deploymentEventsPact(t, listeners),
		workspacesEventsPact(t, listeners),
	)
}

// deploymentsPact is this service's calls to qits-deployments: the
// consistency step's host check of a fold's deployments.yml (qits-4001),
// refused and passed, whose body is the one this service sends (the
// repository and the file's text, both the provider state's); a released
// version's deployment requests (qits-4217); and its deployment again.
func deploymentsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	const client = "internal/deployments.Client.post"
	trigger := contracts.OnSchedule("checkout.Service.Pass")
	// The project is the platform's own, which every deployer knows.
	row := func(state, variant, project string, want int) contracts.GoldenRow {
		op, err := gm.Operation(state, "checkHostClaims")
		if err != nil {
			t.Fatal(err)
		}
		ask := map[string]any{
			"repository":  matchers.FromProviderState(op.Expression("{repository}"), op.Params["repository"]),
			"declaration": matchers.FromProviderState(op.Expression("{declaration}"), op.Params["declaration"]),
		}
		if project != "" {
			ask["project"] = project
		}
		body, err := json.Marshal(ask)
		if err != nil {
			t.Fatal(err)
		}
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "checkHostClaims", Variant: variant, Client: client,
			Consumes: []string{"problems"}, Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				problems, err := (&deployments.Client{BaseURL: base, HTTP: http.DefaultClient}).
					CheckHostClaims(ctx, op.Params["repository"], project, op.Params["declaration"])
				if err == nil && len(problems) != want {
					err = fmt.Errorf("want %d problems, got %q", want, problems)
				}
				return err
			}}
	}
	// A release that published its missing artifacts again is deployed again
	// (qits-5285).
	deploy := func() contracts.GoldenRow {
		const state = "a released version of a deployable repository"
		op, err := gm.Operation(state, "softwareReleased")
		if err != nil {
			t.Fatal(err)
		}
		of := func(key string) any {
			return matchers.FromProviderState(op.Expression("{"+key+"}"), op.Params[key])
		}
		body, err := json.Marshal(map[string]any{"repoId": of("repoId"), "projectId": of("projectId"), "repoName": of("repoName"),
			"application": of("application"), "version": of("version"), "priority": requests.DefaultPriority, "deployHold": false,
			"releaseRequestQualifiedId": "contract-app-rr-1", "idempotencyKey": of("idempotencyKey")})
		if err != nil {
			t.Fatal(err)
		}
		return contracts.GoldenRow{Trigger: contracts.OnSchedule("requests.Service.ReleasePass"), State: state, OperationID: "softwareReleased",
			Variant: "again", Client: client, Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return (&deployments.Client{BaseURL: base, HTTP: http.DefaultClient}).Deploy(ctx, requests.Redeployment{
					RepoID: op.Params["repoId"], ProjectID: op.Params["projectId"], RepoName: op.Params["repoName"], Application: op.Params["application"],
					Version: op.Params["version"], Priority: requests.DefaultPriority, RequestQualifiedID: "contract-app-rr-1",
					IdempotencyKey: op.Params["idempotencyKey"]})
			}}
	}
	return gm.Pact(t, "qits-release-service", nil,
		deploy(),
		row("a host another application claims", "refused", "qits", 1),
		row("a host another application claims", "refused without the project", "", 1),
		row("a host no application claims", "passed", "qits", 0),
		deploymentRequestsRow(contracts.OnOperation("getReleaseRequestPipelines"), "pipeline"),
		deploymentRequestsRow(contracts.OnSchedule("requests.Service.ReleasePass"), "live red"))
}

// artifactsPact is this service's calls to qits-artifacts-goservice: the
// automation publish step's ci-baselines blob store, and the calls of
// artifacts_pact_test.go (the publish step's registry, the changelogs
// and the image pins, qits-4217).
func artifactsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, artifactsgoldenmasters.FS, "qits-artifacts-goservice")
	rows := append(artifactsBaselineRows(t), publishRows(t, gm)...)
	rows = append(rows, deployedPactsRows()...)
	rows = append(rows, changelogsRows()...)
	rows = append(rows, imagePinsRows()...)
	rows = append(rows, holdingsRows()...)
	p := gm.Pact(t, "qits-release-service", nil, rows...)
	p.Rows = append(p.Rows, storedDocsRow())
	return p
}

// artifactsBaselineRows are the automation publish step's calls to
// qits-artifacts-goservice's ci-baselines blob store (HEAD before upload, and
// POST when absent).
func artifactsBaselineRows(t *testing.T) []contracts.GoldenRow {
	const client = "internal/automations.BaselineStore.do"
	trigger := contracts.OnSchedule("automations.PublishMain")
	return []contracts.GoldenRow{
		{
			Trigger: trigger, State: "a ci-baselines repository holding a blob",
			OperationID: "headBlob", Variant: "stored", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				present, err := automations.NewBaselineStore(base, "ci-run-token", "qits-platform-access-monorepo", http.DefaultClient).
					Has(ctx, op.Params["id"])
				if err == nil && !present {
					err = errors.New("expected blob to be stored")
				}
				return err
			},
		},
		{
			Trigger: trigger, State: "a ci-baselines repository without the blob",
			OperationID: "headBlob", Variant: "missing", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				present, err := automations.NewBaselineStore(base, "ci-run-token", op.Params["repositoryName"], http.DefaultClient).
					Has(ctx, op.Params["id"])
				if err == nil && present {
					err = errors.New("expected blob to be missing")
				}
				return err
			},
		},
		{
			Trigger: trigger, State: "a ci-baselines repository without the blob",
			OperationID: "uploadBlob", Client: client,
			RequestHeaders: map[string]string{
				"X-Artifacts-Meta-git.repository.name": "{repositoryName}",
				"X-Artifacts-Meta-qits.path":           "{path}",
			},
			Consumes: []string{"id"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				tmp := filepath.Join(t.TempDir(), "blob")
				if err := os.WriteFile(tmp, op.BinaryBody, 0o600); err != nil {
					return err
				}
				return automations.NewBaselineStore(base, "ci-run-token", op.Params["repositoryName"], http.DefaultClient).
					Upload(ctx, automations.StagedBaseline{
						Path:      op.Params["path"],
						SHA256:    op.Params["id"],
						Size:      int64(len(op.BinaryBody)),
						MediaType: op.ContentType,
						Copy:      tmp,
					})
			},
		},
	}
}

// projectsClient is the call site of the calls to qits-projects' work API.
const projectsClient = "internal/projects.Client.do"

// projectsPact is this service's calls to qits-projects, from its golden
// masters: the projects by name, and of the work API (qits-3639) the MAINTENANCE ticket of a review thread no
// agent could be told about, and a later comment on it. The ticket's body is
// the one this service sends; the project comes from the provider state.
func projectsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	on := func(base string) *projects.Client { return &projects.Client{BaseURL: base, HTTP: http.DefaultClient} }
	trigger := contracts.OnEvent(requests.NameThreadUnattended)
	const state = "a project exists"
	op, err := gm.Operation(state, "createWork")
	if err != nil {
		t.Fatal(err)
	}
	ticket := func(project string) projects.Ticket {
		return projects.Ticket{Archetype: "TICKET", Project: project, TicketType: "MAINTENANCE",
			Title:       "Review thread on ci-rr-1 reaches no agent (thread 0193b2c4-0000-7000-8000-000000000001)",
			Impetus:     "tok-workspace-agent-1 commented on review thread 0193b2c4-0000-7000-8000-000000000001 of release request ci-rr-1, and no agent behind the anchored branches could be told.",
			Description: "Release request ci-rr-1 has an unresolved review thread.\n\n> Is this right?"}
	}
	t0 := ticket(op.Params["projectId"])
	body, err := json.Marshal(map[string]any{"archetype": t0.Archetype,
		"project":    matchers.FromProviderState(op.Expression("{projectId}"), op.Params["projectId"]),
		"ticketType": t0.TicketType, "title": t0.Title, "impetus": t0.Impetus, "description": t0.Description})
	if err != nil {
		t.Fatal(err)
	}
	comment := "tok-workspace-agent-1 commented on review thread 0193b2c4-0000-7000-8000-000000000001 of ci-rr-1.\n\n> Still open?"
	commentBody, _ := json.Marshal(map[string]string{"body": comment})
	return gm.Pact(t, "qits-release-service", nil,
		// A project named by its name (requests.ResolveProject).
		contracts.GoldenRow{Trigger: contracts.OnOperation("listProjectReleaseRequests"), State: "two projects exist", OperationID: "listProjects", Client: projectsClient,
			// The id: check lockfile origins knows the project qits by it (qits-5177).
			Consumes: []string{"entries[].project.id", "entries[].project.slug", "entries[].project.name"}, AnyLength: []string{"entries"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				all, err := on(base).Projects(ctx)
				if err == nil && (len(all) == 0 || all[0].Slug == "" || all[0].Name == "") {
					err = fmt.Errorf("no project with a slug and a name: %v", all)
				}
				return err
			}},
		// The one read of a project's id: the claims and the leases name a project by it (qits-4962).
		contracts.GoldenRow{Trigger: contracts.OnOperation("createReleaseRequest"), State: "two projects exist", OperationID: "listProjects",
			Variant: "(the UUID for a token and a lease)", Client: projectsClient,
			Consumes: []string{"entries[].project.id", "entries[].project.slug"}, AnyLength: []string{"entries"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				id, err := on(base).ProjectID(ctx, "qits-00000001")
				if err == nil && id != op.Params["projectId"] {
					err = fmt.Errorf("the project's id reads %q", id)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "createWork", Client: projectsClient,
			Consumes: []string{"qualifiedId"}, Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).CreateTicket(ctx, ticket(op.Params["projectId"]))
				return err
			}},
		contracts.GoldenRow{Trigger: trigger, State: "a ticket with a comment", OperationID: "addWorkComment", Client: projectsClient,
			Body: commentBody, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return on(base).Comment(ctx, op.Params["qualifiedId"], comment)
			}},
		// Whether the ticket of a flaky test is still open (qits-4741).
		contracts.GoldenRow{Trigger: contracts.OnSchedule("checkout.Service.FlakyPass"), State: "an implementing ticket", OperationID: "getWork", Client: projectsClient,
			Consumes: []string{"status"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Status(ctx, op.Params["qualifiedId"])
				return err
			}},
	)
}

// systemCalls are the qits-system calls of internal/system, made through
// qits-system-golib's leases client.
var systemCalls = []leasepact.Call{
	leasepact.HoldWorkVolume, leasepact.PurgeWorkVolume, leasepact.CreateLease, leasepact.ListLeases,
	leasepact.GetLease, leasepact.EndLease, leasepact.LeaseLogPage,
	// The pipeline's containers (internal/target/systemtarget, qits-3601);
	// their steps run through the step daemon, not qits-system (qits-5338).
	leasepact.ResizeLeaseMemory, leasepact.PutReleasePreparer, leasepact.GetReleasePreparer,
	// The node's shared builder for a build in a request's container (qits-5338).
	leasepact.BeginLeaseImageBuild, leasepact.EndLeaseImageBuild,
	// The targets' names of the project-wide step reads (qits-3953).
	leasepact.ListTargets,
	// The room of each node, which a request waiting on a full node moves
	// by (qits-3964).
	leasepact.TargetCapacity,
}

// systemPact is this service's calls to qits-system (internal/system), one
// row per call and state, each binding the fields the checkout reads. The
// driver's pass (internal/checkout) makes every one of them.
func systemPact(t *testing.T) contracts.ConsumerPact {
	pass := contracts.OnSchedule("checkout.Service.Pass")
	const exited = leasepact.ExitedReleaseLease
	p := leasepact.Pact(t, systemgoldenmasters.FS,
		// A request's volume, held when it opens; held again is no error.
		leasepact.Row{Trigger: pass, State: leasepact.TargetOfferingReleaseMemory, Call: leasepact.HoldWorkVolume, Variant: "new",
			Reads: []string{"workKey", "targetName", "volumeName"}},
		leasepact.Row{Trigger: pass, State: leasepact.HeldReleaseWorkVolume, Call: leasepact.HoldWorkVolume, Variant: "held",
			Reads: []string{"workKey", "targetName", "volumeName"}},
		// Released when the request ends; the answer is not read.
		leasepact.Row{Trigger: pass, State: leasepact.HeldReleaseWorkVolume, Call: leasepact.PurgeWorkVolume, Reads: []string{}},
		// A step's lease, and the live lease of an owner ref whose create answer was lost.
		leasepact.Row{Trigger: pass, State: leasepact.QueuedReleaseLease, Call: leasepact.CreateLease,
			Reads: []string{"id", "ownerRef", "state"}},
		// The same list finds the leases this service left (the sweep, and a
		// volume that goes): their work key and slot say they are its steps'.
		leasepact.Row{Trigger: pass, State: leasepact.QueuedReleaseLease, Call: leasepact.ListLeases,
			Reads: []string{"$[*].id", "$[*].ownerRef", "$[*].state", "$[*].workKey", "$[*].slotType"}},
		// A step's lease, followed to its verdict.
		leasepact.Row{Trigger: pass, State: leasepact.QueuedReleaseLease, Call: leasepact.GetLease, Variant: "queued",
			Reads: []string{"id", "ownerRef", "state", "detail"}},
		leasepact.Row{Trigger: pass, State: leasepact.RunningReleaseLease, Call: leasepact.GetLease, Variant: "running",
			Reads: []string{"id", "ownerRef", "state", "targetId"}},
		leasepact.Row{Trigger: pass, State: exited, Call: leasepact.GetLease, Variant: "exited",
			Reads: []string{"id", "ownerRef", "state", "targetId", "exitCode", "oomKilled"}},
		// A failed step's log, read before its lease ends; and a page the
		// step-log read API answers.
		leasepact.Row{Trigger: pass, State: exited, Call: leasepact.LeaseLogPage},
		leasepact.Row{Trigger: contracts.OnOperation("getReleaseRequestStepLog"), State: exited, Call: leasepact.LeaseLogPage},
		// A superseded step's lease, and an exited one once read; only the id and state are read.
		leasepact.Row{Trigger: pass, State: leasepact.RunningReleaseLease, Call: leasepact.EndLease, Variant: "superseded",
			Reason: "superseded: a newer move of its worktree", Reads: []string{"id", "state"}},
		leasepact.Row{Trigger: pass, State: exited, Call: leasepact.EndLease, Variant: "exited",
			Reason: "the step exited; its verdict is read", Reads: []string{"id", "state"}},
		// The pipeline's containers: the preparer and the request's lease,
		// resized in place for each step (qits-3950). The steps themselves
		// run through each container's step daemon (qits-5338).
		leasepact.Row{Trigger: pass, State: leasepact.RunningReleaseLease, Call: leasepact.ResizeLeaseMemory,
			Reads: []string{"id", "state", "releaseMemory"}},
		// An image build asks for its node's shared builder before its step is
		// offered to the step daemon, and says when it is over (qits-5338).
		leasepact.Row{Trigger: pass, State: "a running release lease on a target with a shared builder", Call: leasepact.BeginLeaseImageBuild,
			Reads: []string{"address"}},
		leasepact.Row{Trigger: pass, State: "a running release lease on a target whose shared builder cannot be had", Call: leasepact.BeginLeaseImageBuild,
			Variant: "own", Reads: []string{"detail"}},
		leasepact.Row{Trigger: pass, State: "a running release lease on a target that takes no image build now", Call: leasepact.BeginLeaseImageBuild,
			Variant: "refused"},
		leasepact.Row{Trigger: pass, State: "a running release lease on a target without a shared builder", Call: leasepact.BeginLeaseImageBuild,
			Variant: "unsupported"},
		leasepact.Row{Trigger: contracts.OnSchedule("daemontarget.Target.RunBuildEnds"), State: "a running release lease on a target with a shared builder",
			Call: leasepact.EndLeaseImageBuild, Reads: []string{}},
		leasepact.Row{Trigger: pass, State: leasepact.StandingReleasePreparer, Call: leasepact.PutReleasePreparer,
			Reads: []string{"ownerApp", "specHash", "leases[].id", "leases[].targetId", "leases[].state"}},
		leasepact.Row{Trigger: pass, State: leasepact.StandingReleasePreparer, Call: leasepact.GetReleasePreparer,
			Reads: []string{"ownerApp", "specHash", "leases[].id", "leases[].targetId", "leases[].pinTargetName", "leases[].state"}},
		// The preparers' read answers each one's lease: its memory and start,
		// never its spec (qits-4253). Its limit and what it waits for are read
		// too, but null in the recorded lease, which the Go kit cannot bind.
		leasepact.Row{Trigger: contracts.OnOperation("getReleasePreparers"), State: leasepact.StandingReleasePreparer, Call: leasepact.GetReleasePreparer,
			Reads: []string{"leases[].id", "leases[].targetId", "leases[].pinTargetName", "leases[].state", "leases[].releaseMemory", "leases[].startedAt"}},
		leasepact.Row{Trigger: contracts.OnOperation("getReleasePreparers"), State: leasepact.DeclaredTarget, Call: leasepact.ListTargets,
			Reads: []string{"$[*].id", "$[*].name"}},
		// A request's own container mounts its git store read-only
		// (qits-3510).
		leasepact.Row{Trigger: pass, State: leasepact.RunningReleaseLeaseWithReadOnlyGitStore, Call: leasepact.CreateLease,
			Variant: "isolated", Reads: []string{"id", "ownerRef", "state"}},
		// The project-wide step reads name each step's target (qits-3953).
		leasepact.Row{Trigger: contracts.OnOperation("listProjectReleaseSteps"), State: leasepact.DeclaredTarget, Call: leasepact.ListTargets,
			Reads: []string{"$[*].id", "$[*].name"}},
		// A request waiting on a full node moves to one with room (qits-3964),
		// and a free place (qits-4022).
		leasepact.Row{Trigger: pass, State: leasepact.RunningReleaseLease, Call: leasepact.TargetCapacity,
			Reads: []string{"targets[].name", "targets[].grantable", "targets[].detail"}},
		leasepact.Row{Trigger: pass, State: "a target with a release lease", Call: leasepact.ListTargets,
			Variant: "places", Reads: []string{"$[*].id", "$[*].name", "$[*].connected", "$[*].connectedSince", "$[*].quarantined", "$[*].maintenance.active", "$[*].releaseMemory.requestsFree"}},
		// Which node a name is, when it is switched on for an image builder (qits-5760).
		leasepact.Row{Trigger: contracts.OnOperation("putImageBuilder"), State: leasepact.DeclaredTarget, Call: leasepact.ListTargets,
			Reads: []string{"$[*].id", "$[*].name"}},
		// Which nodes take release requests, and how many (qits-5764).
		leasepact.Row{Trigger: contracts.OnOperation("listReleaseNodes"), State: "a target with a release lease", Call: leasepact.ListTargets,
			Variant: "nodes", Reads: []string{"$[*].id", "$[*].name", "$[*].connected", "$[*].quarantined", "$[*].maintenance.active",
				"$[*].releaseMemory.requestsAtOnce", "$[*].releaseMemory.provisioned", "$[*].releaseMemory.requestsFree"}},
		// The request reads say where each request runs (qits-3961): its
		// node by name, and its container's lease, state and memory, from
		// one list of this service's leases.
		leasepact.Row{Trigger: contracts.OnOperation("listProjectReleaseRequests"), State: leasepact.DeclaredTarget, Call: leasepact.ListTargets,
			Variant: "placement", Reads: []string{"$[*].id", "$[*].name"}},
		leasepact.Row{Trigger: contracts.OnOperation("listProjectReleaseRequests"), State: leasepact.RunningReleaseLease, Call: leasepact.ListLeases,
			Reads: []string{"$[*].id", "$[*].state", "$[*].workKey", "$[*].slotType", "$[*].targetId", "$[*].releaseMemory"}},
	)
	p.Provider = "qits-system-goservice"
	return p
}

// githostPact is this service's calls to the githost (internal/githost), one
// row per call and recorded answer it reads.
//
// Not pacted: getCommitFileDiff (…/changes/diff), because the githost
// recorded it only without a parent, and this service always sends the
// fold's base as parent. A pact without a recording would bind nothing the
// githost has promised. Nor getRaw (…/raw), the output check's read of a
// fold file the truncated changes listing does not hold (qits-3764): the
// githost recorded it only for an image, with no body to bind;
// internal/githost's own tests pin its path, query, 404 and cap.
func githostPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	const client = "internal/githost.Client.do"
	on := func(base string) *githost.Client { return &githost.Client{BaseURL: base, HTTP: http.DefaultClient} }
	open := contracts.OnOperation("createReleaseRequest")
	fold := contracts.OnEvent(requests.NamePublishCommit)
	expect := func(err error, want error) error {
		if !errors.Is(err, want) {
			return fmt.Errorf("got %v, want %v", err, want)
		}
		return nil
	}
	// merge is the fold's merge as the fold asks it: main first, then the
	// branch, rebuilt from the sources onto the state's target, which the
	// fold read standing at the state's targetSha (qits-3586).
	merge := func(op contracts.Operation) githost.Merge {
		return githost.Merge{
			Target: op.Params["target"], Sources: []string{"refs/heads/main", "refs/heads/" + op.Params["source"]},
			Message: "Release request c-rr-1: " + op.Params["source"], Author: githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"},
			ProjectID: op.Params["projectId"], RepoName: op.Params["repoName"], VersionPins: true, GitlinkPins: true, Rebuild: true,
			ExpectedTargetSha: op.Params["targetSha"],
		}
	}
	mergeRow := func(state string, consumes, exact []string, check func(githost.MergeResult, error) error) contracts.GoldenRow {
		op, err := gm.Operation(state, "mergeBranches")
		if err != nil {
			t.Fatal(err)
		}
		// The target sha comes from the provider state, as in the recording:
		// the state builds a new repository, so the recorded commit is not in it.
		raw, _ := json.Marshal(merge(op))
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		fields["expectedTargetSha"] = matchers.FromProviderState(op.Expression("{targetSha}"), op.Params["targetSha"])
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return contracts.GoldenRow{
			Trigger: fold, State: state, OperationID: "mergeBranches", Client: client, Consumes: consumes, Exact: exact,
			Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return check(on(base).Merge(ctx, op.Params["repositoryId"], merge(op)))
			},
		}
	}
	wrapper := "a wrapper repository moving a submodule"
	commit := []string{"commits[].hash", "commits[].shortHash", "commits[].author", "commits[].email", "commits[].date",
		"commits[].message", "commits[].files", "commits[].parents"}
	change := []string{"files[].path", "files[].changeType", "files[].oldMode", "files[].newMode", "files[].oldSha", "files[].newSha"}
	return gm.Pact(t, "qits-release-service", nil,
		contracts.GoldenRow{
			Trigger: open, State: "a project with repository rows", OperationID: "getRepositoryRecord", Client: client,
			Consumes: []string{"repository.id", "repository.projectSlug", "repository.name",
				"repository.mainBranch", "repository.archetype", "repository.shortSlug", "repository.archived"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := on(base).Repository(ctx, op.Params["repositoryId"])
				if err == nil && (r.ShortSlug == nil || r.Name == nil) {
					err = errors.New("no short slug or name")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The fields every recorded row fills: the second row has no name,
			// which the Go kit cannot bind yet. The names, former ones too,
			// tell check lockfile origins a repository of another project
			// (qits-5177); the second row has none.
			Trigger: open, State: "a project with repository rows", OperationID: "listProjectRepositoryRecords", Client: client,
			Consumes:  []string{"repositories[].id", "repositories[].projectSlug", "repositories[].archetype", "repositories[].names"},
			AnyLength: []string{"repositories[].names"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				rows, err := on(base).ProjectRepositories(ctx, op.Params["projectId"])
				if err == nil && len(rows) == 0 {
					err = errors.New("no repository")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: open, State: "a repository with files on main", OperationID: "getRepositoryFile", Client: client,
			Consumes: []string{"binary", "content", "size"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).File(ctx, op.Params["repositoryId"], op.Params["rev"], op.Params["path"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: open, State: "a repository missing the requested path", OperationID: "getRepositoryFile", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).File(ctx, op.Params["repositoryId"], op.Params["rev"], op.Params["path"])
				return expect(err, githost.ErrNotFound)
			},
		},
		contracts.GoldenRow{
			// The pact parity check's counterpart: its newest release tag.
			Trigger: contracts.OnSchedule("checkout.Service.Pass"), State: "a repository with the release tag", OperationID: "listTags",
			Client: client, Consumes: []string{"tags[].name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				tags, err := on(base).Tags(ctx, op.Params["repositoryId"])
				if err == nil && len(tags) == 0 {
					err = errors.New("no tag")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The parity report's attribution (qits-3721): the commit that
			// added each operation of a pact file, and its tickets.
			Trigger: contracts.OnSchedule("checkout.Service.Pass"), State: "a repository with a pact file history",
			OperationID: "findIntroductions", Client: client,
			Consumes: []string{"introductions[].operationId", "introductions[].hash", "introductions[].shortHash",
				"introductions[].subject", "introductions[].authorName", "introductions[].date", "introductions[].qualifiedIds"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base).Introductions(ctx, op.Params["repositoryId"], op.Params["rev"], op.Params["path"])
				if err == nil && (len(got.Introductions) == 0 || got.Introductions[0].Hash == "") {
					err = errors.New("no introduction")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The estate pins: each sibling's newest release and its commit.
			Trigger: contracts.OnSchedule("automations.Service.Pass"), State: "a repository with the release tag", OperationID: "listTags",
			Client: client, Consumes: []string{"tags[].name", "tags[].commitSha"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				tags, err := on(base).TagList(ctx, op.Params["repositoryId"])
				if err == nil && (len(tags) == 0 || tags[0].CommitSha == "") {
					err = errors.New("no tag with its commit")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The automations' applicability: the fold's files.
			Trigger: contracts.OnSchedule("automations.Service.Pass"), State: "a repository with files on main",
			OperationID: "getRepositoryTree", Client: client, Consumes: []string{"paths"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				paths, err := on(base).Tree(ctx, op.Params["repositoryId"], op.Params["rev"])
				if err == nil && len(paths) == 0 {
					err = errors.New("no path")
				}
				return err
			},
		},
		releaseCommitRow(t, gm, client, on, "a repository with files on main", nil),
		releaseCommitRow(t, gm, client, on, "a repository whose main moved on", githost.ErrRefMoved),
		tagRow(t, gm, client, on, "a repository with files on main", nil),
		tagRow(t, gm, client, on, "a repository with the release tag", githost.ErrTagExists),
		contracts.GoldenRow{
			// An ended request's refs: its fold and its automations' branches.
			Trigger: contracts.OnSchedule("requests.Service.DeleteEndedRefs"), State: "a repository with a side branch",
			OperationID: "deleteBranch", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return on(base).DeleteBranch(ctx, op.Params["repositoryId"], op.Params["branch"], op.Params["projectId"], op.Params["repoName"])
			},
		},
		contracts.GoldenRow{
			// A ref that is not there counts as deleted.
			Trigger: contracts.OnSchedule("requests.Service.DeleteEndedRefs"), State: "a repository without the given branch",
			OperationID: "deleteBranch", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return on(base).DeleteBranch(ctx, op.Params["repositoryId"], op.Params["branch"], op.Params["projectId"], op.Params["repoName"])
			},
		},
		contracts.GoldenRow{
			// The base of a fold whose heads name no commit for main.
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: "a repository with a side branch",
			OperationID: "getBranch", Client: client, Consumes: []string{"sha"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Branch(ctx, op.Params["repositoryId"], op.Params["branch"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: "a repository without the given branch",
			OperationID: "getBranch", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Branch(ctx, op.Params["repositoryId"], op.Params["branch"])
				return expect(err, githost.ErrNotFound)
			},
		},
		contracts.GoldenRow{
			// Whether a deleted branch was given up: its last commit is kept. The
			// recording asks about main, this service about the ref that keeps it.
			Trigger: contracts.OnEvent(requests.NameDeleteBranch), State: "a repository whose main contains a commit",
			OperationID: "containsCommit", Client: client, Consumes: []string{"contains"}, Exact: []string{"contains"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				kept, err := on(base).Contains(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["in"])
				if err == nil && !kept {
					err = errors.New("the commit does not read as kept")
				}
				return err
			},
		},
		mergeRow("a repository with a branch to fold", []string{"outcome", "sha", "parents", "skipped"}, []string{"outcome"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.Merged {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		mergeRow("a repository with a branch that conflicts with main", []string{"error", "target", "conflicts[].path",
			"conflicts[].head", "conflicts[].headSha", "conflicts[].reason", "conflicts[].kind", "conflicts[].base",
			"conflicts[].ours", "conflicts[].theirs"}, []string{"error"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.Conflicted {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		mergeRow("a repository without the branch to fold", []string{"error", "detail"}, []string{"error"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.MissingSource {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		// The fold target moved past the sha the fold read: the fold reads it
		// again and folds again (requests.Service.mergeAt).
		mergeRow("a repository whose fold target moved on", []string{"error"}, []string{"error"},
			func(_ githost.MergeResult, err error) error { return expect(err, githost.ErrRefMoved) }),
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestCommits"), State: wrapper, OperationID: "listBranchCommits",
			Client: client, Consumes: append(commit, "truncated"),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Log(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: wrapper, OperationID: "listCommitChanges",
			Client: client, Consumes: append(change, "truncated", "total"),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Changes(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestSubmoduleChanges"), State: wrapper, OperationID: "getSubmoduleChanges",
			Client: client,
			// An added file has no old side, which the Go kit cannot bind yet:
			// the files' fields every recorded element fills.
			Consumes: append([]string{"path", "repositoryName", "name", "oldSha", "newSha", "truncated",
				"files[].path", "files[].changeType", "files[].newMode", "files[].newSha"}, commit...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Submodule(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"], op.Params["path"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestSubmoduleChangeDiff"), State: wrapper, OperationID: "getSubmoduleFileDiff",
			Client: client, Consumes: []string{"path", "changeType", "diff", "truncated"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).SubmoduleDiff(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"], op.Params["path"], op.Params["file"])
				return err
			},
		},
	)
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	systemLib := leasepact.Library(systemCalls...)
	systemLib.Provider = "qits-system-goservice"
	contracts.Libraries = append(contracts.Libraries, systemLib)
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t), Report: contracts.ExcludedCallsFile, Excluded: map[string]string{
		// Released poms (the BOMs a Maven module imports, qits-3888), read
		// over the Maven repository layout from qits-artifacts' hosted
		// repository and qits-mirror's Central cache: a wire protocol whose
		// client is Maven, with no golden masters. internal/mavenpoms' own
		// tests pin the paths, the order, the 404 and the retry.
		"internal/mavenpoms.Client.read": "the Maven repository layout is a wire protocol with no golden masters",
		// The live stream has no golden master a pact could be held against. What it says
		// only saves reads, each of which has its row; live_test.go pins how it is read.
		"live.Listen": "a live stream has no golden master, and nothing depends on it: what it does not say is read",
		// The report step uploads to this service itself (qits-5225); the
		// golden master of putStepReport is the contract, and the round trip
		// is internal/api's TestAReportGoesFromTheStepToTheStore.
		"internal/reports.put": "the tool half of this binary calls this service itself",
	}})
}

// idpTokensClient is the call site of the calls to qits-idp's tokens API.
const idpTokensClient = "internal/idptokens.Client.do"

// tokensOf is the client the state's Basic credential names, against base.
func tokensOf(base string, op contracts.Operation) (*idptokens.Client, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(op.Params["authorization"], "Basic "))
	id, secret, ok := strings.Cut(string(raw), ":")
	if err != nil || !ok {
		return nil, fmt.Errorf("the state's authorization is no Basic credential")
	}
	return idptokens.New(base+"/idp", id, secret), nil
}

// idpTokensPact is this service's calls to qits-idp's tokens API, from its
// golden masters: each checkout step's own token (qits-3376), deleted when
// the step's lease ends, and the sweep's listing of the tokens left over.
// The commission's body is the one this service sends.
func idpTokensPact(t *testing.T) contracts.ConsumerPact {
	idp := contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service")
	auth := map[string]string{"Authorization": "{authorization}"}
	claims := map[string]string{"project": "00000000-0000-4000-8000-000000000001", "repository": "00000000-0000-4000-8000-000000000002"}
	body, err := json.Marshal(map[string]any{"contextKind": checkout.CredentialKind, "contextId": "rel-qx-rr-1-step-1-1", "claims": claims,
		"gitRefs": []string{}, "expiresIn": 2700})
	if err != nil {
		t.Fatal(err)
	}
	// A fetch-only step's token (qits-3509): repo-read, exactly the project
	// and repository claims, no git refs, at most 2 hours.
	readBody, err := json.Marshal(map[string]any{"contextKind": checkout.ReadCredentialKind, "contextId": "rel-qx-rr-1-step-1-1", "claims": claims,
		"gitRefs": []string{}, "expiresIn": 2700})
	if err != nil {
		t.Fatal(err)
	}
	pass := contracts.OnSchedule("checkout.Service.Pass")
	deleted := func(state, variant string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: pass, State: state, OperationID: "deleteToken", Variant: variant,
			Client: idpTokensClient, RequestHeaders: auth,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := tokensOf(base, op)
				if err == nil && !c.Delete(ctx, op.Params["tokenId"]) {
					err = fmt.Errorf("the token is not gone")
				}
				return err
			}}
	}
	return idp.Pact(t, "qits-release-service", nil,
		contracts.GoldenRow{Trigger: pass, State: "a service client with the system role",
			OperationID: "commissionToken", Client: idpTokensClient, RequestHeaders: auth, Body: body, BodyType: "application/json",
			Consumes: []string{"tokenId", "token", "subject"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := tokensOf(base, op)
				if err != nil {
					return err
				}
				_, err = c.Commission(ctx, checkout.CredentialKind, "rel-qx-rr-1-step-1-1", claims, []string{}, 45*time.Minute)
				return err
			}},
		contracts.GoldenRow{Trigger: pass, State: "a service client with the system role", Variant: "(repo-read)",
			OperationID: "commissionToken", Client: idpTokensClient, RequestHeaders: auth, Body: readBody, BodyType: "application/json",
			Consumes: []string{"tokenId", "token", "subject"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := tokensOf(base, op)
				if err != nil {
					return err
				}
				_, err = c.CommissionBound(ctx, checkout.ReadCredentialKind, "rel-qx-rr-1-step-1-1", claims, []string{}, 45*time.Minute)
				return err
			}},
		deleted("a commissioned token", ""),
		deleted("no commissioned token with the given id", "(gone)"),
		contracts.GoldenRow{Trigger: pass, State: "a commissioned token", OperationID: "listTokens",
			Client: idpTokensClient, RequestHeaders: auth,
			Consumes: []string{"$[*].tokenId", "$[*].contextKind", "$[*].contextId", "$[*].createdAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := tokensOf(base, op)
				if err != nil {
					return err
				}
				live, ok := c.List(ctx)
				if !ok || len(live) != 1 || live[0].TokenID != op.Params["tokenId"] {
					return fmt.Errorf("the listing reads %+v, %v", live, ok)
				}
				return nil
			}},
	)
}

// releaseCommitRow is the release commit (requests.Service.ReleasePass):
// the stamped manifests onto a branch, guarded by the main the release read:
// parent and expectedOld are the state's sha, as in the recording. want is
// the error a main that moved on answers (409 ref-moved); nil, the commit.
func releaseCommitRow(t *testing.T, gm *contracts.GoldenMasters, client string, on func(string) *githost.Client, state string, want error) contracts.GoldenRow {
	op, err := gm.Operation(state, "commitFiles")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(op contracts.Operation) githost.CommitFiles {
		return githost.CommitFiles{Ref: "refs/heads/main", Message: "release(2026.101.120000): stamp the version",
			Files:  map[string]string{"pom.xml": "<project>\n  <version>2026.101.120000</version>\n</project>\n"},
			Author: githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}, ProjectID: op.Params["projectId"], RepoName: op.Params["repoName"],
			Parent: op.Params["sha"], ExpectedOld: op.Params["sha"],
		}
	}
	// The sha comes from the provider state, as in the recording: the state
	// builds a new repository, so the recorded commit is not in it.
	sha := matchers.FromProviderState(op.Expression("{sha}"), op.Params["sha"])
	c0 := commit(op)
	body, err := json.Marshal(map[string]any{"ref": c0.Ref, "message": c0.Message, "files": c0.Files, "author": c0.Author,
		"projectId": c0.ProjectID, "repoName": c0.RepoName, "parent": sha, "expectedOld": sha})
	if err != nil {
		t.Fatal(err)
	}
	consumes, exact := []string{"sha", "parent"}, []string(nil)
	if want != nil {
		consumes, exact = []string{"error"}, []string{"error"}
	}
	return contracts.GoldenRow{
		Trigger: contracts.OnSchedule("requests.Service.ReleasePass"), State: state, OperationID: "commitFiles", Client: client,
		Consumes: consumes, Exact: exact, Body: body, BodyType: "application/json",
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			_, err := on(base).Commit(ctx, op.Params["repositoryId"], commit(op))
			if want != nil && !errors.Is(err, want) {
				return fmt.Errorf("got %v, want %v", err, want)
			} else if want != nil {
				return nil
			}
			return err
		},
	}
}

// tagRow is the release tag; want is the error a taken name answers.
func tagRow(t *testing.T, gm *contracts.GoldenMasters, client string, on func(string) *githost.Client, state string, want error) contracts.GoldenRow {
	op, err := gm.Operation(state, "createTag")
	if err != nil {
		t.Fatal(err)
	}
	tag := func(op contracts.Operation) githost.NewTag {
		return githost.NewTag{Name: "2026.101.120000", SHA: op.Params["sha"], Message: "release 2026.101.120000",
			Author: githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}, ProjectID: op.Params["projectId"], RepoName: op.Params["repoName"]}
	}
	// The sha, project and name come from the provider state, as in the
	// recording: the state builds a new repository, so the recorded commit
	// is not in it.
	fromState := func(param string) matchers.Matcher {
		return matchers.FromProviderState(op.Expression("{"+param+"}"), op.Params[param])
	}
	t0 := tag(op)
	body, err := json.Marshal(map[string]any{"name": t0.Name, "sha": fromState("sha"), "message": t0.Message, "author": t0.Author,
		"projectId": fromState("projectId"), "repoName": fromState("repoName")})
	if err != nil {
		t.Fatal(err)
	}
	consumes := []string{"object"}
	if want != nil {
		consumes = []string{"error"}
	}
	return contracts.GoldenRow{
		Trigger: contracts.OnSchedule("requests.Service.ReleasePass"), State: state, OperationID: "createTag", Client: client,
		Consumes: consumes, Body: body, BodyType: "application/json",
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			_, err := on(base).CreateTag(ctx, op.Params["repositoryId"], tag(op))
			if want != nil && errors.Is(err, want) {
				return nil
			}
			return err
		},
	}
}
