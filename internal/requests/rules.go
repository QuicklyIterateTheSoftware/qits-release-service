package requests

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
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
	// abroad: what opens the write to a bound agent outside its own project
	// (qits-5047, no Java). A rule that does not say it opens nothing there.
	// An agent without a project claim has no own project: no rule's abroad
	// is read for it (admitByItems).
	abroad abroad
}

// abroad is what a request outside a bound agent's own project must carry
// before the agent may write on it. main is on every request, so it never
// counts as the agent's.
type abroad int

const (
	// abroadNever: the write stays in the agent's own project.
	abroadNever abroad = iota
	// abroadAnyOwn: at least one branch of the write is the agent's.
	abroadAnyOwn
	// abroadAllOwn: every branch of the write is the agent's.
	abroadAllOwn
)

// The rule of each write.
var (
	// Java create: refuseDesk, requireAgentProject, requireAgentBranch.
	ruleOpen = rule{
		refuseDesk: "open a release request",
		abroad:     abroadAnyOwn,
		branch:     "An agent may ask to release only a branch in its git_refs; %s is not.",
	}
	// Java addSource: refuseDesk, requireAgentRequest, requireAgentBranch.
	ruleJoin = rule{
		refuseDesk: "add a branch to a release request",
		abroad:     abroadAnyOwn,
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
	// Java withdraw: requireAgentRequest only. A withdrawal ends the whole
	// request, so in another project every branch on it must be the
	// agent's: it never takes another's work out there. An agent without a
	// project claim withdraws a request that carries its branch even when it
	// carries others' too, as an agent with the claim does in its own project.
	ruleWithdraw = rule{abroad: abroadAllOwn}
	// Java rerunPhase is deliberately not bound (ReleaseRequestController
	// .java:950-959): "it decides nothing". Here a rerun runs the fold's
	// build again, which moves its verdict, so a bound agent (the desk
	// too) is held to its own project, or to a request that carries a branch
	// of its own. Stricter than Java.
	ruleRerun = rule{abroad: abroadAnyOwn}
	// The cancel of a step (qits-3953) and the move to another node
	// (qits-3964), no Java: neither is a rerun, so a bound agent, the desk
	// too, does them only in its own project.
	ruleSteer = rule{}
	// Java setDeployHold: requireAgentRequest only; a bound agent is held
	// to its own project.
	ruleHold = rule{}
	// Java approve and decline bind no agent by project: an agent of
	// another project qualifies for no requirement and is refused at the
	// end (ReleaseRequests.java:3078-3113). Here it is refused first, as
	// the other writes do. Stricter than Java.
	ruleDecide = rule{}
	// The parity view's actions (qits-3721, no Java): a bound agent, the
	// desk too, acts only on its own project's parity. They are about no
	// request and no branch, so an agent without a project claim does none.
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
// sources are the branches the write acts on, without main: the named one,
// or all of the request's. A rule with abroad set reads them, and every rule
// does for an agent without a project claim.
func (c Caller) admit(r rule, projectID, branch string, sources ...string) error {
	if err := c.early(r); err != nil {
		return err
	}
	if r.deskAdminByProject && c.has(roleDeskAdmin) {
		if c.desk() && !c.coversProject(projectID) {
			return refuse(http.StatusForbidden, "This delivery desk may act only in its own project, and this belongs to another.")
		}
		return nil
	}
	if !c.boundAgent() {
		return nil
	}
	if c.agentWithoutProject() {
		if err := c.admitByItems(projectID, sources); err != nil {
			return err
		}
	} else if !c.coversProject(projectID) {
		if err := c.admitAbroad(r.abroad, projectID, sources); err != nil {
			return err
		}
	}
	if r.branch != "" && !c.coversBranch(branch) {
		return refuse(http.StatusForbidden, r.branch, branch)
	}
	return nil
}

// admitAbroad admits a bound agent to a project that is not its own, for its
// own branches only. The desk has no work of its own, and a token without a
// project claim that is no agent's (agentWithoutProject) has no own project to
// be outside of: neither gets out.
func (c Caller) admitAbroad(a abroad, projectID string, sources []string) error {
	if a == abroadNever || projectID == "" || c.Project == "" || c.has(roleDesk) || c.has(roleDeskAdmin) {
		return refuse(http.StatusForbidden, "An agent may reach only the release requests of its own project.")
	}
	foreign := func(b string) bool { return !c.ownsBranch(b) }
	if a == abroadAllOwn && slices.ContainsFunc(sources, foreign) {
		return refuse(http.StatusForbidden, "Outside its own project an agent may withdraw only a release request "+
			"whose every branch but main is in its git_refs; this one carries others' work.")
	}
	if !slices.ContainsFunc(sources, c.ownsBranch) {
		return refuse(http.StatusForbidden, "Outside its own project an agent may act only for a branch in its git_refs, "+
			"and neither main nor a pattern that covers every branch counts.")
	}
	return nil
}

// itemKinds are the context kinds of the tokens that are an agent's without a
// project claim. A token of any other kind, or of none, is refused without one.
var itemKinds = []string{kindWorkspace, kindWorkspaceAdmin, "project-agent", "named-agent", "refinement", "desk-session"}

// agentWithoutProject: an agent whose token has no project claim. Its items
// say what it may do, not a project (qits-5427): the branches its git_refs
// cover, which qits-workspaces keeps to the items it holds. A wider role, a
// desk, or a token that names two agents is none; qits:admin-agent is the role
// of the kind workspace-admin.
func (c Caller) agentWithoutProject() bool {
	return c.NoProject && !c.TwoAgents && c.has(roleAgent) && slices.Contains(itemKinds, c.ContextKind) &&
		!c.has(roleAdmin) && !c.has(roleSystem) && !c.has(roleDesk) && !c.has(roleDeskAdmin) &&
		(!c.has(roleAdminAgent) || c.ContextKind == kindWorkspaceAdmin)
}

// admitByItems admits an agent without a project claim, in any project, to
// what an agent with one may do in its own: when one of the branches the write
// acts on is of its items (qits-5427).
func (c Caller) admitByItems(projectID string, sources []string) error {
	if projectID == "" || !slices.ContainsFunc(sources, c.ownsBranch) {
		return refuse(http.StatusForbidden, "An agent without a project may act only for a branch in its git_refs, or on a release "+
			"request that carries one, and neither main nor a pattern that covers every branch counts.")
	}
	return nil
}

// besides is the branches without main.
func besides(main string, branches ...string) []string {
	return slices.DeleteFunc(branches, func(b string) bool { return b == main })
}

// admitRequest is admit for a write on a request, with all its branches.
// branch is the one the write names, "" for none.
func (c Caller) admitRequest(ctx context.Context, q *store.Queries, r rule, on store.ReleaseRequest, branch string) error {
	carried, err := carriedBy(ctx, q, on)
	if err != nil {
		return err
	}
	return c.admit(r, on.ProjectID, branch, carried...)
}

// carriedBy is the branches request r carries, without main.
func carriedBy(ctx context.Context, q *store.Queries, r store.ReleaseRequest) ([]string, error) {
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	branches := make([]string, 0, len(sources))
	for _, s := range sources {
		branches = append(branches, s.Branch)
	}
	return besides(r.MainBranch, branches...), nil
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
// (qits:system) are minted it, and a commission may never state it. The
// platform's delivery desk, with a project claim or without one, covers every
// project (qits-5058, no Java).
func (c Caller) coversProject(projectID string) bool {
	return projectID != "" && (c.Project == anyProject || c.Project == projectID || c.platformDesk())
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

// ownsBranch is coversBranch without the patterns that cover every branch:
// one of those says that the agent may push anywhere, not that a branch is
// its work.
func (c Caller) ownsBranch(branch string) bool {
	c.GitRefs = slices.DeleteFunc(slices.Clone(c.GitRefs), func(g string) bool {
		prefix, pattern := strings.CutSuffix(g, "*")
		return pattern && strings.HasPrefix("refs/heads/", prefix)
	})
	return c.coversBranch(branch)
}
