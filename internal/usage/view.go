package usage

import (
	"math"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// Round is two decimals: more says nothing about an average.
func Round(f float64) float64 { return math.Round(f*100) / 100 }

// sum adds up what is known: a nil n leaves total as it is.
func sum(total, n *int64) *int64 {
	if n == nil {
		return total
	}
	if total == nil {
		total = new(int64)
	}
	t := *total + *n
	return &t
}

// Points are the samples as averages between them, with the bytes added up
// from the first one on. The first sample is only where the counting starts.
func Points(samples []daemonproto.UsageSample) []apigen.ReleaseUsagePointDto {
	out := make([]apigen.ReleaseUsagePointDto, 0, len(samples))
	var read, written, nodeRead, nodeWritten *int64
	for k := 1; k < len(samples); k++ {
		p := samples[k]
		i := Between(samples[k-1], p)
		read, written = sum(read, i.Read), sum(written, i.Written)
		nodeRead, nodeWritten = sum(nodeRead, i.NodeRead), sum(nodeWritten, i.NodeWritten)
		v := apigen.ReleaseUsagePointDto{At: p.At, Seconds: Round(i.Seconds), Cores: Round(i.OwnCores), NodeCores: Round(i.NodeCores),
			ReadBytes: read, WrittenBytes: written, NodeReadBytes: nodeRead, NodeWrittenBytes: nodeWritten,
			MemoryBytes: p.Own.MemoryBytes, NodeMemoryBytes: nil, WaitCpu: Round(i.WaitCPU), WaitDisk: Round(i.WaitDisk), WaitMemory: Round(i.WaitMemory)}
		if p.MemoryBytes > 0 {
			n := p.Node.MemoryBytes
			v.NodeMemoryBytes = &n
		}
		out = append(out, v)
	}
	return out
}

// Total adds up the containers of a request.
type Total struct {
	seconds, cpu  float64
	read, written *int64
	peak          int64
}

// Add adds a container's samples.
func (t *Total) Add(samples []daemonproto.UsageSample) {
	for k, p := range samples {
		t.peak = max(t.peak, p.Own.MemoryBytes)
		if k == 0 {
			continue
		}
		i := Between(samples[k-1], p)
		t.seconds += i.Seconds
		t.cpu += i.OwnCores * i.Seconds
		t.read, t.written = sum(t.read, i.Read), sum(t.written, i.Written)
	}
}

// View is the total as it is answered.
func (t *Total) View() apigen.ReleaseUsageTotalsDto {
	return apigen.ReleaseUsageTotalsDto{Seconds: Round(t.seconds), CpuSeconds: Round(t.cpu), ReadBytes: t.read, WrittenBytes: t.written,
		PeakMemoryBytes: t.peak}
}
