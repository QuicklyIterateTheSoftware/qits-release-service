// Package nodescontrol is this service's client of nodes-control, the control
// service of the nodes (project nodes; its docs/contract.md, section 14). It has
// only what this service asks: how loaded each node is, and what this service may
// still use of its memory (qits-5764); and the containers of its image builders
// (qits-5760, containers.go). There is no published client that a
// repository of the project qits may name (qits-5177).
package nodescontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// StateCurrent is the state of resources that are at most 60 s old.
const StateCurrent = "current"

// Client calls nodes-control.
type Client struct {
	// BaseURL is its origin, e.g. https://nodes.<domain>.
	BaseURL string
	// HTTP makes the calls; it adds the bearer.
	HTTP *http.Client
}

// New is a client of nodes-control at base, sending the bearer of tokens.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: 5 * time.Second}}
}

// Resources is what the agent of a node last measured (NodeResources).
type Resources struct {
	// NodeID is the id of its target.
	NodeID string `json:"nodeId"`
	Target string `json:"target"`
	// State is current, out-of-date or missing.
	State string `json:"state"`
	// AgeSeconds is how long before the answer all this arrived, in whole seconds. The load
	// was taken up to about 5 s before that.
	AgeSeconds *int64 `json:"ageSeconds"`
	// ContainerMemory and Load are nil while they are not known.
	ContainerMemory *ContainerMemory `json:"containerMemory"`
	Load            *Load            `json:"load"`
	FileSystems     []FileSystem     `json:"fileSystems"`
}

// FileSystem is one of a node's file systems on block devices.
type FileSystem struct {
	MountPoint     string `json:"mountPoint"`
	SizeBytes      int64  `json:"sizeBytes"`
	AvailableBytes int64  `json:"availableBytes"`
}

// ContainerMemory is how the memory of a node is given to containers.
type ContainerMemory struct {
	// FreeBytes is the largest limit a new container can have there, whoever asks.
	FreeBytes int64 `json:"freeBytes"`
	// UsableBytes is what all containers together may have.
	UsableBytes int64 `json:"usableBytes"`
	// LimitsBytes are the limits of all containers there, whatever they use, and OthersBytes
	// what everything uses that is no container of nodes-control.
	LimitsBytes int64 `json:"limitsBytes"`
	OthersBytes int64 `json:"othersBytes"`
}

// Load is how much a machine has to do. Each part is nil while it is not known,
// which is never the same as idle.
type Load struct {
	// Seconds is over how many seconds Busy is averaged.
	Seconds *int         `json:"seconds"`
	Average *LoadAverage `json:"average"`
	Busy    *LoadBusy    `json:"busy"`
	Waiting *LoadWaiting `json:"waiting"`
}

// LoadWaiting is how long work had to wait, in percent of the time. Each is nil while it
// is not known.
type LoadWaiting struct {
	CPUPercent *float64 `json:"cpuPercent"`
	// IOPercent: something waited for a disk. AllIOPercent: everything that had work
	// did, so nothing went on.
	IOPercent    *float64 `json:"ioPercent"`
	AllIOPercent *float64 `json:"allIoPercent"`
}

// LoadAverage is Linux's load average: what waits for a disk counts like what
// waits for a processor.
type LoadAverage struct {
	OneMinute float64 `json:"oneMinute"`
	CPUs      *int    `json:"cpus"`
}

// LoadBusy is the busy share of the processors' time, in percent.
type LoadBusy struct {
	Percent float64 `json:"percent"`
	// CPUs is of how many processors.
	CPUs *int `json:"cpus"`
}

// ServiceMemory is what one service has of the memory of a node, in MiB.
type ServiceMemory struct {
	Node struct {
		ID     string `json:"id"`
		Target string `json:"target"`
	} `json:"node"`
	Service string `json:"service"`
	// Applies: the allotments of the node decide; else they are only shown.
	Applies bool `json:"applies"`
	// AllottedMB is nil without an allotment; UsedMB are the limits of the
	// service's containers there.
	AllottedMB *int64 `json:"allottedMb"`
	UsedMB     int64  `json:"usedMb"`
	// NewJobMB is the largest new job it can get there now, by the memory of the
	// node, its allotment and whose turn it is; nil while the node takes none.
	NewJobMB *int64 `json:"newJobMb"`
	// Waits: it was refused there for want of memory, below its allotment, in the last 3
	// minutes. Never where the allotments do not decide.
	Waits bool `json:"waits"`
}

// Resources is what each node's agent last measured (GET /nodes/api/resources).
func (c *Client) Resources(ctx context.Context) ([]Resources, error) {
	var out []Resources
	if err := c.get(ctx, "/nodes/api/resources", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of resources")
	}
	return out, nil
}

// Allotments is what service, the subject of its token, may use on each node
// where it has an allotment or a container (GET /nodes/api/allotments?service=).
func (c *Client) Allotments(ctx context.Context, service string) ([]ServiceMemory, error) {
	var out []ServiceMemory
	if err := c.get(ctx, "/nodes/api/allotments", url.Values{"service": {service}}, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of allotments")
	}
	return out, nil
}

// Maintenance is a maintenance of a node that holds now (section 14.13).
type Maintenance struct {
	Until  *time.Time `json:"until"`
	Reason *string    `json:"reason"`
}

// Health says why a node gets no new containers now although it is there (section 14.14). It ends by itself.
type Health struct {
	Reason string `json:"reason"`
}

// Node is a target of qits-system as a node of the network, as far as this service reads it.
type Node struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	// JoinedAt is nil for a target that never joined.
	JoinedAt *time.Time `json:"joinedAt"`
	// Maintenance is what holds now, nil outside of any window.
	Maintenance *Maintenance `json:"maintenance"`
	// Health is nil while nothing is wrong, and from a nodes-control of before nodes-145.
	Health *Health `json:"health"`
	// Capabilities is what the machine can do.
	Capabilities struct {
		KVM bool `json:"kvm"`
	} `json:"capabilities"`
}

// Nodes is every node (GET /nodes/api/nodes).
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	var out []Node
	if err := c.get(ctx, "/nodes/api/nodes", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of nodes")
	}
	return out, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// do makes one call. A refusal with a code is a *Problem; an error of any other
// kind says nothing about whether the call was carried out.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("nodes-control could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("nodes-control's answer could not be read: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		p := &Problem{Status: res.StatusCode}
		if json.Unmarshal(raw, p) == nil && p.Code != "" {
			return p
		}
		return fmt.Errorf("nodes-control answered %d", res.StatusCode)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("nodes-control's answer to %s %s is unreadable: %w", method, path, err)
	}
	return nil
}
