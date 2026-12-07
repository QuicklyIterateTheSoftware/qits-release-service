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
	"testing"

	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-release-service/docs"
	"qits.wohlben.eu/qits-release-service/internal/app"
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

// ownPacts are this service's calls to other services: all of them made by
// the platform libraries, so all of them are the libraries' kits, built from
// the providers' golden masters (their modules in go.mod).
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
	}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t), Excluded: map[string]string{
		"internal/githost.Client.do": "the calls to the githost (its repository row, a project's repositories, a file, " +
			"a branch, the fold's merge; qits-3375): qits-githost-goservice publishes its golden masters for maven and " +
			"npm only, so no Go pact can be built from them; adding go to its golden-masters.packages lets a pact replace this",
	}})
}
