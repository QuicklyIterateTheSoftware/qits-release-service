package requests

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// One actor's approvals count together since the actor's last decline, never
// with another actor's, and the newest that covers any of a requirement is the
// one named (qits-5220).
func TestWhatApprovalsCoverTogether(t *testing.T) {
	needs := func(base string, items ...string) reading {
		return reading{sha: "now", base: base, reqs: []Requirement{{ID: "r", Admits: []string{rolePerson}, Items: items}}}
	}
	approved := func(id, actor, sha, base string, items ...string) decided {
		at := needs(base, items...)
		return decided{ReleaseApproval: store.ReleaseApproval{ID: id, Actor: actor, MergedSha: sha, Decision: DecisionApproved, Roles: []string{rolePerson}},
			given: givenOn(at, func(Requirement) bool { return true })}
	}
	declined := decided{ReleaseApproval: store.ReleaseApproval{ID: "no", Actor: "p", MergedSha: "now", Decision: DecisionDeclined, Roles: []string{rolePerson}}}
	bare := func(sha string) decided {
		d := approved("bare", "p", sha, "")
		d.given = nil
		return d
	}
	other := approved("other", "p", "old", "m", "a")
	other.given.Requirements[0].ID = "another"
	agent := approved("agent", "p", "old", "m", "b")
	agent.Roles = []string{roleAgentA}
	for name, c := range map[string]struct {
		now       reading
		decisions []decided
		by        string
	}{
		"fewer than approved":              {needs("m", "a"), []decided{approved("1", "p", "old", "m", "a", "b")}, "1"},
		"one new":                          {needs("m", "a", "c"), []decided{approved("1", "p", "old", "m", "a", "b")}, ""},
		"two together":                     {needs("m", "a", "b"), []decided{approved("1", "p", "old", "m", "a"), approved("2", "p", "old2", "m", "b")}, "2"},
		"the newest that adds nothing":     {needs("m", "a"), []decided{approved("1", "p", "old", "m", "a"), approved("2", "p", "old2", "m", "b")}, "1"},
		"the newest of two that cover all": {needs("m", "a"), []decided{approved("1", "p", "old", "m", "a"), approved("2", "p", "old2", "m", "a")}, "2"},
		"two actors":                       {needs("m", "a", "b"), []decided{approved("1", "p", "old", "m", "a"), approved("2", "q", "old2", "m", "b")}, ""},
		"one role that does not count":     {needs("m", "a", "b"), []decided{approved("1", "p", "old", "m", "a"), agent}, ""},
		"another requirement":              {needs("m", "a"), []decided{other}, ""},
		"before a decline":                 {needs("m", "a", "b"), []decided{approved("1", "p", "old", "m", "a"), declined, approved("2", "p", "now", "x", "b")}, ""},
		"after a decline":                  {needs("m", "b"), []decided{declined, approved("2", "p", "now", "x", "b")}, "2"},
		"nothing to list":                  {needs("m", []string{}...), []decided{approved("1", "p", "old", "x", []string{}...)}, "1"},
		"unknown on this reading":          {needs("m"), []decided{approved("1", "p", "now", "m")}, "1"},
		"unknown on another base":          {needs("m"), []decided{approved("1", "p", "now", "x")}, ""},
		"unknown on another fold":          {needs("m"), []decided{approved("1", "p", "old", "m")}, ""},
		"known now, unknown then":          {needs("m", "a"), []decided{approved("1", "p", "old", "m")}, ""},
		"no copy, its own fold":            {needs("m", "a"), []decided{bare("now")}, "bare"},
		"no copy, another fold":            {needs("m", "a"), []decided{bare("old")}, ""},
		"no copy beside one with a copy":   {needs("m", "a", "b"), []decided{bare("old"), approved("1", "p", "old", "m", "b")}, ""},
	} {
		st := standingOf(c.now, c.decisions, nil)
		if by := st.satisfied["r"].ID; by != c.by || (st.state == ApprovalApproved) != (c.by != "") {
			t.Errorf("%s: %s by %q, not %q", name, st.state, by, c.by)
		}
	}
	// A decline holds on its fold, whatever the list is by now.
	if st := standingOf(needs("x", "z"), []decided{approved("1", "p", "now", "x", "z"), declined}, nil); st.state != ApprovalDeclined {
		t.Errorf("a decline reads %s", st.state)
	}
	// The copy is of what the actor may approve alone.
	at := needs("m", "a")
	at.reqs = append(at.reqs, Requirement{ID: "agents", Items: []string{"b"}})
	g := givenOn(at, func(r Requirement) bool { return r.ID == "r" })
	if len(g.Requirements) != 1 || g.Requirements[0].ID != "r" || !slices.Equal(g.Requirements[0].Items, []string{"a"}) || g.Base != "m" {
		t.Errorf("%+v", g)
	}
}
