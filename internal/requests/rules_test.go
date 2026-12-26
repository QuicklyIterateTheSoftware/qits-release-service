package requests

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// The rules match the Java ReleaseRequestController's, operation by
// operation and caller by caller. Line numbers are of
// qits-projects-service/service/src/main/java/eu/wohlben/qits/projects/api/ReleaseRequestController.java
// at c073dfcd. The write is in project p1, on branch ticket/qits-1.
// No sources are named, so another project stays shut, as in Java; what a
// bound agent may do there is TestRulesInAnotherProject.
func TestRulesMatchJava(t *testing.T) {
	callers := map[string]Caller{
		"admin":          {Roles: []string{roleAdmin}},
		"system":         {Roles: []string{roleSystem}},
		"admin-agent":    {Roles: []string{roleAdminAgent, roleAgent}},
		"desk-admin p1":  {Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p1"},
		"desk-admin p2":  {Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p2"},
		"desk":           {Roles: []string{roleDesk, roleAgent}, Project: "p1"},
		"agent own":      {Roles: []string{roleAgent}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-1"}},
		"agent p2":       {Roles: []string{roleAgent}, Project: "p2", GitRefs: []string{"refs/heads/ticket/*"}},
		"agent branch":   {Roles: []string{roleAgent}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-2"}},
		"agent any proj": {Roles: []string{roleAgent}, Project: "*", GitRefs: []string{"refs/heads/ticket/*"}},
	}
	const ok = 0
	const no = http.StatusForbidden
	rows := []struct {
		op     string
		rule   rule
		caller string
		want   int
	}{
		// create, Java 253-255: refuseDesk, requireAgentProject, requireAgentBranch.
		{"open", ruleOpen, "admin", ok},          // 1240: WIDER is not bound
		{"open", ruleOpen, "system", ok},         // 1240
		{"open", ruleOpen, "admin-agent", ok},    // 1240
		{"open", ruleOpen, "desk-admin p1", no},  // 253 -> 1188: isDesk
		{"open", ruleOpen, "desk-admin p2", no},  // 253 -> 1188
		{"open", ruleOpen, "desk", no},           // 253 -> 1188
		{"open", ruleOpen, "agent own", ok},      // 254, 255
		{"open", ruleOpen, "agent p2", no},       // 254 -> 1245
		{"open", ruleOpen, "agent branch", no},   // 255 -> 1270
		{"open", ruleOpen, "agent any proj", ok}, // 1245: coversProject takes "*"
		// addSource, Java 307-310: refuseDesk, requireAgentRequest, requireAgentBranch.
		{"join", ruleJoin, "admin", ok},          // 1253
		{"join", ruleJoin, "system", ok},         // 1253
		{"join", ruleJoin, "admin-agent", ok},    // 1253
		{"join", ruleJoin, "desk-admin p1", no},  // 307 -> 1188
		{"join", ruleJoin, "desk-admin p2", no},  // 307 -> 1188
		{"join", ruleJoin, "desk", no},           // 307 -> 1188
		{"join", ruleJoin, "agent own", ok},      // 309, 310
		{"join", ruleJoin, "agent p2", no},       // 309 -> 1256 -> 1245
		{"join", ruleJoin, "agent branch", no},   // 310 -> 1270
		{"join", ruleJoin, "agent any proj", ok}, // 1245
		// setSourcePriority, Java 347: requireAgentRequest only.
		{"priority", rulePriority, "admin", ok},         // 1253
		{"priority", rulePriority, "system", ok},        // 1253
		{"priority", rulePriority, "admin-agent", ok},   // 1253
		{"priority", rulePriority, "desk-admin p1", ok}, // 347 -> 1256: bound as an agent, own project
		{"priority", rulePriority, "desk-admin p2", no}, // 347 -> 1256 -> 1245
		{"priority", rulePriority, "desk", ok},          // 347 -> 1256: no desk refusal here
		{"priority", rulePriority, "agent own", ok},     // 347
		{"priority", rulePriority, "agent p2", no},      // 347 -> 1245
		{"priority", rulePriority, "agent branch", ok},  // 347: no branch check
		{"priority", rulePriority, "agent any proj", ok},
		// moveSource, Java 412-424: desk-admin by requireDeskRequest, else
		// requireAgentRequest and the branch check.
		{"move", ruleMove, "admin", ok},          // 415 -> 1253, 416
		{"move", ruleMove, "system", ok},         // 415 -> 1253, 416
		{"move", ruleMove, "admin-agent", ok},    // 415 -> 1253, 416
		{"move", ruleMove, "desk-admin p1", ok},  // 412-413 -> 1226: own project, any branch
		{"move", ruleMove, "desk-admin p2", no},  // 413 -> 1226 -> AgentAccess.requireDeskProject
		{"move", ruleMove, "desk", no},           // 415-417: bound agent, empty git_refs
		{"move", ruleMove, "agent own", ok},      // 415-417
		{"move", ruleMove, "agent p2", no},       // 415 -> 1245
		{"move", ruleMove, "agent branch", no},   // 416-418
		{"move", ruleMove, "agent any proj", ok}, // 1245
		// withdraw, Java 470: requireAgentRequest only.
		{"withdraw", ruleWithdraw, "admin", ok},         // 1253
		{"withdraw", ruleWithdraw, "system", ok},        // 1253
		{"withdraw", ruleWithdraw, "admin-agent", ok},   // 1253
		{"withdraw", ruleWithdraw, "desk-admin p1", ok}, // 470 -> 1256
		{"withdraw", ruleWithdraw, "desk-admin p2", no}, // 470 -> 1256 -> 1245
		{"withdraw", ruleWithdraw, "desk", ok},          // 470: no desk refusal here
		{"withdraw", ruleWithdraw, "agent own", ok},     // 470
		{"withdraw", ruleWithdraw, "agent p2", no},      // 470 -> 1245
		{"withdraw", ruleWithdraw, "agent branch", ok},  // 470: no branch check
		{"withdraw", ruleWithdraw, "agent any proj", ok},
	}
	for _, row := range rows {
		t.Run(fmt.Sprintf("%s/%s", row.op, row.caller), func(t *testing.T) {
			c, found := callers[row.caller]
			if !found {
				t.Fatalf("no caller %q", row.caller)
			}
			err := c.admit(row.rule, "p1", "ticket/qits-1")
			var p *Problem
			switch {
			case row.want == ok && err != nil:
				t.Fatalf("refused: %v", err)
			case row.want != ok && (!errors.As(err, &p) || p.Status != row.want):
				t.Fatalf("got %v, want %d", err, row.want)
			}
		})
	}
}

// What each write does for a bound agent by the project it is in and by the
// branches it acts on (qits-5047): outside its own project it opens, joins
// and reruns for a branch of its own, withdraws a request that carries
// nobody else's, and does nothing else. The write is in project p2.
func TestRulesInAnotherProject(t *testing.T) {
	const own, foreign = "ticket/qits-1", "ticket/names-7"
	refs := []string{"refs/heads/" + own, "refs/heads/" + own + "-*"}
	agent := func(project string, refs ...string) Caller {
		return Caller{Roles: []string{roleAgent}, Project: project, GitRefs: refs}
	}
	rules := map[string]rule{"open": ruleOpen, "join": ruleJoin, "withdraw": ruleWithdraw, "rerun": ruleRerun,
		"priority": rulePriority, "move": ruleMove, "steer": ruleSteer, "hold": ruleHold, "decide": ruleDecide, "parity": ruleParity, "thread": ruleThread}
	every := []string{"open", "join", "withdraw", "rerun", "priority", "move", "steer", "hold", "decide", "parity", "thread"}
	unnamed := []string{"withdraw", "rerun", "priority", "steer", "hold", "decide", "parity", "thread"}
	for _, row := range []struct {
		name    string
		caller  Caller
		sources []string
		// may are the writes that are admitted; every other one is a 403.
		may []string
	}{
		{"own project, own branch", agent("p2", refs...), []string{own}, every},
		{"own project, foreign branch", agent("p2", refs...), []string{foreign}, unnamed},
		{"own project, main only", agent("p2", refs...), nil, unnamed},
		{"other project, own branch", agent("p1", refs...), []string{own}, []string{"open", "join", "withdraw", "rerun"}},
		{"other project, own branch by its pattern", agent("p1", refs...), []string{own + "-fix"}, []string{"open", "join", "withdraw", "rerun"}},
		{"other project, foreign branch", agent("p1", refs...), []string{foreign}, nil},
		{"other project, main only", agent("p1", refs...), nil, nil},
		{"other project, main in git_refs", agent("p1", "refs/heads/main"), nil, nil},
		{"other project, no git_refs", agent("p1"), []string{own}, nil},
		{"other project, every branch in git_refs", agent("p1", "refs/heads/*", "refs/*", "*"), []string{own}, nil},
		{"other project, every branch and its own", agent("p1", "refs/heads/*", "refs/heads/"+own), []string{own}, []string{"open", "join", "withdraw", "rerun"}},
		{"no project claim", agent("", refs...), []string{own}, nil},
		{"desk, own project", Caller{Roles: []string{roleDesk, roleAgent}, Project: "p2"}, []string{own}, unnamed},
		{"desk, other project", Caller{Roles: []string{roleDesk, roleAgent}, Project: "p1", GitRefs: refs}, []string{own}, nil},
		{"desk-admin, own project", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p2"}, []string{own}, append([]string{"move"}, unnamed...)},
		{"desk-admin, other project", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p1", GitRefs: refs}, []string{own}, nil},
		{"the platform's desk", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p1", PlatformProject: "p1"}, []string{own}, append([]string{"move"}, unnamed...)},
		{"the desk without a claim", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, NoProject: true, ContextKind: kindDesk}, []string{own}, append([]string{"move"}, unnamed...)},
		{"the desk without a claim and qits:desk-admin", Caller{Roles: []string{roleDesk, roleAgent}, NoProject: true, ContextKind: kindDesk}, []string{own}, unnamed},
		{"a desk whose claim is no string", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, PlatformProject: "p1", ContextKind: kindDesk}, []string{own}, nil},
		{"a desk of another kind without a claim", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, NoProject: true, PlatformProject: "p1", ContextKind: "desk-session"}, []string{own}, nil},
		{"a desk without a claim and a kind", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, NoProject: true, PlatformProject: "p1"}, []string{own}, nil},
		{"a desk-admin that is no desk, without a claim", Caller{Roles: []string{roleDeskAdmin, roleAgent}, NoProject: true, PlatformProject: "p1", ContextKind: kindDesk}, []string{own}, []string{"move"}},
		{"another project's desk", Caller{Roles: []string{roleDeskAdmin, roleDesk, roleAgent}, Project: "p1", PlatformProject: "p0"}, []string{own}, nil},
		{"the platform's agent", Caller{Roles: []string{roleAgent}, Project: "p1", PlatformProject: "p1"}, []string{own}, nil},
		{"the platform's desk-admin that is no desk", Caller{Roles: []string{roleDeskAdmin, roleAgent}, Project: "p1", PlatformProject: "p1"}, []string{own}, []string{"move"}},
		{"admin", Caller{Roles: []string{roleAdmin}}, []string{foreign}, every},
		{"admin-agent, other project", Caller{Roles: []string{roleAdminAgent, roleAgent}, Project: "p1"}, []string{foreign}, every},
		{"system", SystemCaller("tester"), nil, every},
	} {
		for op, r := range rules {
			t.Run(row.name+"/"+op, func(t *testing.T) {
				branch := "main"
				if len(row.sources) > 0 {
					branch = row.sources[0]
				}
				err := row.caller.admit(r, "p2", branch, row.sources...)
				var p *Problem
				if slices.Contains(row.may, op) {
					if err != nil {
						t.Fatalf("refused: %v", err)
					}
				} else if !errors.As(err, &p) || p.Status != http.StatusForbidden {
					t.Fatalf("got %v, want 403", err)
				}
			})
		}
	}
	// A request with several branches: one own is enough for a rerun, and
	// too little for a withdrawal, which would end the other's work too.
	a := agent("p1", refs...)
	if err := a.admit(ruleRerun, "p2", "", foreign, own); err != nil {
		t.Errorf("rerun of a shared request: %v", err)
	}
	if err := a.admit(ruleWithdraw, "p2", "", own, foreign); err == nil {
		t.Error("a shared request was withdrawn")
	}
	if err := a.admit(ruleWithdraw, "", "", own); err == nil {
		t.Error("a request without a project was withdrawn")
	}
}

// Every write for every agent without a project claim (qits-5427), in the
// platform's project and in another: its items' branch on the request opens
// what an agent with the claim may do in its own project, and nothing else
// does. A parity write names no branch, so none opens it.
func TestRulesWithoutAProject(t *testing.T) {
	const own, foreign = "ticket/qits-1", "ticket/names-7"
	refs := []string{"refs/heads/" + own, "refs/heads/" + own + "-*"}
	rules := map[string]rule{"open": ruleOpen, "join": ruleJoin, "withdraw": ruleWithdraw, "rerun": ruleRerun,
		"priority": rulePriority, "move": ruleMove, "steer": ruleSteer, "hold": ruleHold, "decide": ruleDecide, "thread": ruleThread, "parity": ruleParity}
	every := []string{"open", "join", "withdraw", "rerun", "priority", "move", "steer", "hold", "decide", "thread"}
	unnamed := []string{"withdraw", "rerun", "priority", "steer", "hold", "decide", "thread"}
	agent := func(kind string, refs ...string) Caller {
		return Caller{Roles: []string{roleAgent}, NoProject: true, ContextKind: kind, GitRefs: refs}
	}
	with := func(c Caller, change func(*Caller)) Caller { change(&c); return c }
	type row struct {
		name   string
		caller Caller
		// branch is the one the write names; sources are those it acts on.
		branch  string
		sources []string
		may     []string
	}
	rows := []row{
		{"a source of its own", agent(kindWorkspace, refs...), own, []string{own}, every},
		{"a source by its pattern", agent(kindWorkspace, refs...), own + "-fix", []string{own + "-fix"}, every},
		{"a source of its own beside another's", agent(kindWorkspace, refs...), own, []string{foreign, own}, every},
		{"another's branch beside its own", agent(kindWorkspace, refs...), foreign, []string{foreign, own}, unnamed},
		{"another's branch", agent(kindWorkspace, refs...), foreign, []string{foreign}, nil},
		{"main only", agent(kindWorkspace, append(refs, "refs/heads/main")...), "main", nil, nil},
		{"every branch", agent(kindWorkspace, "refs/heads/*", "refs/*", "*"), own, []string{own}, nil},
		{"every branch and its own", agent(kindWorkspace, "refs/heads/*", "refs/heads/"+own), own, []string{own}, every},
		{"no git_refs", agent(kindWorkspace), own, []string{own}, nil},
		{"a claim that is no string", with(agent(kindWorkspace, refs...), func(c *Caller) { c.NoProject = false }), own, []string{own}, nil},
		{"two agents", with(agent(kindWorkspace, refs...), func(c *Caller) { c.TwoAgents = true }), own, []string{own}, nil},
		{"a desk", with(agent(kindWorkspace, refs...), func(c *Caller) { c.Roles = []string{roleAgent, roleDesk} }), own, []string{own}, nil},
		{"workspace-admin with its role", with(agent(kindWorkspaceAdmin), func(c *Caller) { c.Roles = []string{roleAgent, roleAdminAgent} }),
			foreign, []string{foreign}, append([]string{"parity"}, every...)},
	}
	for _, kind := range []string{kindWorkspace, kindWorkspaceAdmin, "project-agent", "named-agent", "refinement", "desk-session"} {
		rows = append(rows, row{"kind " + kind, agent(kind, refs...), own, []string{own}, every},
			row{"kind " + kind + ", another's branch", agent(kind, refs...), foreign, []string{foreign}, nil})
	}
	for _, kind := range []string{"", "agent-container", "node-mirror", "ci-run", "bootstrap-publish", "repo-read", "target-runner", kindDesk} {
		rows = append(rows, row{"kind '" + kind + "'", agent(kind, refs...), own, []string{own}, nil})
	}
	for _, project := range []string{"qits-id", "names-id"} {
		for _, row := range rows {
			for op, r := range rules {
				t.Run(project+"/"+row.name+"/"+op, func(t *testing.T) {
					caller, sources := row.caller, row.sources
					caller.PlatformProject = "qits-id"
					if op == "parity" {
						sources = nil // AdmitParity has none
					}
					err := caller.admit(r, project, row.branch, sources...)
					var p *Problem
					if slices.Contains(row.may, op) {
						if err != nil {
							t.Fatalf("refused: %v", err)
						}
					} else if !errors.As(err, &p) || p.Status != http.StatusForbidden {
						t.Fatalf("got %v, want 403", err)
					}
				})
			}
		}
	}
	if err := agent(kindWorkspace, refs...).admit(ruleWithdraw, "", "", own); err == nil {
		t.Error("a request without a project was withdrawn")
	}
}

// Java's corner cases: AgentAccess.isDesk and isBoundAgent free every
// wider role, and requireDeskRequest binds a desk-admin only when it is
// also a desk.
func TestRuleCorners(t *testing.T) {
	deskAdminAgent := Caller{Roles: []string{roleDesk, roleAdminAgent}, Project: "p2"}
	if err := deskAdminAgent.admit(ruleOpen, "p1", "x"); err != nil {
		t.Fatalf("a desk with qits:admin-agent is not a desk (AgentAccess.isDesk): %v", err)
	}
	deskAdminOnly := Caller{Roles: []string{roleDeskAdmin}, Project: "p2"}
	if err := deskAdminOnly.admit(ruleMove, "p1", "x"); err != nil {
		t.Fatalf("qits:desk-admin without qits:desk passes requireDeskProject: %v", err)
	}
	noProject := Caller{Roles: []string{roleAgent}, GitRefs: []string{"refs/heads/*"}}
	if err := noProject.admit(rulePriority, "p1", ""); err == nil {
		t.Fatal("an agent with no project claim reached a project")
	}
	pattern := Caller{Roles: []string{roleAgent}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-1-*", "refs/heads/a*b*"}}
	for branch, want := range map[string]bool{"ticket/qits-1-fix": true, "ticket/qits-1-": false, "ticket/qits-1": false, "axb": false} {
		if got := pattern.coversBranch(branch); got != want {
			t.Errorf("coversBranch(%q) = %v, want %v", branch, got, want)
		}
	}
}

// The project claim "*" covers every project for any caller kind, as in
// Java: MachineIdentity.claimMatches (qits-integrations-quarkus-javalib
// qits-auth-core, MachineIdentity.java 91-98, at 02bb5b2) reads QitsClaims.ANY
// (QitsClaims.java 63) with no role check. The wildcard is token-side only: a
// target named "*" is matched like any other name (MachineIdentity.java
// 85-89). The idp mints "*" only for service clients (qits-idp-service
// ClientRegistry.java 69, at bf3211e), and a commission (agent, desk,
// admin-agent tokens) may never state it (CommissionedClaims.java 103-110).
func TestTheProjectWildcard(t *testing.T) {
	for _, roles := range [][]string{
		{roleAgent},
		{roleDesk, roleAgent},
		{roleDeskAdmin, roleDesk, roleAgent},
		{roleAdminAgent, roleAgent},
		{roleSystem},
	} {
		c := Caller{Roles: roles, Project: "*"}
		if !c.coversProject("p1") {
			t.Errorf("%v: project * does not cover p1", roles)
		}
		c.Project = "p1"
		if c.coversProject("*") {
			t.Errorf("%v: project p1 covers a target named *", roles)
		}
		if c.coversProject("") {
			t.Errorf("%v: a claim covers no project", roles)
		}
	}
	// It makes no desk the platform's, and the desk without a claim covers no project named "".
	desk := Caller{Roles: []string{roleDesk, roleAgent}, Project: "*", PlatformProject: "p1", ContextKind: kindDesk, Subject: "d"}
	if desk.platformDesk() || desk.approvingDesk() {
		t.Error("a desk of project * is the platform's")
	}
	desk.Project, desk.NoProject = "", true
	if !desk.platformDesk() || !desk.approvingDesk() || desk.coversProject("") {
		t.Error("the desk without a claim")
	}
}

// The system caller is a wider caller: no agent or desk rule binds it, in
// any project and on any branch, and it names itself as the principal.
func TestSystemCaller(t *testing.T) {
	c := SystemCaller("qits-release-service")
	if c.Principal != "qits-release-service" || c.Subject != "qits-release-service" || !c.has(roleSystem) || c.boundAgent() || c.desk() {
		t.Fatalf("%+v", c)
	}
	for _, r := range []rule{ruleOpen, ruleJoin, ruleMove, ruleWithdraw} {
		if err := c.admit(r, "any-project", "ticket/qits-1"); err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if p := c.principal(); p == nil || *p != "qits-release-service" {
		t.Fatalf("principal %v", p)
	}
}
