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

// adminAgent is an ad-hoc admin agent's token of project (qits-5065): the kind
// workspace-admin, the agents' two roles and the group of its own client, and
// no credential_type.
func adminAgent(t *testing.T, env *testkit.Env, project string) client {
	const sub = "tok-agent-fox"
	return client{t, env, env.Idp.MintWith(t, map[string]any{"sub": sub, "context_kind": "workspace-admin", "project": project},
		"qits:agent", "qits:admin-agent", "clients/"+sub)}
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

// An ad-hoc admin agent decides what an agent of the request's project does
// and nothing a person does, though its token holds qits:admin-agent: through
// the role check, the handler and the service. The person's own sign-in with
// the same request passes (qits-5065).
func TestAnAdminAgentDecidesNothingAPersonDoes(t *testing.T) {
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
		sys := client{t, env, env.Idp.Mint(t, "qits:system")}
		start := func(repo, branch string) (id, sha string) {
			code, body := sys.do("POST", strings.Replace(base, "r1", repo, 1), `{"branch":"`+branch+`"}`)
			if code != http.StatusOK {
				t.Fatalf("open: %d %v", code, body)
			}
			return field(body, "request", "id").(string), field(body, "request", "mergedSha").(string)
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
		// status and says are the admin agent's answer; needs is the one
		// requirement the request waits for, before it and after a refusal.
		status     int
		says       string
		needs      string
		agent      recorded
		person     recorded
		personMade string // the state the person's call leaves
	}{
		"approve a manual review": {setUp: manual, path: "/approve", body: decided, status: 403, says: stillOpen + "manual-review",
			needs: "manual-review", person: recorded{approvals: 1}, personMade: requests.Ready},
		"decline a manual review": {setUp: manual, path: "/decline", body: decided, status: 403, says: stillOpen + "manual-review",
			needs: "manual-review", person: recorded{approvals: 1}, personMade: requests.Rejected},
		"approve contract golden masters": {setUp: contract, path: "/approve", body: decided, status: 403, says: stillOpen + "contract:qits-ci-service",
			needs: "contract:qits-ci-service", person: recorded{approvals: 1}, personMade: requests.Ready},
		"decline contract golden masters": {setUp: contract, path: "/decline", body: decided, status: 403, says: stillOpen + "contract:qits-ci-service",
			needs: "contract:qits-ci-service", person: recorded{approvals: 1}, personMade: requests.Rejected},
		"waive the automations": {setUp: setUp{failed: true}, path: "/automations/waivers", body: waived, status: 403, says: "Only a person or the platform's delivery desk waives",
			person: recorded{waivers: 1}, personMade: requests.Ready},
		"override an upstream request": {setUp: setUp{upstream: true}, path: "/upstream-overrides", body: `{"upstreamRequestId":"lib-rr-1"}`, status: 403,
			says: "Only a person or the platform's delivery desk may make this decision", person: recorded{overrides: 1}, personMade: requests.Folded},
		"approve an automation's output": {setUp: tapes, path: "/approve", body: decided, status: 200,
			needs: "automation:cli-tapes", agent: recorded{approvals: 1}, person: recorded{approvals: 1}, personMade: requests.Ready},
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

			code, body := send(agent)
			message, _ := body["message"].(string)
			if code != c.status || !strings.Contains(message, c.says) {
				t.Errorf("the admin agent: %d %v", code, body)
			}
			if got := recordedOn(t, env, id, sha); got != c.agent {
				t.Errorf("the admin agent left %+v, want %+v", got, c.agent)
			}
			if c.status == http.StatusForbidden {
				if after := waiting(agent); !reflect.DeepEqual(after, before) {
					t.Errorf("after the refusal %v, before it %v", after, before)
				}
			} else {
				rolesOf(t, agent, id, "agent")
				// The person decides on a request of their own: this one is decided.
				env, id, sha = open(t, c.setUp)
			}

			person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
			if code, body := send(person); code != http.StatusOK || field(body, "request", "state") != c.personMade {
				t.Errorf("the person: %d %v", code, body)
			}
			if got := recordedOn(t, env, id, sha); got != c.person {
				t.Errorf("the person left %+v, want %+v", got, c.person)
			}
			if c.person.approvals == 1 {
				rolesOf(t, person, id, "person")
			}
		})
	}
}

// rolesOf checks that the one decision on request id is recorded with role alone.
func rolesOf(t *testing.T, who client, id, role string) {
	t.Helper()
	code, body := who.do("GET", base+"/"+id+"/approvals", "")
	list, _ := body["approvals"].([]any)
	if code != http.StatusOK || len(list) != 1 {
		t.Errorf("the decisions: %d %v", code, body)
		return
	}
	if roles := list[0].(map[string]any)["roles"]; !reflect.DeepEqual(roles, []any{role}) {
		t.Errorf("recorded with the roles %v, want %s alone", roles, role)
	}
}
