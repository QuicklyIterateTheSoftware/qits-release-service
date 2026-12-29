package releasefiles

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Ask is a release request's container on one node.
type Ask struct {
	// NodeID is the node's id, which is its target's in qits-system.
	NodeID, NodeName string
	// ContainerID is the id the container has or gets at nodes-control.
	ContainerID string
	// WorkKey names the request's directory, OwnerRef its container.
	WorkKey, OwnerRef string
	Spec              target.Spec
}

// Preparer is the standing preparer of a node. Its state and memory are nodes-control's
// to say, by ContainerID.
type Preparer struct {
	// ContainerID is "" as long as none was asked for.
	NodeID, ContainerID string
	// Replacing: it is about to be exchanged, or still is the one from before. No command
	// starts in it (target.ReplacingDetail).
	Replacing bool
	// Why is why it does not run, for people.
	Why string
}

// Node is a node of nodes-control.
type Node struct{ ID, Name string }

// Nodes says which nodes releases run on.
type Nodes interface {
	// Listed take new requests, Kept still have one. A node in neither loses its
	// preparer.
	Listed(ctx context.Context) ([]Node, error)
	Kept(ctx context.Context) ([]Node, error)
}

// NotReady is an answer that comes later: the caller asks again.
type NotReady struct{ Why string }

func (e *NotReady) Error() string { return e.Why }
