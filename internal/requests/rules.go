package requests

import (
	"net/http"
	"slices"
	"strings"
)

// Who may do which write. The rules are those of the Java
// ReleaseRequestController (qits-projects-service), operation by operation:
// each write names its rule here, and only admit applies it, so two writes
// cannot drift apart. The reads check nothing past the route's roles, as in
// Java.

// The roles the rules read.
const (
	roleAdmin      = "qits:admin"
	roleAdminAgent = "qits:admin-agent"
	roleSystem     = "qits:system"
	roleDeskAdmin  = "qits:desk-admin"
	roleDesk       = "qits:desk"
	roleAgent      = "qits:agent"
)

// anyProject is the project claim that covers every project (Java
// QitsClaims.ANY).
const anyProject = "*"

// rule is the checks one write runs, as its Java method runs them.
type rule struct {
	// refuseDesk, when set, refuses the delivery desk; it says what the
	// desk does not do (Java refuseDesk).
	refuseDesk string
	// deskAdminByProject: a qits:desk-admin caller is held only to its own
	// project, and not bound as an agent (Java moveSource, qits-1665).
	deskAdminByProject bool
	// branch: a bound agent may name only a branch in its git_refs; this is
	// the refusal (Java requireAgentBranch and moveSource).
	branch string
}

// The rule of each write.
var (
	// Java create: refuseDesk, requireAgentProject, requireAgentBranch.
	ruleOpen = rule{
		refuseDesk: "open a release request",
		branch:     "An agent may ask to release only a branch in its git_refs; %s is not.",
	}
	// Java addSource: refuseDesk, requireAgentRequest, requireAgentBranch.
	ruleJoin = rule{
		refuseDesk: "add a branch to a release request",
		branch:     "An agent may ask to release only a branch in its git_refs; %s is not.",
	}
	// Java setSourcePriority: requireAgentRequest only.
	rulePriority = rule{}
	// Java moveSource: qits:desk-admin by requireDeskRequest; anyone else
	// by requireAgentRequest and the branch check.
	ruleMove = rule{
		deskAdminByProject: true,
		branch: "An agent may move only a branch in its git_refs, its own work's; %s is not. " +
			"The branch's own agent or the delivery desk moves it.",
	}
	// Java withdraw: requireAgentRequest only.
	ruleWithdraw = rule{}
	// Java rerunPhase is deliberately not bound (ReleaseRequestController
	// .java:950-959): "it decides nothing". Here a rerun runs the fold's
	// build again, which moves its verdict, so a bound agent (the desk
	// too) is held to its own project. Stricter than Java.
	ruleRerun = rule{}
	// Java setDeployHold: requireAgentRequest only; a bound agent is held
	// to its own project, as every write here.
	ruleHold = rule{}
	// Java approve and decline bind no agent by project: an agent of
	// another project qualifies for no requirement and is refused at the
	// end (ReleaseRequests.java:3078-3113). Here it is refused first, as
	// the other writes do. Stricter than Java.
	ruleDecide = rule{}
	// The parity view's actions (qits-3721, no Java): a bound agent, the
	// desk too, acts only on its own project's parity.
	ruleParity = rule{}
)

// early runs the checks that need no row: the desk refusal, which Java
// runs before anything is read.
func (c Caller) early(r rule) error {
	if r.refuseDesk != "" && c.desk() {
		return refuse(http.StatusForbidden, "The delivery desk does not %s; the work's own agent does.", r.refuseDesk)
	}
	return nil
}

// admit runs every check of rule r for a write in projectID on branch.
// It repeats early, so a test of admit alone covers the whole rule.
func (c Caller) admit(r rule, projectID, branch string) error {
	if err := c.early(r); err != nil {
		return err
	}
	if r.deskAdminByProject && c.has(roleDeskAdmin) {
		if c.desk() && !c.coversProject(projectID) {
			return refuse(http.StatusForbidden, "The delivery desk may act only in its own project, and this belongs to another.")
		}
		return nil
	}
	if !c.boundAgent() {
		return nil
	}
	if !c.coversProject(projectID) {
		return refuse(http.StatusForbidden, "An agent may reach only the release requests of its own project.")
	}
	if r.branch != "" && !c.coversBranch(branch) {
		return refuse(http.StatusForbidden, r.branch, branch)
	}
	return nil
}

func (c Caller) has(role string) bool { return slices.Contains(c.Roles, role) }

// wider: a role that frees a caller from the agent and desk bindings
// (Java WIDER).
func (c Caller) wider() bool {
	return c.has(roleAdmin) || c.has(roleAdminAgent) || c.has(roleSystem)
}

// boundAgent: an agent with no wider role (Java AgentAccess.isBoundAgent).
// The desk holds qits:agent too, so it is bound like one.
func (c Caller) boundAgent() bool { return c.has(roleAgent) && !c.wider() }

// desk: the delivery desk with no wider role (Java AgentAccess.isDesk).
func (c Caller) desk() bool { return c.has(roleDesk) && !c.wider() }

// coversProject: the token's project claim is this project or "*" (Java
// AgentAccess.coversProject, through MachineIdentity.claimMatches). As in
// Java, "*" counts for any caller kind; only the idp's service clients
// (qits:system) are minted it, and a commission may never state it.
func (c Caller) coversProject(projectID string) bool {
	return projectID != "" && (c.Project == anyProject || c.Project == projectID)
}

// coversBranch: an exact refs/heads/<branch>, or a pattern whose only star
// is last and matches at least one character (Java AgentAccess.coversBranch).
func (c Caller) coversBranch(branch string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return false
	}
	ref := "refs/heads/" + branch
	for _, g := range c.GitRefs {
		if g == ref {
			return true
		}
		if strings.Count(g, "*") == 1 && strings.HasSuffix(g, "*") {
			prefix := strings.TrimSuffix(g, "*")
			if strings.HasPrefix(ref, prefix) && len(ref) > len(prefix) {
				return true
			}
		}
	}
	return false
}
