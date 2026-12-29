package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

type theProjects struct {
	list []projects.Project
	ids  map[string]string // by slug
	err  error
}

func (p theProjects) Projects(context.Context) ([]projects.Project, error) { return p.list, p.err }

func (p theProjects) ProjectID(_ context.Context, slug string) (string, error) {
	if id := p.ids[slug]; id != "" || p.err != nil {
		return id, p.err
	}
	return "", projects.ErrNotFound
}

const (
	ciID       = "00000000-0000-4000-8000-0000000000c1"
	twinID     = "00000000-0000-4000-8000-0000000000c2"
	otherTwin  = "00000000-0000-4000-8000-0000000000c3"
	qitsID     = "00000000-0000-4000-8000-0000000000a1"
	otherID    = "00000000-0000-4000-8000-0000000000a2"
	freshID    = "00000000-0000-4000-8000-0000000000a4"
	freshRepo  = "00000000-0000-4000-8000-0000000000c4"
	unknownID  = "00000000-0000-4000-8000-0000000000ff"
	repoPrefix = "/release/api/repositories/"
	projPrefix = "/release/api/projects/"
)

// named is a service with two projects that both have a repository "twin",
// and one request in each repository, and a project "fresh" whose repository
// has none.
func named(t *testing.T) (*testkit.Env, map[string]requests.View) {
	env := testkit.Start(t)
	env.Deps.Requests.Projects = theProjects{list: []projects.Project{
		{Slug: "qits", Name: "Qits Platform"}, {Slug: "other", Name: "Same"}, {Slug: "empty", Name: "Same"}, {Slug: "fresh", Name: "Fresh One"}},
		ids: map[string]string{"qits": qitsID, "other": otherID, "fresh": freshID}}
	env.Githost.AddRepository(testkit.Repo{ID: freshRepo, ProjectID: freshID, ProjectSlug: "fresh", Name: "fresh-service", ShortSlug: "fr"})
	out := map[string]requests.View{}
	for _, r := range []testkit.Repo{
		{ID: ciID, ProjectID: qitsID, ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"},
		{ID: twinID, ProjectID: qitsID, ProjectSlug: "qits", Name: "twin", ShortSlug: "tw"},
		{ID: otherTwin, ProjectID: otherID, ProjectSlug: "other", Name: "twin", ShortSlug: "tw"},
	} {
		env.Githost.AddRepository(r)
		env.Githost.SetFile(r.ID, ".config/qits/release-requests.yml", "manual-review: true\n")
		env.Githost.Push(r.ID, "ticket/qits-1")
		a, err := env.Deps.Requests.Open(context.Background(), r.ID, "ticket/qits-1", "", requests.SystemCaller("tester"))
		if err != nil {
			t.Fatal(err)
		}
		out[r.ID] = a.Request
	}
	return env, out
}

// answered is what names r in an answer, and readable what names the request of
// one: its project and its qualified id, as two projects may share that one.
func answered(r requests.View) string { return *r.ProjectSlug + "/" + r.QualifiedID }

func readable(r map[string]any) string {
	slug, _ := r["projectSlug"].(string)
	qualifiedID, _ := r["qualifiedId"].(string)
	return slug + "/" + qualifiedID
}

func TestNamesInThePlaceOfIDs(t *testing.T) {
	env, all := named(t)
	c := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "ada", "credential_type": "cli"}, "qits:admin")}
	ci := all[ciID]
	for _, tc := range []struct {
		name, path string
		status     int
		// request is the one that is answered, or says a part of the message.
		request, says string
	}{
		{"ids", repoPrefix + ciID + "/release-requests/" + ci.ID, 200, answered(ci), ""},
		{"names", repoPrefix + "qits-ci-service/release-requests/" + ci.QualifiedID, 200, answered(ci), ""},
		{"names in the project", repoPrefix + "qits-ci-service/release-requests/" + strings.ToUpper(ci.QualifiedID) + "?project=qits", 200, answered(ci), ""},
		{"the project's name", repoPrefix + "qits-ci-service/release-requests/" + ci.ID + "?project=Qits+Platform", 200, answered(ci), ""},
		{"the start of the id", repoPrefix + "qits-ci-service/release-requests/" + ci.ID[:13], 200, answered(ci), ""},
		{"the request alone", repoPrefix + "-/release-requests/" + ci.QualifiedID, 200, answered(ci), ""},
		{"the open request", repoPrefix + "qits-ci-service/release-requests/open", 200, answered(ci), ""},
		{"a name of two projects, with one", repoPrefix + "twin/release-requests/open?project=other", 200, answered(all[otherTwin]), ""},
		{"a request of two projects, with one", repoPrefix + "-/release-requests/tw-rr-1?project=other", 200, answered(all[otherTwin]), ""},
		{"a project and a request", projPrefix + "qits/release-requests/" + ci.QualifiedID, 200, answered(ci), ""},

		{"a project without a request", projPrefix + "fresh/release-requests", 200, "", ""},
		{"its name", projPrefix + "Fresh%20One/release-requests", 200, "", ""},
		{"its steps", projPrefix + "Fresh%20One/steps", 200, "", ""},
		{"its repository", repoPrefix + "fresh-service/release-requests?project=Fresh+One", 200, "", ""},
		{"its repository's open request", repoPrefix + "fresh-service/release-requests/open?project=fresh", 404, "", "has no open release request"},
		{"its request of another project", repoPrefix + "-/release-requests/" + ci.QualifiedID + "?project=fresh", 404, "", ci.QualifiedID},

		{"an unknown repository", repoPrefix + "nobody/release-requests/open", 404, "", "No repository has the name or id nobody."},
		{"a repository of another project", repoPrefix + "qits-ci-service/release-requests/open?project=other", 404, "", "no repository with the name or id qits-ci-service"},
		{"an id of another project", repoPrefix + ciID + "/release-requests/open?project=other", 404, "", "no repository with the name or id " + ciID},
		{"an unknown request", repoPrefix + "qits-ci-service/release-requests/ci-rr-99", 404, "", "No release request ci-rr-99 in repository qits-ci-service."},
		{"an unknown request alone", repoPrefix + "-/release-requests/ci-rr-99?project=qits", 404, "", "No release request ci-rr-99 in project qits."},
		{"an unknown id", repoPrefix + ciID + "/release-requests/" + unknownID, 404, "", unknownID},
		{"a request of another project", repoPrefix + "-/release-requests/" + ci.QualifiedID + "?project=other", 404, "", ci.QualifiedID},
		{"an unknown project", projPrefix + "nowhere/release-requests", 404, "", "No project has the slug, name or id nowhere."},
		{"neither", repoPrefix + "-/release-requests/open", 400, "", "or its repository"},
		{"no request at all", repoPrefix + "-/release-requests", 400, "", "or its repository"},

		{"a name of two projects", repoPrefix + "twin/release-requests/open", 409, "", "qits/twin, other/twin"},
		{"a request of two projects", repoPrefix + "-/release-requests/tw-rr-1", 409, "", all[twinID].ID},
		{"a name of two projects' own", projPrefix + "Same/release-requests", 409, "", "other, empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := c.do("GET", tc.path, "")
			if code != tc.status {
				t.Fatalf("%d %v", code, got)
			}
			if tc.request != "" {
				if r, _ := got["request"].(map[string]any); readable(r) != tc.request {
					t.Fatalf("%v", got)
				}
			}
			if message, _ := got["message"].(string); !strings.Contains(message, tc.says) {
				t.Fatalf("%q", message)
			}
		})
	}

	// A project without a request is known by its name at qits-projects only.
	env.Deps.Requests.Projects = theProjects{err: errors.New("down")}
	if code, got := c.do("GET", projPrefix+"empty/release-requests", ""); code != http.StatusServiceUnavailable || got["code"] != "PROJECTS_UNAVAILABLE" {
		t.Fatalf("%d %v", code, got)
	}
	if code, _ := c.do("GET", projPrefix+"qits/release-requests", ""); code != http.StatusOK {
		t.Fatalf("a slug the requests hold: %d", code)
	}
	env.Githost.Answer(testkit.ReadRepositories, http.StatusServiceUnavailable, map[string]string{"error": "down"})
	if code, _ := c.do("GET", repoPrefix+"qits-ci-service/release-requests", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("a name while the githost is away: %d", code)
	}
	if code, _ := c.do("GET", repoPrefix+ciID+"/release-requests/"+ci.ID, ""); code != http.StatusOK {
		t.Fatalf("an id while the githost is away: %d", code)
	}
}

// A name passes no check that the id fails.
func TestNamesGiveNoRights(t *testing.T) {
	env, all := named(t)
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": "workspace", "project": otherID, "git_refs": []string{"refs/heads/*"}}, "qits:agent")}
	ci := all[ciID]
	for _, call := range []struct{ method, tail, body string }{
		{"POST", "/withdraw", `{}`}, {"POST", "/sources", `{"branch":"ticket/qits-1"}`}, {"PUT", "/deploy-hold", `{"hold":true}`},
		{"POST", "/approve", `{"mergedSha":"0000000000000000000000000000000000000001"}`}, {"POST", "/relocate", `{}`},
	} {
		want, _ := agent.do(call.method, repoPrefix+ciID+"/release-requests/"+ci.ID+call.tail, call.body)
		if want != http.StatusForbidden {
			t.Fatalf("%s by id: %d", call.tail, want)
		}
		for _, path := range []string{"qits-ci-service/release-requests/" + ci.QualifiedID, "-/release-requests/" + ci.QualifiedID, "qits-ci-service/release-requests/open"} {
			if code, got := agent.do(call.method, repoPrefix+path+call.tail+"?project=qits", call.body); code != http.StatusForbidden {
				t.Errorf("%s at %s: %d %v", call.tail, path, code, got)
			}
		}
	}
	// Its own project's name does not open another project's request.
	if code, got := agent.do("POST", repoPrefix+"-/release-requests/"+ci.QualifiedID+"/withdraw?project=other", `{}`); code != http.StatusNotFound {
		t.Errorf("%d %v", code, got)
	}
}

// The first request of a project, named by its slug or name: the caller's
// token is held to the project's id, which only qits-projects has.
func TestTheFirstRequestOfAProject(t *testing.T) {
	env, _ := named(t)
	env.Githost.Push(freshRepo, "ticket/fresh-1")
	agentOf := func(project string) client {
		return client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": "workspace", "project": project,
			"git_refs": []string{"refs/heads/ticket/fresh-1"}}, "qits:agent")}
	}
	const body = `{"branch":"ticket/fresh-1"}`
	there := repoPrefix + "fresh-service/release-requests?project=fresh"
	of := env.Deps.Requests.Projects.(theProjects)
	away := of
	away.err = errors.New("down")
	env.Deps.Requests.Projects = away
	if code, got := agentOf(freshID).do("POST", there, body); code != http.StatusServiceUnavailable || got["code"] != "PROJECTS_UNAVAILABLE" {
		t.Fatalf("while qits-projects is away: %d %v", code, got)
	}
	env.Deps.Requests.Projects = of
	for _, project := range []string{"fresh", "Fresh%20One"} {
		if code, got := agentOf(otherID).do("POST", projPrefix+project+"/parity/tickets", `{}`); code != http.StatusForbidden {
			t.Errorf("the parity of %s for another project's agent: %d %v", project, code, got)
		}
	}
	if code, got := agentOf("fresh").do("POST", there, `{"branch":"main"}`); code != http.StatusForbidden {
		t.Fatalf("a claim that is no id: %d %v", code, got)
	}
	code, got := agentOf(freshID).do("POST", repoPrefix+"fresh-service/release-requests?project=Fresh+One", body)
	if code != http.StatusOK || field(got, "request", "projectSlug") != "fresh" {
		t.Fatalf("%d %v", code, got)
	}
	var stored string
	if err := env.Deps.DB.QueryRow(context.Background(), `select project_id from release_request where repo_id = $1`, freshRepo).Scan(&stored); err != nil || stored != freshID {
		t.Fatalf("stored under %q: %v", stored, err)
	}
	env.Deps.Requests.Projects = away
	if code, got := agentOf(freshID).do("POST", repoPrefix+"-/release-requests/fr-rr-1/withdraw?project=fresh", `{}`); code != http.StatusOK {
		t.Fatalf("its own request, qits-projects away: %d %v", code, got)
	}
}

// An agent's branch in another project, through the served API and by the
// names the CLI sends (qits-5047): opened and rerun, while the cancel of a
// step and the move to another node stay in its own project.
func TestAnAgentsBranchInAnotherProject(t *testing.T) {
	env, _ := named(t)
	env.Githost.AddRepository(testkit.Repo{ID: "names-proof", ProjectID: otherID, ProjectSlug: "other", Name: "names-proof-goservice", ShortSlug: "np"})
	env.Githost.Push("names-proof", "epic/qits-4981")
	env.Githost.Push("names-proof", "ticket/other-1")
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": "workspace", "project": qitsID,
		"git_refs": []string{"refs/heads/epic/qits-4981"}}, "qits:agent")}
	const there, project = repoPrefix + "names-proof-goservice/release-requests", "?project=other"
	if code, got := agent.do("POST", there+project, `{"branch":"ticket/other-1"}`); code != http.StatusForbidden {
		t.Fatalf("a foreign branch: %d %v", code, got)
	}
	if code, got := agent.do("POST", there+project, `{"branch":"epic/qits-4981"}`); code != http.StatusOK {
		t.Fatalf("its own branch: %d %v", code, got)
	}
	if code, got := agent.do("GET", there+"/open"+project, ""); code != http.StatusOK {
		t.Fatalf("read: %d %v", code, got)
	}
	// Admitted, a rerun may still have nothing to run: only 403 is wrong.
	if code, got := agent.do("POST", there+"/open/pipeline/QA/rerun"+project, ""); code == http.StatusForbidden {
		t.Fatalf("rerun: %d %v", code, got)
	}
	if code, got := agent.do("POST", there+"/open/steps/1/rerun"+project, ""); code != http.StatusNotFound {
		t.Fatalf("rerun of no step: %d %v", code, got)
	}
	for _, tail := range []string{"/steps/1/cancel", "/relocate"} {
		if code, got := agent.do("POST", there+"/open"+tail+project, `{}`); code != http.StatusForbidden {
			t.Errorf("%s: %d %v", tail, code, got)
		}
	}
	if code, got := agent.do("POST", there+"/open/withdraw"+project, `{}`); code != http.StatusOK {
		t.Fatalf("withdraw: %d %v", code, got)
	}
}

func TestProjectListNarrowed(t *testing.T) {
	env, all := named(t)
	c := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "ada", "credential_type": "cli"}, "qits:admin")}
	if _, err := env.Deps.DB.Exec(context.Background(), `update release_request set state = 'FINALIZED', version = '1.0.0' where id = $1`, all[twinID].ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query  string
		status int
		want   []string
	}{
		{"", 200, []string{answered(all[ciID]), answered(all[twinID])}},
		{"limit=1", 200, []string{answered(all[ciID])}},
		{"repository=qits-ci-service", 200, []string{answered(all[ciID])}},
		{"repository=" + ciID, 200, []string{answered(all[ciID])}},
		{"repository=twin", 200, nil},
		{"repository=twin&state=all", 200, []string{answered(all[twinID])}},
		{"repository=twin&last=true", 200, []string{answered(all[twinID])}},
		{"last=true&limit=1", 200, []string{answered(all[ciID])}},
		{"repository=nobody", 404, nil},
		{"last=true&state=all", 400, nil},
		{"agent=nobody&state=all", 200, nil},
		{"last=true&agent=nobody", 400, nil},
		{"last=perhaps", 400, nil},
		{"limit=0", 400, nil},
		{"limit=x", 400, nil},
	} {
		code, got := c.do("GET", projPrefix+"qits/release-requests?"+tc.query, "")
		if code != tc.status {
			t.Errorf("%s: %d %v", tc.query, code, got)
			continue
		}
		var ids []string
		rows, _ := got["requests"].([]any)
		for _, r := range rows {
			ids = append(ids, readable(r.(map[string]any)))
		}
		if strings.Join(ids, " ") != strings.Join(tc.want, " ") {
			t.Errorf("%s: %v, want %v", tc.query, ids, tc.want)
		}
	}
	if code, got := c.do("GET", "/release/api/branch-deliveries?branch=ticket/qits-1&project="+url.QueryEscape("Qits Platform"), ""); code != http.StatusOK || got["branch"] != "ticket/qits-1" {
		t.Errorf("the deliveries of a project by name: %d %v", code, got)
	}
	// The branches of a work item, in every project.
	if code, got := c.do("GET", "/release/api/branch-deliveries/family?branch=ticket/qits-1", ""); code != http.StatusOK || got["branch"] != "ticket/qits-1" || got["deliveries"] == nil {
		t.Errorf("the family of a branch: %d %v", code, got)
	}
	if code, got := c.do("GET", "/release/api/branch-deliveries/family", ""); code != http.StatusBadRequest || got["message"] != "branch is required." {
		t.Errorf("the family of no branch: %d %v", code, got)
	}
}

// The list of all projects (qits-5418) is for every caller of a project's own
// list, whatever project its token names. A blank agent is refused: it is not
// every request.
func TestAnAgentsRequestsOfAllProjects(t *testing.T) {
	env, all := named(t)
	const agent = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8"
	if _, err := env.Deps.DB.Exec(context.Background(), `insert into release_request_participant (request_id, principal, agent_id) values ($1, 'tok-1', $2)`,
		all[ciID].ID, agent); err != nil {
		t.Fatal(err)
	}
	c := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "another"}, "qits:agent")}
	code, got := c.do("GET", "/release/api/release-requests?state=all&agent="+agent, "")
	rows, _ := got["requests"].([]any)
	if code != http.StatusOK || len(rows) != 1 || readable(rows[0].(map[string]any)) != answered(all[ciID]) {
		t.Fatalf("%d %v", code, got)
	}
	if code, got = c.do("GET", projPrefix+"qits/release-requests?state=all&agent="+agent, ""); code != http.StatusOK || len(got["requests"].([]any)) != 1 {
		t.Fatalf("the project's own list: %d %v", code, got)
	}
	for _, query := range []string{"agent=", "agent=%20", "agent=" + agent + "&limit=0", "agent=" + agent + "&state=nonsense"} {
		if code, got := c.do("GET", "/release/api/release-requests?"+query, ""); code != http.StatusBadRequest {
			t.Errorf("%q: %d %v", query, code, got)
		}
	}
}

// A decision names its fold: a sha, which must be the one the request is on,
// or current. The answer and the record have the fold's own sha.
func TestDecisionNamesItsFold(t *testing.T) {
	env, all := named(t)
	c := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "ada", "credential_type": "cli"}, "qits:admin")}
	path := repoPrefix + "-/release-requests/" + all[ciID].QualifiedID
	judged := *all[ciID].MergedSha
	env.Githost.Push(ciID, "ticket/qits-2")
	_, got := c.do("POST", path+"/sources", `{"branch":"ticket/qits-2"}`)
	now, _ := field(got, "request", "mergedSha").(string)
	if now == "" || now == judged {
		t.Fatalf("no new fold: %v", got)
	}
	for _, verb := range []string{"/approve", "/decline"} {
		for body, want := range map[string]int{`{}`: 400, `{"mergedSha":""}`: 400, `{"mergedSha":"` + judged + `"}`: 409} {
			if code, got := c.do("POST", path+verb, body); code != want {
				t.Errorf("%s %s: %d %v", verb, body, code, got)
			}
		}
	}
	twin := repoPrefix + "-/release-requests/" + all[twinID].QualifiedID
	for _, d := range []struct{ path, project, verb, sha, state string }{
		{path, "qits", "approve", now, "APPROVED"},
		{twin, "qits", "decline", *all[twinID].MergedSha, "DECLINED"},
	} {
		code, got := c.do("POST", d.path+"/"+d.verb+"?project="+d.project, `{"mergedSha":"current","note":"read it"}`)
		if code != http.StatusOK || field(got, "request", "approvalState") != d.state || field(got, "request", "mergedSha") != d.sha {
			t.Fatalf("%s: %d %v", d.verb, code, got)
		}
		_, got = c.do("GET", d.path+"/approvals?project="+d.project, "")
		rows, _ := got["approvals"].([]any)
		if len(rows) != 1 || field(rows[0].(map[string]any), "mergedSha") != d.sha || field(rows[0].(map[string]any), "decision") != d.state {
			t.Fatalf("%s is recorded as %v", d.verb, rows)
		}
	}
}

// A text that is no name reaches neither the database nor another service.
func TestNoNameAsksNobody(t *testing.T) {
	env, all := named(t)
	asked := &countingProjects{}
	env.Deps.Requests.Projects = asked
	env.Githost.Answer(testkit.ReadRepositories, http.StatusServiceUnavailable, map[string]string{"error": "down"})
	c := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "ada", "credential_type": "cli"}, "qits:admin")}
	long := strings.Repeat("a", 300)
	for _, bad := range []string{"%2E%2E", "%2E%2E%2Ftags", "a%2Fb", "a%00b", "a%0Ab", "a%3Fb", "%25", "%20", "%27%20or%201=1", long} {
		for _, path := range []string{
			repoPrefix + bad + "/release-requests",
			repoPrefix + bad + "/release-requests/open?project=qits",
			repoPrefix + "-/release-requests/" + bad,
			repoPrefix + ciID + "/release-requests/" + bad,
			repoPrefix + "-/release-requests/-/steps/" + bad + "/log",
			projPrefix + "qits/release-requests?repository=" + bad,
		} {
			if code, got := c.do("GET", path, ""); code != http.StatusNotFound {
				t.Errorf("%s: %d %v", path, code, got)
			}
		}
	}
	for _, bad := range []string{"%2E%2E", "a%00b", "a%0Ab", "%2Fetc", long} {
		if code, got := c.do("GET", projPrefix+bad+"/release-requests", ""); code != http.StatusNotFound {
			t.Errorf("project %s: %d %v", bad, code, got)
		}
		if code, got := c.do("GET", repoPrefix+ciID+"/release-requests/"+all[ciID].ID+"?project="+bad, ""); code != http.StatusNotFound {
			t.Errorf("project %s: %d %v", bad, code, got)
		}
	}
	if asked.n != 0 {
		t.Errorf("qits-projects was asked %d times", asked.n)
	}
}

type countingProjects struct{ n int }

func (p *countingProjects) Projects(context.Context) ([]projects.Project, error) {
	p.n++
	return nil, nil
}

func (p *countingProjects) ProjectID(context.Context, string) (string, error) {
	p.n++
	return "", projects.ErrNotFound
}
