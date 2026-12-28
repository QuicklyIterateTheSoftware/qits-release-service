package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// closure answers each repository's downstream closure, all of it at depth 1.
type closure map[string][]string

func (c closure) Of(_ context.Context, repoID string) ([]string, error) {
	names, ok := c[repoID]
	if !ok {
		return nil, requests.ErrClosureUnknown
	}
	return names, nil
}

func (c closure) Direct(ctx context.Context, repoID string) ([]string, error) {
	return c.Of(ctx, repoID)
}

// The admin agent's names: its token's subject and its id.
const (
	foxSubject = "tok-workspace-admin-agent-fox"
	foxID      = "01a28fd8-0000-7000-8000-00000000f0c5"
)

// adminAgent is an ad-hoc admin agent's token of project (qits-5065): the kind
// workspace-admin, the agents' two roles and the group of its own client, and
// no credential_type.
func adminAgent(t *testing.T, env *testkit.Env, project string) client {
	return client{t, env, env.Idp.MintWith(t, map[string]any{"sub": foxSubject, "agent_id": foxID, "context_kind": "workspace-admin", "project": project},
		"qits:agent", "qits:admin-agent", "clients/"+foxSubject)}
}

// notAdmins are the callers of project that are no admin: an ordinary agent, a
// service, and an ordinary agent whose token would hold the admin agents' role.
func notAdmins(t *testing.T, env *testkit.Env, project string) map[string]client {
	agent := func(sub string, roles ...string) client {
		return client{t, env, env.Idp.MintWith(t, map[string]any{"sub": sub, "context_kind": "workspace", "project": project,
			"git_refs": []string{"refs/heads/ticket/qits-1"}}, append(roles, "qits:agent", "clients/"+sub)...)}
	}
	return map[string]client{
		"an ordinary agent":                       agent("tok-agent-hen"),
		"an ordinary agent with the admins' role": agent("tok-agent-owl", "qits:admin-agent"),
		"a service": {t, env, env.Idp.Mint(t, "qits:system")},
	}
}

// platformDesk is the platform's delivery desk, that of project p1.
func platformDesk(t *testing.T, env *testkit.Env) client {
	const sub = "tok-desk"
	return client{t, env, env.Idp.MintWith(t, map[string]any{"sub": sub, "context_kind": "desk-delivery", "project": "p1"},
		"qits:agent", "qits:desk", "qits:desk-admin", "clients/"+sub)}
}

// recorded counts everything a decision leaves on request id at sha.
type recorded struct{ approvals, waivers, overrides int }

func recordedOn(t *testing.T, env *testkit.Env, id, sha string) recorded {
	t.Helper()
	ctx, q := context.Background(), store.New(env.Deps.DB)
	approvals, err := q.ListApprovals(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	overrides, err := q.ListOverrides(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	out := recorded{approvals: len(approvals), overrides: len(overrides)}
	switch _, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: id, MergedSha: sha}); {
	case err == nil:
		out.waivers = 1
	case !errors.Is(err, pgx.ErrNoRows):
		t.Fatal(err)
	}
	return out
}

// An admin agent decides what a person with qits:admin decides (qits-5558), on
// a request of its own too, and is recorded as itself: through the role check,
// the handler and the service. An ordinary agent, a service and the delivery
// desk are answered as before.
func TestAnAdminAgentDecidesWhatAPersonDoes(t *testing.T) {
	const (
		decided   = `{"mergedSha":"%s"}`
		waived    = `{"foldSha":"%s","reason":"a known flake"}`
		stillOpen = "its open approval requirements are "
	)
	// setUp is the request decided on: what its branch changes, the
	// repository's release settings, whether its automation cli-tapes failed,
	// and whether an upstream request is in flight. Its build is green, or not
	// started while the upstream holds it.
	type setUp struct {
		files    []string
		settings string
		failed   bool
		upstream bool
	}
	manual, contract, tapes := setUp{settings: "manual-review: true\n"}, setUp{files: []string{"golden-masters/index.json"}}, setUp{files: []string{"tapes/golden/a.txt"}}
	open := func(t *testing.T, c setUp) (env *testkit.Env, id, sha string) {
		env = testkit.Start(t)
		ctx, q, s := context.Background(), store.New(env.Deps.DB), env.Deps.Requests
		s.Automations = requests.StoredAutomations{Service: s}
		env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
		if c.settings != "" {
			env.Githost.SetFile("r1", ".config/qits/release-requests.yml", c.settings)
		}
		if c.files != nil {
			env.Githost.PushFiles("r1", "ticket/qits-1", c.files...)
		} else {
			env.Githost.Push("r1", "ticket/qits-1")
		}
		opener := adminAgent(t, env, "p1") // the request is the admin agent's own
		start := func(repo, branch string) (id, sha string) {
			code, body := opener.do("POST", strings.Replace(base, "r1", repo, 1), `{"branch":"`+branch+`"}`)
			if code != http.StatusOK {
				t.Fatalf("open: %d %v", code, body)
			}
			return requestID(t, env, body), field(body, "request", "mergedSha").(string)
		}
		verdict := func(id, sha, state string) {
			if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: id, Sha: sha, State: state, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		if c.upstream {
			env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"})
			env.Githost.Push("r2", "ticket/qits-2")
			up, upSha := start("r2", "ticket/qits-2")
			s.Downstream = closure{"r2": {"qits-ci-service"}, "r1": {}}
			verdict(up, upSha, requests.VerdictRunning)
		}
		id, sha = start("r1", "ticket/qits-1")
		if _, err := q.InsertAutomationFold(ctx, store.InsertAutomationFoldParams{RequestID: id, Sha: sha, DecidedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if c.failed {
			if _, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: "a1", RequestID: id, Sha: sha, Kind: "cli-tapes",
				State: "FAILED", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		if !c.upstream { // an override comes before the build starts
			verdict(id, sha, requests.VerdictGreen)
		}
		if err := s.Evaluate(ctx, id); err != nil {
			t.Fatal(err)
		}
		return env, id, sha
	}

	for name, c := range map[string]struct {
		setUp
		path, body string
		// needs is the one requirement the request waits for; says is what the
		// others are refused with, "" where an ordinary agent decides too.
		says  string
		needs string
		// desk: the delivery desk decides too.
		desk bool
		left recorded
		made string // the state the decision leaves
	}{
		"approve a manual review": {setUp: manual, path: "/approve", body: decided, says: stillOpen + "manual-review",
			needs: "manual-review", left: recorded{approvals: 1}, made: requests.Ready},
		"decline a manual review": {setUp: manual, path: "/decline", body: decided, says: stillOpen + "manual-review",
			needs: "manual-review", left: recorded{approvals: 1}, made: requests.Rejected},
		"approve contract golden masters": {setUp: contract, path: "/approve", body: decided, says: stillOpen + "contract:qits-ci-service",
			needs: "contract:qits-ci-service", left: recorded{approvals: 1}, made: requests.Ready},
		"decline contract golden masters": {setUp: contract, path: "/decline", body: decided, says: stillOpen + "contract:qits-ci-service",
			needs: "contract:qits-ci-service", left: recorded{approvals: 1}, made: requests.Rejected},
		"waive the automations": {setUp: setUp{failed: true}, path: "/automations/waivers", body: waived, desk: true,
			says: "Only a person, an admin agent or the platform's delivery desk waives", left: recorded{waivers: 1}, made: requests.Ready},
		"override an upstream request": {setUp: setUp{upstream: true}, path: "/upstream-overrides", body: `{"upstreamRequestId":"lib-rr-1"}`, desk: true,
			says: "Only a person, an admin agent or the platform's delivery desk may make this decision", left: recorded{overrides: 1}, made: requests.Folded},
		"approve an automation's output": {setUp: tapes, path: "/approve", body: decided,
			needs: "automation:cli-tapes", left: recorded{approvals: 1}, made: requests.Ready},
	} {
		t.Run(name, func(t *testing.T) {
			env, id, sha := open(t, c.setUp)
			// waiting is what a reader sees of the request: its state, its
			// approval and the requirements still open.
			waiting := func(who client) []any {
				t.Helper()
				code, body := who.do("GET", base+"/"+id, "")
				if code != http.StatusOK {
					t.Fatalf("read: %d %v", code, body)
				}
				out := []any{field(body, "request", "state"), field(body, "request", "approvalState"), field(body, "request", "approvedBy")}
				reqs, _ := field(body, "request", "approvalRequirements").([]any)
				for _, r := range reqs {
					out = append(out, r.(map[string]any)["id"], r.(map[string]any)["satisfied"])
				}
				return out
			}
			send := func(who client) (int, map[string]any) {
				body := c.body
				if strings.Contains(body, "%s") {
					body = fmt.Sprintf(body, sha)
				}
				return who.do("POST", base+"/"+id+c.path, body)
			}
			agent := adminAgent(t, env, "p1")
			before := waiting(agent)
			if c.needs != "" && !reflect.DeepEqual(before, []any{requests.Folded, requests.ApprovalWaiting, nil, c.needs, false}) {
				t.Fatalf("the request does not wait for %s alone: %v", c.needs, before)
			}

			refused := map[string]client{}
			if c.says != "" {
				refused = notAdmins(t, env, "p1")
			}
			if !c.desk {
				refused["the delivery desk"] = platformDesk(t, env)
			}
			for name, who := range refused {
				code, body := send(who)
				message, _ := body["message"].(string)
				// A service is no approver at all.
				says := c.says
				if name == "a service" && c.left.approvals == 1 {
					says = "Only a verified approver"
				} else if name == "the delivery desk" || name == "an ordinary agent" && c.desk {
					says = "" // its roles do not open the door
				}
				if code != http.StatusForbidden || !strings.Contains(message, says) {
					t.Errorf("%s: %d %v", name, code, body)
				}
				if got := recordedOn(t, env, id, sha); got != (recorded{}) {
					t.Errorf("%s left %+v", name, got)
				}
				if after := waiting(agent); !reflect.DeepEqual(after, before) {
					t.Errorf("after the refusal of %s %v, before it %v", name, after, before)
				}
			}

			passes := func(name string, who client, actor string, agentID any, roles ...any) {
				t.Helper()
				if code, body := send(who); code != http.StatusOK || field(body, "request", "state") != c.made {
					t.Errorf("%s: %d %v", name, code, body)
				}
				if got := recordedOn(t, env, id, sha); got != c.left {
					t.Errorf("%s left %+v, want %+v", name, got, c.left)
				}
				if c.left.approvals == 1 {
					decidedBy(t, who, id, actor, agentID, roles...)
				}
				if c.left.waivers == 1 {
					waivedBy(t, who, id, actor, agentID)
				}
			}
			passes("the admin agent", agent, foxSubject, foxID, "admin-agent", "agent")

			// One of another project, as a person's admin sign-in, decides in every project.
			env, id, sha = open(t, c.setUp)
			passes("another project's admin agent", adminAgent(t, env, "p2"), foxSubject, foxID, "admin-agent", "agent@p2")

			env, id, sha = open(t, c.setUp)
			passes("the person", client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")},
				"alice", nil, "person")
		})
	}
}

// waivedBy checks that the automations gate of request id says who waived it:
// an admin agent as such, by its id, and a person by their name.
func waivedBy(t *testing.T, who client, id, actor string, agentID any) {
	t.Helper()
	if agentID != nil {
		actor = fmt.Sprintf("An admin agent (agent:%v)", agentID)
	}
	want := actor + " waived the automations for this fold."
	code, body := who.do("GET", base+"/"+id, "")
	gates, _ := field(body, "request", "qualityGates").([]any)
	for _, g := range gates {
		if g := g.(map[string]any); g["kind"] == "automations" {
			if g["detail"] != want {
				t.Errorf("the gate says %v, want %s", g["detail"], want)
			}
			return
		}
	}
	t.Errorf("no automations gate: %d %v", code, body)
}

// decidedBy checks that the one decision on request id is recorded as actor's, with roles alone.
func decidedBy(t *testing.T, who client, id, actor string, agentID any, roles ...any) {
	t.Helper()
	code, body := who.do("GET", base+"/"+id+"/approvals", "")
	list, _ := body["approvals"].([]any)
	if code != http.StatusOK || len(list) != 1 {
		t.Errorf("the decisions: %d %v", code, body)
		return
	}
	got := list[0].(map[string]any)
	if got["actor"] != actor || got["actorAgentId"] != agentID || !reflect.DeepEqual(got["roles"], roles) {
		t.Errorf("recorded as %v (%v) with the roles %v, want %s (%v), %v alone", got["actor"], got["actorAgentId"], got["roles"], actor, agentID, roles)
	}
}
