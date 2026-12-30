package nodescontrol

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// ContainerUsageSeries is the 5 s course over time of a managed container and
// its node, kept by nodes-control for 24 h after the container ends (qits-5973).
type ContainerUsageSeries struct {
	ContainerID     string                `json:"containerId"`
	Node            string                `json:"node"`
	Cores           *int32                `json:"cores"`
	NodeMemoryBytes *int64                `json:"nodeMemoryBytes"`
	DiskMeasured    bool                  `json:"diskMeasured"`
	EndedAt         *time.Time            `json:"endedAt"`
	EverySeconds    int32                 `json:"everySeconds"`
	Points          []ContainerUsagePoint `json:"points"`
}

// ContainerUsagePoint is one 5 s reading of a container and its node.
type ContainerUsagePoint struct {
	At               time.Time `json:"at"`
	CPUMs            *int64    `json:"cpuMs"`
	MemoryBytes      *int64    `json:"memoryBytes"`
	ReadBytes        *int64    `json:"readBytes"`
	WriteBytes       *int64    `json:"writeBytes"`
	WaitCPUMs        *int64    `json:"waitCpuMs"`
	WaitDiskMs       *int64    `json:"waitDiskMs"`
	WaitMemoryMs     *int64    `json:"waitMemoryMs"`
	NodeCPUMs        *int64    `json:"nodeCpuMs"`
	NodeMemoryBytes  *int64    `json:"nodeMemoryBytes"`
	NodeReadBytes    *int64    `json:"nodeReadBytes"`
	NodeWriteBytes   *int64    `json:"nodeWriteBytes"`
	NodeWaitCPUMs    *int64    `json:"nodeWaitCpuMs"`
	NodeWaitDiskMs   *int64    `json:"nodeWaitDiskMs"`
	NodeWaitMemoryMs *int64    `json:"nodeWaitMemoryMs"`
}

// ContainerUsage reads the 5 s usage series of container id from nodes-control.
// from and to are optional RFC3339 bounds. found is false when nodes-control
// has no series for id (unknown or expired).
func (c *Client) ContainerUsage(ctx context.Context, id string, from, to *time.Time) (out ContainerUsageSeries, found bool, err error) {
	q := url.Values{}
	if from != nil {
		q.Set("from", from.UTC().Format(time.RFC3339))
	}
	if to != nil {
		q.Set("to", to.UTC().Format(time.RFC3339))
	}
	path := containerPath(id) + "/usage"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	err = c.do(ctx, http.MethodGet, path, nil, &out)
	if Is(err, CodeUnknownContainer) {
		return ContainerUsageSeries{}, false, nil
	}
	return out, err == nil, err
}

// Samples converts the series into daemonproto.UsageSample values for storage
// in release_usage and rendering in the release usage view. On ZFS
// (!DiskMeasured), DiskEstimated is true and nodeMemoryBytes is left 0 (null in
// the view) because /proc/meminfo reflects the host.
func (s ContainerUsageSeries) Samples() []daemonproto.UsageSample {
	if len(s.Points) == 0 {
		return nil
	}
	cores := 0
	if s.Cores != nil {
		cores = int(*s.Cores)
	}
	var nodeMemTotal int64
	if s.DiskMeasured && s.NodeMemoryBytes != nil {
		nodeMemTotal = *s.NodeMemoryBytes
	}
	out := make([]daemonproto.UsageSample, len(s.Points))
	for i, p := range s.Points {
		sample := daemonproto.UsageSample{
			At:            p.At.UTC(),
			Cores:         cores,
			MemoryBytes:   nodeMemTotal,
			DiskEstimated: !s.DiskMeasured,
			Own: daemonproto.Counters{
				CPUMs:        derefInt64(p.CPUMs),
				MemoryBytes:  derefInt64(p.MemoryBytes),
				ReadBytes:    cloneInt64(p.ReadBytes),
				WriteBytes:   cloneInt64(p.WriteBytes),
				WaitCPUMs:    derefInt64(p.WaitCPUMs),
				WaitDiskMs:   derefInt64(p.WaitDiskMs),
				WaitMemoryMs: derefInt64(p.WaitMemoryMs),
			},
			Node: daemonproto.Counters{
				CPUMs:        derefInt64(p.NodeCPUMs),
				ReadBytes:    cloneInt64(p.NodeReadBytes),
				WriteBytes:   cloneInt64(p.NodeWriteBytes),
				WaitCPUMs:    derefInt64(p.NodeWaitCPUMs),
				WaitDiskMs:   derefInt64(p.NodeWaitDiskMs),
				WaitMemoryMs: derefInt64(p.NodeWaitMemoryMs),
			},
		}
		if s.DiskMeasured {
			sample.Node.MemoryBytes = derefInt64(p.NodeMemoryBytes)
		} else {
			sample.Own.ReadBytes = nil
			sample.Own.WriteBytes = nil
			sample.Node.ReadBytes = nil
			sample.Node.WriteBytes = nil
		}
		out[i] = sample
	}
	return out
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func cloneInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
