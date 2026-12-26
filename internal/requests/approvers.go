package requests

import (
	"context"
	"slices"
	"strings"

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
// "desk" for the platform's desk, "person" for a person.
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

// Person says whether the caller proves a person's sign-in, as an approval
// by a person does: a move past a node's bound is a person's (qits-4022).
func (c Caller) Person() bool { return c.person() }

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
// approver for req: it holds a role req admits, and — for non-person
// approvers — is none of the request's authors when req excludes them.
// A person (human) is never excluded from approval by authorship; author
// exclusion exists so an agent cannot approve its own change.
func qualifies(req Requirement, held, names, authors []string) bool {
	if req.ExcludesAuthors && !slices.Contains(held, rolePerson) && slices.ContainsFunc(names, func(n string) bool { return slices.Contains(authors, n) }) {
		return false
	}
	return slices.ContainsFunc(held, func(r string) bool { return slices.Contains(req.Admits, r) })
}
