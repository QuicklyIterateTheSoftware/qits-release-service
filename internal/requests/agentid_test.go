package requests_test

// The agent behind a name (qits-5274): its id is stored and answered beside
// the name, and decides nothing.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const (
	agentOne = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8"
	agentTwo = "01a2aa21-3f3e-7a48-bf37-e1b4e16ad0f8"
)

// by is a workspace agent of project p1 with the id, under one of its tokens'
// names. It may push every branch.
func by(id, name string) requests.Caller {
	return requests.Caller{Principal: name, Subject: name, AgentID: id, Roles: []string{"qits:agent", "clients/" + name},
		Project: "p1", ContextKind: "workspace", GitRefs: []string{"refs/heads/*"}}
}

// details are the participants of v as name=agent id.
func details(v requests.View) []string {
	out := []string{}
	for _, p := range v.ParticipantDetails {
		out = append(out, p.Name+"="+text(p.AgentID))
	}
	return out
}

// adder is who added the branch to v, as name=agent id.
func adder(t *testing.T, v requests.View, branch string) string {
	t.Helper()
	for _, s := range v.Sources {
		if s.Name == branch {
			return text(s.AddedBy) + "=" + text(s.AddedByAgentID)
		}
	}
	t.Fatalf("%s is no source of %s", branch, v.QualifiedID)
	return ""
}

func TestAgentIDOfTheCaller(t *testing.T) {
	idp := testkit.NewIdp(t)
	for name, c := range map[string]struct {
		claims map[string]any
		want   string
	}{
		"none":                         {map[string]any{}, ""},
		"agent_id":                     {map[string]any{"agent_id": agentOne}, agentOne},
		"agent alone":                  {map[string]any{"agent": agentOne}, agentOne},
		"agent_id before agent":        {map[string]any{"agent_id": agentOne, "agent": agentTwo}, agentOne},
		"agent_id is no UUID":          {map[string]any{"agent_id": "qits-developer", "agent": agentTwo}, agentTwo},
		"agent_id is no text":          {map[string]any{"agent_id": 7, "agent": agentTwo}, agentTwo},
		"neither is a UUID":            {map[string]any{"agent_id": agentOne + "0", "agent": "developer"}, ""},
		"in capitals":                  {map[string]any{"agent_id": "01A2AA21-3F3D-7A48-BF37-E1B4E16AD0F8"}, agentOne},
		"the context id is not the id": {map[string]any{"context_id": agentOne}, ""},
	} {
		c.claims["project"] = "p1"
		raw := idp.MintWith(t, c.claims, "qits:agent")
		got := requests.CallerFrom(auth.WithClaims(context.Background(), &auth.Claims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "tok-1"}, Groups: []string{"qits:agent"}, Raw: raw}))
		// The rest of the token is read all the same.
		if got.AgentID != c.want || got.Principal == "" || got.Project != "p1" {
			t.Errorf("%s: %+v, want %q", name, got, c.want)
		}
	}
}

// An agent whose token was renewed is one participant of the new list and two
// of the old; one without an id is listed without.
func TestParticipantsOfOneAgent(t *testing.T) {
	_, s, gh := setup(t)
	one, two := branch(gh, "ticket/qits-1"), branch(gh, "ticket/qits-2")
	opened, err := s.Open(ctx, repo, one, "", by(agentOne, "tok-a"))
	v := asked(t, opened, err, requests.Created)
	if got := details(v); !slices.Equal(got, []string{"tok-a=" + agentOne}) || adder(t, v, one) != "tok-a="+agentOne || adder(t, v, "main") != "tok-a="+agentOne {
		t.Fatalf("%v %+v", got, v.Sources)
	}
	for _, c := range []requests.Caller{by(agentOne, "tok-b"), by(agentTwo, "tok-c"), by("", "tok-d"), by("", "tok-e")} {
		if _, err := s.Open(ctx, repo, two, "", c); err != nil {
			t.Fatal(err)
		}
	}
	v = get(t, s, v.ID)
	if want := []string{"tok-a", "tok-b", "tok-c", "tok-d", "tok-e"}; !slices.Equal(v.Participants, want) {
		t.Fatalf("%v, want %v", v.Participants, want)
	}
	if got, want := details(v), []string{"tok-a=" + agentOne, "tok-c=" + agentTwo, "tok-d=", "tok-e="}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// A row written before ids were stored gets its id once its agent acts on the
// request again, whatever it does; other rows and other requests do not.
func TestAnActGivesAnOldRowItsID(t *testing.T) {
	hold := true
	for name, act := range map[string]func(*requests.Service, string, requests.Caller) error{
		"opens again": func(s *requests.Service, _ string, c requests.Caller) error {
			return ignore(s.Open(ctx, repo, "ticket/qits-1", "", c))
		},
		"joins again": func(s *requests.Service, id string, c requests.Caller) error {
			return ignore(s.Join(ctx, repo, id, "ticket/qits-1", "", c))
		},
		"comments": func(s *requests.Service, id string, c requests.Caller) error {
			return ignore(s.StartThread(ctx, repo, id, "Why?", nil, c))
		},
		"holds the deploy": func(s *requests.Service, id string, c requests.Caller) error {
			return ignore(s.SetDeployHold(ctx, repo, id, &hold, "", c))
		},
	} {
		t.Run(name, func(t *testing.T) {
			env, s, gh := setup(t)
			a, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", by("", "tok-a"))
			v := asked(t, a, err, requests.Created)
			a, err = s.Open(ctx, repo, branch(gh, "ticket/qits-2"), "", by("", "tok-b"))
			asked(t, a, err, requests.Joined)
			endedRequests(t, env, repo, "qits-ci-service", "old-", 1000, 1)
			takesPart(t, env, "old-", "tok-a")
			if err := act(s, v.ID, by(agentOne, "tok-a")); err != nil {
				t.Fatal(err)
			}
			v = get(t, s, v.ID)
			if got := details(v); !slices.Equal(got, []string{"tok-a=" + agentOne, "tok-b="}) ||
				adder(t, v, "ticket/qits-1") != "tok-a="+agentOne || adder(t, v, "ticket/qits-2") != "tok-b=" {
				t.Fatalf("%v %+v", got, v.Sources)
			}
			var others int
			if err := env.Deps.DB.QueryRow(ctx, `select count(*) from release_request_participant
				where starts_with(request_id, 'old-') and agent_id is null`).Scan(&others); err != nil || others != 1 {
				t.Fatalf("another request's row: %d %v", others, err)
			}
			// A token without the claim takes no id away.
			if err := act(s, v.ID, by("", "tok-a")); err != nil {
				t.Fatal(err)
			}
			if got := details(get(t, s, v.ID)); got[0] != "tok-a="+agentOne {
				t.Fatalf("%v", got)
			}
		})
	}
}

// A source that moves takes its adder's id along, onto a request it opens and
// onto one that stands; a row without an id stays without.
func TestAMoveKeepsTheAgentID(t *testing.T) {
	_, s, gh := setup(t)
	with, without, last := branch(gh, "ticket/qits-1"), branch(gh, "ticket/qits-2"), branch(gh, "ticket/qits-3")
	a, err := s.Open(ctx, repo, with, "", by(agentOne, "tok-a"))
	first := asked(t, a, err, requests.Created)
	for b, c := range map[string]requests.Caller{without: by("", "tok-b"), last: someone} {
		if _, err := s.Open(ctx, repo, b, "", c); err != nil {
			t.Fatal(err)
		}
	}
	m, err := s.Move(ctx, repo, first.ID, with, "later", by(agentTwo, "tok-c"))
	if err != nil {
		t.Fatal(err)
	}
	if got := details(m.To); !slices.Equal(got, []string{"tok-a=" + agentOne}) || adder(t, m.To, with) != "tok-a="+agentOne || adder(t, m.To, "main") != "tok-a="+agentOne {
		t.Fatalf("%v %+v", got, m.To.Sources)
	}
	if mv := m.From.SourceMoves[0]; text(mv.MovedBy) != "tok-c" || text(mv.MovedByAgentID) != agentTwo {
		t.Fatalf("%+v", mv)
	}
	if m, err = s.Move(ctx, repo, first.ID, without, "later", someone); err != nil {
		t.Fatal(err)
	}
	if got := details(m.To); !slices.Equal(got, []string{"tok-a=" + agentOne, "tok-b="}) || adder(t, m.To, without) != "tok-b=" {
		t.Fatalf("%v %+v", got, m.To.Sources)
	}
	if mv := m.To.SourceMoves[1]; mv.MovedByAgentID != nil {
		t.Fatalf("a person's move: %+v", mv)
	}
}

// The successor of a failed release takes over sources and participants with
// their ids.
func TestACarryOverKeepsTheAgentID(t *testing.T) {
	_, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	with, without := branch(gh, "ticket/qits-1"), branch(gh, "ticket/qits-2")
	a, err := s.Open(ctx, repo, with, "", by(agentOne, "tok-a"))
	first := asked(t, a, err, requests.Created)
	a, err = s.Open(ctx, repo, without, "", by("", "tok-b"))
	asked(t, a, err, requests.Joined)
	first = get(t, s, first.ID)
	verdict(t, s, first, requests.VerdictGreen, "")
	evaluate(t, s, first)
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": *get(t, s, first.ID).Version, "status": "FAILED"})
	a, err = s.Open(ctx, repo, "main", "", someone)
	second := asked(t, a, err, requests.Created)
	if got := details(second); !slices.Equal(got, []string{"somebody=", "tok-a=" + agentOne, "tok-b="}) ||
		adder(t, second, with) != "tok-a="+agentOne || adder(t, second, without) != "tok-b=" {
		t.Fatalf("%v %+v", got, second.Sources)
	}
}

// Threads, comments and the deploy hold answer who wrote, resolved and held.
func TestAgentIDsOfThreadsAndTheHold(t *testing.T) {
	_, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	agent := by(agentOne, "tok-a")
	th, err := s.StartThread(ctx, repo, v.ID, "Why?", nil, agent)
	if err != nil || text(th.StartedByAgentID) != agentOne || text(th.Comments[0].AuthorAgentID) != agentOne || th.ResolvedByAgentID != nil {
		t.Fatalf("%+v %v", th, err)
	}
	if reply, err := s.Reply(ctx, repo, v.ID, th.ID, "Because.", alice); err != nil || reply.AuthorAgentID != nil {
		t.Fatalf("a person: %+v %v", reply, err)
	}
	yes, no := true, false
	if th, err = s.SetResolved(ctx, repo, v.ID, th.ID, &yes, agent); err != nil || text(th.ResolvedByAgentID) != agentOne {
		t.Fatalf("%+v %v", th, err)
	}
	if th, err = s.SetResolved(ctx, repo, v.ID, th.ID, &no, agent); err != nil || th.ResolvedBy != nil || th.ResolvedByAgentID != nil {
		t.Fatalf("opened again: %+v %v", th, err)
	}
	// The id is no name: another token of the same agent is not the starter.
	_, err = s.SetResolved(ctx, repo, v.ID, th.ID, &yes, by(agentOne, "tok-b"))
	refusal(t, err, 403, "starter")

	if v, err = s.SetDeployHold(ctx, repo, v.ID, &yes, "", agent); err != nil || text(v.DeployHoldBy) != "tok-a" || text(v.DeployHoldByAgentID) != agentOne {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err = s.SetDeployHold(ctx, repo, v.ID, &yes, "another reason", alice); err != nil || text(v.DeployHoldBy) != alice.Principal || v.DeployHoldByAgentID != nil {
		t.Fatalf("a person took it over: %+v %v", v, err)
	}
	if v, err = s.SetDeployHold(ctx, repo, v.ID, &no, "", agent); err != nil || v.DeployHoldBy != nil || v.DeployHoldByAgentID != nil {
		t.Fatalf("lifted: %+v %v", v, err)
	}
}

// An agent's approval answers its id in the decisions, on the requirement it
// satisfied and as who approved.
func TestAgentIDOfAnApproval(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Automations = &automations{gate: requests.Gate{State: requests.GatePassed},
		reqs: []requests.Requirement{{ID: "automation:entity-diagram", Reason: "Entity diagram changed", Admits: []string{"person", "agent"}, Position: 600}}}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), *v.MergedSha, nil, by(agentOne, "tok-a"))
	if err != nil {
		t.Fatal(err)
	}
	if text(v.ApprovedBy) != "tok-a" || text(v.ApprovedByAgentID) != agentOne {
		t.Fatalf("%v %v", text(v.ApprovedBy), text(v.ApprovedByAgentID))
	}
	i := slices.IndexFunc(v.ApprovalRequirements, func(r requests.RequirementView) bool { return r.SatisfiedBy != nil })
	if i < 0 || text(v.ApprovalRequirements[i].SatisfiedBy.ApproverAgentID) != agentOne {
		t.Fatalf("%+v", v.ApprovalRequirements)
	}
	made, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(made) != 1 || made[0].Actor != "tok-a" || text(made[0].ActorAgentID) != agentOne {
		t.Fatalf("%+v %v", made, err)
	}
}

// The answer names a missing id as null, and leaves the list of names as it was.
func TestAnswerWithoutAgentIDs(t *testing.T) {
	_, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	raw, err := json.Marshal(v.ReleaseRequestDto)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Participants       []string                     `json:"participants"`
		ParticipantDetails []map[string]json.RawMessage `json:"participantDetails"`
		Sources            []map[string]json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Participants) != 1 || len(got.ParticipantDetails) != 1 || string(got.ParticipantDetails[0]["agentId"]) != "null" ||
		string(got.Sources[0]["addedByAgentId"]) != "null" {
		t.Fatalf("%s", raw)
	}
}
