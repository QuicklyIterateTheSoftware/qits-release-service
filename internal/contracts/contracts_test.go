// Package contracts_test holds this service to the platform's contract
// tooling (qits-integrations-golib contracts): the OpenAPI document, this
// service's own consumer pacts and the call guard. The service declares;
// the library does the work.
//
// Not here yet: the verification of the consumers' pacts and the replay of
// golden masters. No consumer has a pact with this service yet, and the
// OpenAPI document stays in docs/planned while routes still answer 501.
package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-release-service/docs"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// TestOpenAPI keeps the OpenAPI document in step with the routes.
func TestOpenAPI(t *testing.T) {
	env := testkit.Start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		File:     docs.OpenAPIFile,
		Register: func(m contracts.Mux) { env.Register(app.Mux(m)) },
	})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters (their modules in go.mod): the platform
// libraries' kits, and this service's own calls to the githost.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: requests.ListenerID, Names: []string{requests.NamePublishCommit, requests.NameDeleteBranch}},
			},
		}),
		githostPact(t),
	}
}

// githostPact is this service's calls to the githost (internal/githost), one
// row per call and recorded answer it reads.
//
// Not pacted: getCommitFileDiff (…/changes/diff), because the githost
// recorded it only without a parent, and this service always sends the
// fold's base as parent. A pact without a recording would bind nothing the
// githost has promised.
func githostPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	const client = "internal/githost.Client.do"
	on := func(base string) *githost.Client { return &githost.Client{BaseURL: base, HTTP: http.DefaultClient} }
	open := contracts.OnOperation("createReleaseRequest")
	fold := contracts.OnEvent(requests.NamePublishCommit)
	expect := func(err error, want error) error {
		if !errors.Is(err, want) {
			return fmt.Errorf("got %v, want %v", err, want)
		}
		return nil
	}
	// merge is the fold's merge as the fold asks it: main first, then the
	// branch, rebuilt from the sources onto the state's target.
	merge := func(op contracts.Operation) githost.Merge {
		return githost.Merge{
			Target: op.Params["target"], Sources: []string{"refs/heads/main", "refs/heads/" + op.Params["source"]},
			Message: "Release request c-rr-1: " + op.Params["source"], Author: githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"},
			ProjectID: op.Params["projectId"], RepoName: op.Params["repoName"], VersionPins: true, GitlinkPins: true, Rebuild: true,
		}
	}
	mergeRow := func(state string, consumes, exact []string, check func(githost.MergeResult, error) error) contracts.GoldenRow {
		op, err := gm.Operation(state, "mergeBranches")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(merge(op))
		return contracts.GoldenRow{
			Trigger: fold, State: state, OperationID: "mergeBranches", Client: client, Consumes: consumes, Exact: exact,
			Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return check(on(base).Merge(ctx, op.Params["repositoryId"], merge(op)))
			},
		}
	}
	wrapper := "a wrapper repository moving a submodule"
	commit := []string{"commits[].hash", "commits[].shortHash", "commits[].author", "commits[].email", "commits[].date",
		"commits[].message", "commits[].files", "commits[].parents"}
	change := []string{"files[].path", "files[].changeType", "files[].oldMode", "files[].newMode", "files[].oldSha", "files[].newSha"}
	return gm.Pact(t, "qits-release-service", nil,
		contracts.GoldenRow{
			Trigger: open, State: "a project with repository rows", OperationID: "getRepositoryRecord", Client: client,
			Consumes: []string{"repository.id", "repository.projectId", "repository.projectSlug", "repository.name",
				"repository.mainBranch", "repository.archetype", "repository.shortSlug", "repository.archived"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := on(base).Repository(ctx, op.Params["repositoryId"])
				if err == nil && (r.ShortSlug == nil || r.Name == nil) {
					err = errors.New("no short slug or name")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The fields every recorded row fills: the second row has no name,
			// which the Go kit cannot bind yet.
			Trigger: open, State: "a project with repository rows", OperationID: "listProjectRepositoryRecords", Client: client,
			Consumes: []string{"repositories[].id", "repositories[].projectId", "repositories[].archetype"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				rows, err := on(base).ProjectRepositories(ctx, op.Params["projectId"])
				if err == nil && len(rows) == 0 {
					err = errors.New("no repository")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: open, State: "a repository with files on main", OperationID: "getRepositoryFile", Client: client,
			Consumes: []string{"binary", "content"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).File(ctx, op.Params["repositoryId"], op.Params["rev"], op.Params["path"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: open, State: "a repository missing the requested path", OperationID: "getRepositoryFile", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).File(ctx, op.Params["repositoryId"], op.Params["rev"], op.Params["path"])
				return expect(err, githost.ErrNotFound)
			},
		},
		contracts.GoldenRow{
			// The base of a fold whose heads name no commit for main.
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: "a repository with a side branch",
			OperationID: "getBranch", Client: client, Consumes: []string{"sha"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Branch(ctx, op.Params["repositoryId"], op.Params["branch"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: "a repository without the given branch",
			OperationID: "getBranch", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Branch(ctx, op.Params["repositoryId"], op.Params["branch"])
				return expect(err, githost.ErrNotFound)
			},
		},
		mergeRow("a repository with a branch to fold", []string{"outcome", "sha", "parents", "skipped"}, []string{"outcome"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.Merged {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		mergeRow("a repository with a branch that conflicts with main", []string{"error", "target", "conflicts[].path",
			"conflicts[].head", "conflicts[].headSha", "conflicts[].reason", "conflicts[].kind", "conflicts[].base",
			"conflicts[].ours", "conflicts[].theirs"}, []string{"error"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.Conflicted {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		mergeRow("a repository without the branch to fold", []string{"error", "detail"}, []string{"error"},
			func(r githost.MergeResult, err error) error {
				if err == nil && r.Outcome != githost.MissingSource {
					err = fmt.Errorf("outcome %s", r.Outcome)
				}
				return err
			}),
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestCommits"), State: wrapper, OperationID: "listBranchCommits",
			Client: client, Consumes: append(commit, "truncated"),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Log(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseRequestChanges"), State: wrapper, OperationID: "listCommitChanges",
			Client: client, Consumes: append(change, "truncated", "total"),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Changes(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestSubmoduleChanges"), State: wrapper, OperationID: "getSubmoduleChanges",
			Client: client,
			// An added file has no old side, which the Go kit cannot bind yet:
			// the files' fields every recorded element fills.
			Consumes: append([]string{"path", "repositoryId", "name", "oldSha", "newSha", "truncated",
				"files[].path", "files[].changeType", "files[].newMode", "files[].newSha"}, commit...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Submodule(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"], op.Params["path"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestSubmoduleChangeDiff"), State: wrapper, OperationID: "getSubmoduleFileDiff",
			Client: client, Consumes: []string{"path", "changeType", "diff", "truncated"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).SubmoduleDiff(ctx, op.Params["repositoryId"], op.Params["commit"], op.Params["parent"], op.Params["path"], op.Params["file"])
				return err
			},
		},
	)
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t)})
}
