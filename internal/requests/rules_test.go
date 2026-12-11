package requests

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// The rules match the Java ReleaseRequestController's, operation by
// operation and caller by caller. Line numbers are of
// qits-projects-service/service/src/main/java/eu/wohlben/qits/projects/api/ReleaseRequestController.java
// at c073dfcd. The write is in project p1, on branch ticket/qits-1.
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
