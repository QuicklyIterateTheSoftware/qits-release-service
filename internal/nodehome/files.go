package nodehome

import (
	"context"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Ask is a release request's container on one node.
type Ask struct {
	// NodeID is the node's id.
	NodeID, NodeName string
	// ContainerID is the id that the container is asked for with.
	ContainerID string
	WorkKey     string
	OwnerRef    string
	// Spec has the image by its digest, the user, and the environment with the step
	// daemon's variables and its token.
	Spec target.Spec
}

// Node is a node by its id and its target's name.
type Node struct{ ID, Name string }

// Preparer is the standing preparer of a node at nodes-control.
type Preparer struct {
	NodeID string
	// ContainerID is "" before it was asked for.
	ContainerID string
	// Replacing: it is about to be exchanged, so it takes no new command.
	Replacing bool
	// Why says why it does not run; "" when nothing is known against it.
	Why string
}

// NotReady says that a node cannot do it now, and why; it is asked again.
type NotReady struct{ Why string }

func (e *NotReady) Error() string { return e.Why }

// Failed says that what a request needs on its node fails again and again, and why: its step
// fails, so that somebody looks.
type Failed struct{ Why string }

func (e *Failed) Error() string { return e.Why }

// Files is what is in a request's container and around it: its request, its directory,
// the caches, and the preparers of the nodes.
type Files interface {
	// Request is the whole request but for Node, MemoryMB and RegistryLogin. It only
	// reads. For the same Ask the Secrets are the same.
	Request(ctx context.Context, a Ask) (nodescontrol.Request, error)
	// Prepare makes the directory and what has to be in it before the container starts.
	// Asked again, it keeps what is there. *NotReady while it is on its way,
	// *Failed when it goes on failing.
	Prepare(ctx context.Context, a Ask) error
	// Delete has the directory deleted. It is called once no container of the request is
	// on the node any more. *NotReady: not yet.
	Delete(ctx context.Context, nodeID, workKey string) error
	// Ready is nil when the node can take a request, else *NotReady.
	Ready(ctx context.Context, nodeID string) error
	Preparer(ctx context.Context, nodeID string) (Preparer, error)
	Preparers(ctx context.Context) ([]Preparer, error)
	// Sync exchanges the preparers for ones of a newer image, each once nothing runs in it.
	Sync(ctx context.Context) error
	// Pending says that an exchange on the node waits.
	Pending(ctx context.Context, nodeID string) bool
}

// Root is where the directories of the requests are on a node.
const Root = workspacefill.Releases

// Directory is the directory of a request on its node, and the name of its volume. It
// begins with a slash, which no name of a Docker volume does.
func Directory(workKey string) string { return workspacefill.ReleaseDirectory(workKey) }
