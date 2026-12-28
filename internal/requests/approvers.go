package requests

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Who may decide a fold: the approval roles of the Java ApproverCheck
// (qits-projects-service service/.../security/ApproverCheck.java and
// domain/.../control/approval/Approver.java). A role is proved by the
// bearer alone; a header proves nothing.
//
//   - person: a person's own sign-in. Java takes a qits-session cookie or a
//     CLI token (PersonCheck.java:182-231); this service reads bearers
//     only, so a person proves it with a token whose credential_type is
//     "cli", with no context_kind, no clients/ group, and qits:admin or
//     qits:admin-agent.
//   - admin-agent: an admin agent, on every project's requests (owner,
//     2026-12-27, qits-5558; no Java): context_kind workspace-admin with
//     qits:agent, qits:admin-agent and no desk role, no foreign clients/ group
//     and one agent named. It satisfies what admits a person, its own work
//     included, and is recorded with this role: never as a person.
//   - desk: the platform's delivery desk, on every project's requests
//     (qits-5058; Java's desk@<project> decided only its own project's):
//     context_kind desk-delivery, qits:agent and qits:desk with no wider
//     role, no foreign clients/ group, a sub and the platform's project, or no
//     project claim (ApproverCheck.java:120-138, qits-5426). It is checked before the agent. Another
//     project's desk holds no approval role.
//   - agent@<project>: a workspace agent: context_kind workspace or
//     workspace-admin, qits:agent, no foreign clients/ group and a project
//     (ApproverCheck.java:149-166).
//   - agent: a workspace agent without a project claim (qits-5427), on a
//     request of any project that carries a branch of its items, and on no
//     other.
//
// Anything else holds no approval role: qits:system, a service client, a
// CI run's token, a bare qits:admin token that is no person's sign-in.

// The approval roles, relative to a request (Java ApprovalRole).
const (
	rolePerson = "person"
	roleAdminA = "admin-agent"
	roleAgentA = "agent"
	roleDeskA  = "desk"
)

// The context kinds a commissioned token carries.
const (
	kindDesk           = "desk-delivery"
	kindWorkspace      = "workspace"
	kindWorkspaceAdmin = "workspace-admin"
	credentialCLI      = "cli"
)

// approver is a caller with its approval roles: role@project for an agent,
// "desk" for the platform's desk, "person" for a person, "admin-agent" for an
// admin agent, which holds the agent's role too.
type approver struct {
	name    string
	aliases []string
	roles   []string
	// owns, when set, says which branches are of the agent's items: the
	// approver holds the role agent on a request that carries one.
	owns func(branch string) bool
}

// names are every name the approver goes by.
func (a approver) names() []string { return append([]string{a.name}, a.aliases...) }

// approverOf proves the caller's approval roles from its bearer. ok is
// false when it holds none.
func (c Caller) approverOf() (approver, bool) {
	switch {
	case c.ContextKind == kindDesk && c.has(roleAgent) && c.has(roleDesk) && c.ownClientsOnly() && c.Subject != "" && c.platformDesk():
		return approver{name: c.Subject, aliases: other(c.Principal, c.Subject), roles: []string{roleDeskA}}, true
	case (c.ContextKind == kindWorkspace || c.ContextKind == kindWorkspaceAdmin) && c.has(roleAgent) && c.ownClientsOnly() &&
		(!c.NoProject && c.Project != "" || c.agentWithoutProject()):
		name := c.Principal
		if name == "" {
			name = c.Subject
		}
		a := approver{name: name, aliases: other(c.Subject, name)}
		if c.NoProject {
			a.owns = c.ownsBranch
		} else {
			a.roles = []string{roleAgentA + "@" + c.Project}
		}
		if c.adminAgent() {
			a.roles = append(a.roles, roleAdminA)
		}
		return a, true
	case c.CredentialType == credentialCLI && c.ContextKind == "" && !c.anyClients() && (c.has(roleAdmin) || c.has(roleAdminAgent)) && c.Principal != "":
		return approver{name: c.Principal, aliases: other(c.Subject, c.Principal), roles: []string{rolePerson}}, true
	}
	return approver{}, false
}

// person says whether the caller proves a person's sign-in.
func (c Caller) person() bool {
	a, ok := c.approverOf()
	return ok && slices.Contains(a.roles, rolePerson)
}

// adminAgent says whether the caller is an admin agent: a token of the one
// kind that the idp gives qits:admin-agent. The role on any other token, a
// desk's or an ordinary agent's, makes none.
func (c Caller) adminAgent() bool {
	return c.ContextKind == kindWorkspaceAdmin && c.has(roleAgent) && c.has(roleAdminAgent) && !c.has(roleDesk) && !c.has(roleDeskAdmin) &&
		c.ownClientsOnly() && c.Subject != "" && !c.TwoAgents
}

// Admin says whether the caller decides as an admin: a person's own sign-in,
// or an admin agent, its equal (owner, 2026-12-27, qits-5558).
func (c Caller) Admin() bool { return c.person() || c.adminAgent() }

// AdminName names the caller in a record that has no place for an agent's id:
// an admin agent as agent:<its id>, as qits-idp names it, or agent:<its
// subject> when its token states none; anybody else by the principal.
func (c Caller) AdminName() string {
	if !c.adminAgent() {
		return c.Principal
	}
	if c.AgentID != "" {
		return "agent:" + c.AgentID
	}
	return "agent:" + c.Subject
}

// deciderOf names, at the start of a sentence, who made a stored decision that
// has no roles beside it (a waiver), from the name and the agent id it was
// stored with: an admin agent as AdminName does, the delivery desk, a person by
// the name shown. It is for display only: no rule reads it. A row without an
// agent id (from before qits-5274) is told by its name alone; an agent whose
// kind the name does not tell is called an agent, never a person. qits-idp names
// a commissioned token tok-<context_kind>-<context id>-…, a dynamic client dyn-….
func deciderOf(name string, agentID *string) string {
	id := "agent:" + cmp.Or(text(agentID), name)
	kind, machine := strings.CutPrefix(name, "tok-")
	if !machine {
		kind, machine = strings.CutPrefix(name, "dyn-")
	}
	switch {
	case machine && strings.HasPrefix(kind, kindDesk+"-"):
		return "The delivery desk"
	case machine && strings.HasPrefix(kind, kindWorkspaceAdmin+"-"):
		return "An admin agent (" + id + ")"
	case machine || agentID != nil:
		return "An agent (" + id + ")"
	case name == "" || uuid.Validate(name) == nil:
		return "A person" // no name to show: the subject of an account
	}
	return name
}

// approvingDesk says whether the caller proves the platform's delivery desk.
func (c Caller) approvingDesk() bool {
	a, ok := c.approverOf()
	return ok && slices.Contains(a.roles, roleDeskA)
}

// ownClientsOnly: no clients/ group but the token's own (clients/<sub>).
func (c Caller) ownClientsOnly() bool {
	for _, g := range c.Roles {
		if strings.HasPrefix(g, "clients/") && g != "clients/"+c.Subject {
			return false
		}
	}
	return true
}

func (c Caller) anyClients() bool {
	return slices.ContainsFunc(c.Roles, func(g string) bool { return strings.HasPrefix(g, "clients/") })
}

func other(alias, name string) []string {
	if alias == "" || alias == name {
		return nil
	}
	return []string{alias}
}

// heldOn are the roles the approver holds on request r: relative, and agent
// where r carries a branch the approver owns.
func (a approver) heldOn(ctx context.Context, q *store.Queries, r store.ReleaseRequest) ([]string, error) {
	held := a.relative(r)
	if a.owns == nil {
		return held, nil
	}
	carried, err := carriedBy(ctx, q, r)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(carried, a.owns) {
		held = append(held, roleAgentA)
	}
	return held, nil
}

// relative are the approver's roles as they read on request r: a role of
// r's own project loses its @<project> (Java ApprovalRole, AR:84-89).
func (a approver) relative(r store.ReleaseRequest) []string {
	out := make([]string, 0, len(a.roles))
	for _, role := range a.roles {
		kind, project, scoped := strings.Cut(role, "@")
		if scoped && ownProject(r, project) {
			role = kind
		}
		out = append(out, role)
	}
	slices.Sort(out)
	return out
}

// ownProject says whether project names r's project, by id or slug.
func ownProject(r store.ReleaseRequest, project string) bool {
	return project != "" && (project == r.ProjectID || r.ProjectSlug != nil && project == *r.ProjectSlug)
}

// qualifies says whether roles held relative to a request admit an
// approver for req: it holds a role req admits, and — for other approvers
// than admins — is none of the request's authors when req excludes them.
// An admin, a person or an admin agent, is never excluded from approval by
// authorship; author exclusion exists so an ordinary agent cannot approve its
// own change.
func qualifies(req Requirement, held, names, authors []string) bool {
	if req.ExcludesAuthors && !adminHeld(held) && slices.ContainsFunc(names, func(n string) bool { return slices.Contains(authors, n) }) {
		return false
	}
	return slices.ContainsFunc(held, func(r string) bool {
		// A requirement that admits a person admits an admin agent: Admits says
		// person alone, so those read before qits-5558 are answered alike.
		return slices.Contains(req.Admits, r) || r == roleAdminA && slices.Contains(req.Admits, rolePerson)
	})
}

// adminHeld says whether held has an admin's role: a person's or an admin agent's.
func adminHeld(held []string) bool {
	return slices.Contains(held, rolePerson) || slices.Contains(held, roleAdminA)
}
