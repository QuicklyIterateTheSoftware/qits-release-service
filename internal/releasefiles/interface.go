package releasefiles

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/nodehome"
)

// The types that this package and internal/nodehome share are declared there.
type (
	Ask      = nodehome.Ask
	Preparer = nodehome.Preparer
	Node     = nodehome.Node
	NotReady = nodehome.NotReady
	Failed   = nodehome.Failed
)

var _ nodehome.Files = (*Service)(nil)

// Nodes says which nodes releases run on; nodehome.Service does.
type Nodes interface {
	// Listed take new requests, Kept still have one. A node in neither loses its
	// preparer.
	Listed(ctx context.Context) ([]Node, error)
	Kept(ctx context.Context) ([]Node, error)
}

var _ Nodes = (*nodehome.Service)(nil)
