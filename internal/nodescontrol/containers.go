package nodescontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// The states of a container (contract, section 14.2) that this service tells apart.
const (
	StateRunning  = "running"
	StateStopped  = "stopped"
	StateExited   = "exited"
	StateFailed   = "failed"
	StateGone     = "gone"
	StateEnding   = "ending"
	StateNodeAway = "node-away"
)

// The codes of refusals that this service tells apart (section 14.1).
const (
	CodeUnknownContainer = "unknown-container"
	CodeUnknownVolume    = "unknown-volume"
	CodeNoSpace          = "no-space"
	CodeNodeUnfit        = "node-unfit"
	CodeEnded            = "ended"
	CodeSecretsLost      = "secrets-lost"
)

// Problem is a refusal with a code: nodes-control did not do what was asked.
type Problem struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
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
	Name string `json:"name"`
	Path string `json:"path"`
}

// Restart is Docker's restart policy.
type Restart struct {
	Policy string `json:"policy"`
}

// RegistryLogin is for the pull of the image. It is never logged.
type RegistryLogin struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (RegistryLogin) String() string { return "RegistryLogin[...]" }

// GoString keeps the password out of %#v too.
func (l RegistryLogin) GoString() string { return l.String() }

// Request is the wanted container (ContainerRequest), as far as this service uses
// it. Secrets and RegistryLogin are in no answer of nodes-control, and Request
// prints without them.
type Request struct {
	Consumer           string            `json:"consumer"`
	Reference          string            `json:"reference"`
	MemoryMB           int               `json:"memoryMb"`
	Node               string            `json:"node"`
	Image              string            `json:"image"`
	RegistryLogin      *RegistryLogin    `json:"registryLogin,omitempty"`
	Entrypoint         []string          `json:"entrypoint,omitempty"`
	Command            []string          `json:"command,omitempty"`
	User               string            `json:"user"`
	Environment        map[string]string `json:"environment,omitempty"`
	Secrets            map[string]string `json:"secrets,omitempty"`
	Network            string            `json:"network,omitempty"`
	Restart            *Restart          `json:"restart,omitempty"`
	Init               bool              `json:"init,omitempty"`
	StopTimeoutSeconds int               `json:"stopTimeoutSeconds,omitempty"`
	DropCapabilities   bool              `json:"dropCapabilities,omitempty"`
	ImageBuilds        bool              `json:"imageBuilds,omitempty"`
	ProcessSandbox     bool              `json:"processSandbox,omitempty"`
	Volumes            []Mount           `json:"volumes,omitempty"`
	SharedVolumes      []Mount           `json:"sharedVolumes,omitempty"`
}

func (r Request) String() string {
	return fmt.Sprintf("Request[%s %q on %s, %s]", r.Consumer, r.Reference, r.Node, r.Image)
}

// GoString keeps the secrets out of %#v too.
func (r Request) GoString() string { return r.String() }

// Container is what nodes-control shows of one, as far as this service reads it.
type Container struct {
	ID   string `json:"id"`
	Node struct {
		ID     string `json:"id"`
		Target string `json:"target"`
	} `json:"node"`
	MemoryMB   int    `json:"memoryMb"`
	Generation int64  `json:"generation"`
	Wanted     string `json:"wanted"`
	State      string `json:"state"`
	// Problem is why it failed, or what else is wrong with it.
	Problem *string `json:"problem"`
	// Inspect is Docker's own document, null before it is there.
	Inspect json.RawMessage `json:"inspect"`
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
