package requests

import (
	"slices"
	"testing"
)

// Only an admin agent's own token makes an admin agent (qits-5558): the one
// kind, with both roles, no desk's role, no group of another client, and one
// agent named.
func TestWhoIsAnAdminAgent(t *testing.T) {
	const sub = "tok-workspace-admin-agent-fox-1"
	for name, c := range map[string]struct {
		change func(*Caller)
		want   bool
	}{
		"an admin agent":                  {func(*Caller) {}, true},
		"one of another project":          {func(c *Caller) { c.Project = "p2" }, true},
		"one without a project":           {func(c *Caller) { c.Project, c.NoProject = "", true }, true},
		"an ordinary agent's kind":        {func(c *Caller) { c.ContextKind = kindWorkspace }, false},
		"a desk's kind":                   {func(c *Caller) { c.ContextKind = kindDesk }, false},
		"no kind":                         {func(c *Caller) { c.ContextKind = "" }, false},
		"without the agents' role":        {func(c *Caller) { c.Roles = []string{roleAdminAgent, "clients/" + sub} }, false},
		"without the admin agents' role":  {func(c *Caller) { c.Roles = []string{roleAgent, "clients/" + sub} }, false},
		"with the desk's role":            {func(c *Caller) { c.Roles = append(c.Roles, roleDesk) }, false},
		"with the desk's admin role":      {func(c *Caller) { c.Roles = append(c.Roles, roleDeskAdmin) }, false},
		"with the group of another":       {func(c *Caller) { c.Roles = append(c.Roles, "clients/qits-ci") }, false},
		"without a subject":               {func(c *Caller) { c.Subject, c.Roles = "", []string{roleAgent, roleAdminAgent} }, false},
		"two agents named in its token":   {func(c *Caller) { c.TwoAgents = true }, false},
		"with a person's role beside its": {func(c *Caller) { c.Roles = append(c.Roles, roleAdmin) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			who := Caller{Principal: sub, Subject: sub, ContextKind: kindWorkspaceAdmin, Project: "p1",
				Roles: []string{roleAgent, roleAdminAgent, "clients/" + sub}}
			c.change(&who)
			if got := who.adminAgent(); got != c.want {
				t.Errorf("an admin agent: %v, want %v", got, c.want)
			}
			if got := who.Admin(); got != c.want {
				t.Errorf("an admin: %v, want %v", got, c.want)
			}
			a, _ := who.approverOf()
			if got := slices.Contains(a.roles, roleAdminA); got != c.want {
				t.Errorf("the approval roles %v", a.roles)
			}
			if slices.Contains(a.roles, rolePerson) {
				t.Errorf("counts as a person: %v", a.roles)
			}
		})
	}
}

// The role admin-agent satisfies what admits a person or itself, and nothing
// else; no other role satisfies what admits a person.
func TestWhatAnAdminAgentsRoleSatisfies(t *testing.T) {
	for _, c := range []struct {
		held   string
		admits []string
		want   bool
	}{
		{roleAdminA, []string{rolePerson}, true},
		{roleAdminA, []string{roleAdminA}, true},
		{roleAdminA, []string{roleDeskA, rolePerson}, true},
		{roleAdminA, []string{roleAgentA}, false},
		{roleAdminA, []string{roleDeskA}, false},
		{roleAdminA, []string{roleAgentA, roleDeskA, "agent@p1"}, false},
		{roleAdminA, nil, false},
		{rolePerson, []string{roleAdminA}, false},
		{roleAgentA, []string{rolePerson}, false},
		{roleAgentA, []string{roleAdminA}, false},
		{roleDeskA, []string{rolePerson}, false},
		{"agent@p1", []string{rolePerson, roleAdminA, roleAgentA}, false},
	} {
		// Its own work too: an admin is never excluded as an author.
		req := Requirement{ID: "r", Admits: c.admits, ExcludesAuthors: c.held == roleAdminA}
		if got := qualifies(req, []string{c.held}, []string{"me"}, []string{"me"}); got != c.want {
			t.Errorf("%s for what admits %v: %v, want %v", c.held, c.admits, got, c.want)
		}
	}
}

// Who made a stored decision without roles, a row from before agents' ids
// (qits-5274) included. No agent is ever called a person.
func TestDeciderOf(t *testing.T) {
	const id = "01a28fd8-0000-7000-8000-00000000f0c5"
	for _, c := range []struct {
		name, agentID, want string
	}{
		{"alice", "", "alice"},
		{"01a0c2ab-0000-7000-8000-000000000001", "", "A person"}, // an account's subject, no name
		{"", "", "A person"},
		{"tok-workspace-admin-agent-fox-1", id, "An admin agent (agent:" + id + ")"},
		{"tok-workspace-admin-agent-fox-1", "", "An admin agent (agent:tok-workspace-admin-agent-fox-1)"},
		{"dyn-workspace-admin-agent-fox-1", "", "An admin agent (agent:dyn-workspace-admin-agent-fox-1)"},
		{"tok-desk-delivery-p1-1", id, "The delivery desk"},
		{"dyn-desk-delivery-p1-1", "", "The delivery desk"},
		{"desk-delivery-fan", "", "desk-delivery-fan"},
		{"fox", id, "An agent (agent:" + id + ")"},
		{"tok-other-1", "", "An agent (agent:tok-other-1)"},
	} {
		var agentID *string
		if c.agentID != "" {
			agentID = &c.agentID
		}
		if got := deciderOf(c.name, agentID); got != c.want {
			t.Errorf("%q %q: %q, want %q", c.name, c.agentID, got, c.want)
		}
	}
}
