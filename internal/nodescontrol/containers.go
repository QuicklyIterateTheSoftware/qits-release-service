package nodescontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The states of a container (contract, section 14.2) that this service tells apart.
const (
	StateWaiting    = "waiting"
	StatePulling    = "pulling"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateStopping   = "stopping"
	StateStopped    = "stopped"
	StateExited     = "exited"
	StateFailed     = "failed"
	StateGone       = "gone"
	StateEnding     = "ending"
	StateNodeAway   = "node-away"
)

// The codes of refusals that this service tells apart (section 14.1).
const (
	CodeUnknownContainer = "unknown-container"
	CodeUnknownVolume    = "unknown-volume"
	CodeNoSpace          = "no-space"
	CodeNodeUnfit        = "node-unfit"
	CodeEnded            = "ended"
	CodeSecretsLost      = "secrets-lost"
	// CodeTooLarge has nothing to do with memory, and nothing tells when it is over.
	CodeTooLarge         = "too-large"
	CodeInvalidRequest   = "invalid-request"
	CodeUnknownNode      = "unknown-node"
	CodeDirectoryRefused = "directory-refused"
)

// Problem is a refusal with a code: nodes-control did not do what was asked.
type Problem struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	// The rest is of CodeNoSpace. FreeMemoryNeededMB is how much a node that counts has
	// to have free before asking again helps: each of Nodes, else Node, else any. Without
	// it an allotment is the reason, or the turn of another service, and free memory
	// does not help.
	Node               string   `json:"node"`
	Nodes              []string `json:"nodes"`
	FreeMemoryNeededMB *int64   `json:"freeMemoryNeededMb"`
	// Maintenance are the nodes that could take it but for a maintenance.
	Maintenance []struct {
		Node   NodeRef    `json:"node"`
		Until  *time.Time `json:"until"`
		Reason *string    `json:"reason"`
	} `json:"maintenance"`
}

// AsProblem is the refusal in err.
func AsProblem(err error) (*Problem, bool) { return errors.AsType[*Problem](err) }

// NodeRef names a node: its id, which is its target's, and the target's name.
type NodeRef struct {
	ID     string `json:"id"`
	Target string `json:"target"`
}

func (p *Problem) Error() string {
	return fmt.Sprintf("nodes-control refused with %d %s: %s", p.Status, p.Code, p.Message)
}

// Is says whether err is a refusal with code.
func Is(err error, code string) bool {
	p, ok := errors.AsType[*Problem](err)
	return ok && p.Code == code
}

// Refused says whether err is a refusal at all: then nothing was changed.
func Refused(err error) bool {
	_, ok := errors.AsType[*Problem](err)
	return ok
}

// Mount is a volume at a path of the container.
type Mount struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Subpath  string `json:"subpath,omitempty"`
}

// Directory is a directory of the node itself: either a managed directory named below
// /srv/<project>/<component>/<name> (Name, requiring Component on the request), or a
// source path below /srv/<project> (Source). Mutually exclusive. A missing source fails
// the container, unless Create has Docker/nodes-agent make it.
type Directory struct {
	Name     string `json:"name,omitempty"`
	Source   string `json:"source,omitempty"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Create   bool   `json:"create,omitempty"`
	Cache    bool   `json:"cache,omitempty"`
}

// Tmpfs is a directory in memory. What is in it counts as memory of the container.
type Tmpfs struct {
	Path   string `json:"path"`
	SizeMB int    `json:"sizeMb"`
}

// Restart is Docker's restart policy.
type Restart struct {
	Policy string `json:"policy"`
}

// RegistryLogin is for the pull of the image. It is never logged.
type RegistryLogin struct {
	Username string `json:"username"`
	Password string `json:"password"`
	// TokenID is what the password is deleted by; nodes-control does not hear of it.
	TokenID string `json:"-"`
}

func (RegistryLogin) String() string { return "RegistryLogin[...]" }

// GoString keeps the password out of %#v too.
func (l RegistryLogin) GoString() string { return l.String() }

// Request is the wanted container (ContainerRequest), as far as this service uses
// it. Secrets and RegistryLogin are in no answer of nodes-control, and Request
// prints without them.
type Request struct {
	Consumer           string            `json:"consumer"`
	Project            string            `json:"project,omitempty"`
	Component          string            `json:"component,omitempty"`
	Reference          string            `json:"reference"`
	MemoryMB           int               `json:"memoryMb"`
	SwapMB             int               `json:"swapMb,omitempty"`
	Node               string            `json:"node"`
	Image              string            `json:"image"`
	RegistryLogin      *RegistryLogin    `json:"registryLogin,omitempty"`
	Entrypoint         []string          `json:"entrypoint,omitempty"`
	Command            []string          `json:"command,omitempty"`
	User               string            `json:"user"`
	Groups             []string          `json:"groups,omitempty"`
	Environment        map[string]string `json:"environment,omitempty"`
	Secrets            map[string]string `json:"secrets,omitempty"`
	Network            string            `json:"network,omitempty"`
	Devices            []string          `json:"devices,omitempty"`
	Restart            *Restart          `json:"restart,omitempty"`
	Init               bool              `json:"init,omitempty"`
	SharedMemoryMB     int               `json:"sharedMemoryMb,omitempty"`
	Tmpfs              []Tmpfs           `json:"tmpfs,omitempty"`
	StopTimeoutSeconds int               `json:"stopTimeoutSeconds,omitempty"`
	DropCapabilities   bool              `json:"dropCapabilities,omitempty"`
	NoNewPrivileges    bool              `json:"noNewPrivileges,omitempty"`
	Job                bool              `json:"job,omitempty"`
	ImageBuilds        bool              `json:"imageBuilds,omitempty"`
	ProcessSandbox     bool              `json:"processSandbox,omitempty"`
	Volumes            []Mount           `json:"volumes,omitempty"`
	SharedVolumes      []Mount           `json:"sharedVolumes,omitempty"`
	Directories        []Directory       `json:"directories,omitempty"`
}

func (r Request) String() string {
	return fmt.Sprintf("Request[%s %q on %s, %s]", r.Consumer, r.Reference, r.Node, r.Image)
}

// GoString keeps the secrets out of %#v too.
func (r Request) GoString() string { return r.String() }

// Container is what nodes-control shows of one, as far as this service reads it.
type Container struct {
	ID   string  `json:"id"`
	Node NodeRef `json:"node"`
	// MemoryMB is the wanted limit, MemoryChange its number, and MemoryInForce the
	// limit that is set on the machine; nil while nobody knows it (section 14.4).
	MemoryMB      int            `json:"memoryMb"`
	MemoryChange  int64          `json:"memoryChange"`
	MemoryInForce *MemoryInForce `json:"memoryInForce"`
	// MemoryWaits is why a lower limit is not in force yet; nil when nothing waits.
	MemoryWaits *MemoryWaits `json:"memoryWaits"`
	Generation  int64        `json:"generation"`
	Wanted      string       `json:"wanted"`
	State       string       `json:"state"`
	// LastState is the state before node-away, and StateSince since when it has State.
	LastState   *string   `json:"lastState"`
	StateSince  time.Time `json:"stateSince"`
	ExitCode    *int      `json:"exitCode"`
	OutOfMemory bool      `json:"outOfMemory"`
	// Problem is why it failed, or what else is wrong with it.
	Problem *string `json:"problem"`
	// Inspect is Docker's own document, null before it is there.
	Inspect json.RawMessage `json:"inspect"`
}

// MemoryInForce is a limit that Docker has confirmed. Change is nil when the agent does
// not know which change set it.
type MemoryInForce struct {
	MemoryMB int    `json:"memoryMb"`
	Change   *int64 `json:"change"`
}

// MemoryWaits says why a lower limit waits, and which one counts for the node meanwhile.
type MemoryWaits struct {
	CountedMB int    `json:"countedMb"`
	Reason    string `json:"reason"`
}

// LimitMB is the memory that the container may certainly use now: 0 while that is not
// known. A lower limit may come into force at any moment, so it counts at once; a higher
// one only when it is in force. With more than one change under way the ones between are
// not known, and nothing is certain.
func (c Container) LimitMB() int {
	f := c.MemoryInForce
	switch {
	case f == nil || f.Change == nil:
		return 0
	case *f.Change >= c.MemoryChange:
		return f.MemoryMB
	case *f.Change == c.MemoryChange-1:
		return min(f.MemoryMB, c.MemoryMB)
	}
	return 0
}

// Confirmed says that the node has set the newest limit.
func (c Container) Confirmed() bool {
	f := c.MemoryInForce
	return f != nil && f.Change != nil && *f.Change >= c.MemoryChange
}

// DockerName is the container's name on its node, by which the other containers of
// its network find it; "" while it is not known.
func (c Container) DockerName() string {
	var doc struct{ Name string }
	if len(c.Inspect) == 0 || json.Unmarshal(c.Inspect, &doc) != nil {
		return ""
	}
	return strings.TrimPrefix(doc.Name, "/")
}

func containerPath(id string) string { return "/nodes/api/containers/" + url.PathEscape(id) }

// Put requests the container id, or changes the request. The same request again
// changes nothing.
func (c *Client) Put(ctx context.Context, id string, r Request) (Container, error) {
	var out Container
	return out, c.do(ctx, http.MethodPut, containerPath(id), r, &out)
}

// Container reads one; found is false when nodes-control has none with that id.
func (c *Client) Container(ctx context.Context, id string) (out Container, found bool, err error) {
	err = c.do(ctx, http.MethodGet, containerPath(id), nil, &out)
	if Is(err, CodeUnknownContainer) {
		return Container{}, false, nil
	}
	return out, err == nil, err
}

// Start starts one that ended, failed or went, with the same request and volumes.
func (c *Client) Start(ctx context.Context, id string) (Container, error) {
	var out Container
	return out, c.do(ctx, http.MethodPost, containerPath(id)+"/start", nil, &out)
}

// SetMemory changes the memory of one without a restart.
func (c *Client) SetMemory(ctx context.Context, id string, mb int) (Container, error) {
	var out Container
	return out, c.do(ctx, http.MethodPut, containerPath(id)+"/memory", map[string]int{"memoryMb": mb}, &out)
}

// Stop stops one; it stays, with its request and its volumes.
func (c *Client) Stop(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, containerPath(id)+"/stop", nil, nil)
}

// RemoveVolume removes a volume of one that was stopped, with everything in it, as soon as
// nothing uses it any more. No error when it has none of that name (any more).
func (c *Client) RemoveVolume(ctx context.Context, id, name string) error {
	err := c.do(ctx, http.MethodDelete, containerPath(id)+"/volumes/"+url.PathEscape(name), nil, nil)
	if Is(err, CodeUnknownVolume) {
		return nil
	}
	return err
}

// GiveUp ends one for good; found is false when nodes-control has none with that id.
func (c *Client) GiveUp(ctx context.Context, id string) (found bool, err error) {
	err = c.do(ctx, http.MethodDelete, containerPath(id), nil, nil)
	if Is(err, CodeUnknownContainer) {
		return false, nil
	}
	return err == nil, err
}

// ImageCache is the address of the image registry of node's mirror, for the
// containers of the node; "" while the mirror has said none.
func (c *Client) ImageCache(ctx context.Context, node string) (string, error) {
	var out struct {
		Reported *struct {
			Addresses *struct {
				Images string `json:"images"`
			} `json:"addresses"`
		} `json:"reported"`
	}
	if err := c.do(ctx, http.MethodGet, "/nodes/api/nodes/"+url.PathEscape(node)+"/mirror", nil, &out); err != nil {
		return "", err
	}
	if out.Reported == nil || out.Reported.Addresses == nil {
		return "", nil
	}
	return out.Reported.Addresses.Images, nil
}
