// Package nodescontrol is a committed copy of nodes-control-goservice's golden
// masters, at v0.20261230.185954 (commit 586f282, ticket qits-5973), from project nodes.
//
// It is a copy because no repository of the project qits may name a module of
// another project in go.mod (qits-5163). nodes-control-goservice verifies this
// service's published pact in its own release (fetch deployed pacts), so the
// copy only has to describe what this service calls: the resources of the nodes
// and what each service may use there (qits-5764). It is refreshed by hand when
// those calls change, from the released module's golden-masters/ or the same
// directory at the release's tag.
package nodescontrol

import "embed"

// FS holds the golden-masters directory.
//
//go:embed all:golden-masters
var FS embed.FS
