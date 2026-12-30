package nodescontrol_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

func TestContainerUsageReadsSeriesAndMapsSamples(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"containerId": "00000000-0000-4000-8000-000000000001",
			"node": "laptop",
			"cores": 4,
			"nodeMemoryBytes": 17179869184,
			"diskMeasured": true,
			"endedAt": "2026-01-01T00:00:10Z",
			"everySeconds": 5,
			"points": [
				{
					"at": "2026-01-01T00:00:00Z",
					"cpuMs": 100,
					"memoryBytes": 134217728,
					"readBytes": 4096,
					"writeBytes": 8192,
					"waitCpuMs": 1,
					"waitDiskMs": 2,
					"waitMemoryMs": 3,
					"nodeCpuMs": 500,
					"nodeMemoryBytes": 4294967296,
					"nodeReadBytes": 16384,
					"nodeWriteBytes": 32768,
					"nodeWaitCpuMs": 4,
					"nodeWaitDiskMs": 5,
					"nodeWaitMemoryMs": 6
				},
				{
					"at": "2026-01-01T00:00:05Z",
					"cpuMs": 250,
					"memoryBytes": 268435456,
					"readBytes": 8192,
					"writeBytes": 16384,
					"waitCpuMs": 2,
					"waitDiskMs": 3,
					"waitMemoryMs": 4,
					"nodeCpuMs": 900,
					"nodeMemoryBytes": 5368709120,
					"nodeReadBytes": 32768,
					"nodeWriteBytes": 65536,
					"nodeWaitCpuMs": 5,
					"nodeWaitDiskMs": 6,
					"nodeWaitMemoryMs": 7
				}
			]
		}`)
	}))
	defer srv.Close()

	c := nodescontrol.New(srv.URL, token("abc"))
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	got, found, err := c.ContainerUsage(t.Context(), "00000000-0000-4000-8000-000000000001", &from, &to)
	if err != nil || !found {
		t.Fatalf("ContainerUsage = %+v, %v, %v", got, found, err)
	}
	if gotPath != "/nodes/api/containers/00000000-0000-4000-8000-000000000001/usage" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "from=2026-01-01T00%3A00%3A00Z&to=2026-01-01T00%3A01%3A00Z" {
		t.Fatalf("query = %q", gotQuery)
	}
	if got.Node != "laptop" || !got.DiskMeasured || got.EndedAt == nil || got.EverySeconds != 5 {
		t.Fatalf("series = %+v", got)
	}
	samples := got.Samples()
	if len(samples) != 2 {
		t.Fatalf("len(samples) = %d", len(samples))
	}
	s0 := samples[0]
	if s0.Cores != 4 || s0.MemoryBytes != 17179869184 || s0.DiskEstimated {
		t.Fatalf("s0 = %+v", s0)
	}
	if s0.Own.CPUMs != 100 || s0.Own.MemoryBytes != 134217728 || *s0.Own.ReadBytes != 4096 || *s0.Own.WriteBytes != 8192 ||
		s0.Own.WaitCPUMs != 1 || s0.Own.WaitDiskMs != 2 || s0.Own.WaitMemoryMs != 3 {
		t.Fatalf("s0.Own = %+v", s0.Own)
	}
	if s0.Node.CPUMs != 500 || s0.Node.MemoryBytes != 4294967296 || *s0.Node.ReadBytes != 16384 || *s0.Node.WriteBytes != 32768 ||
		s0.Node.WaitCPUMs != 4 || s0.Node.WaitDiskMs != 5 || s0.Node.WaitMemoryMs != 6 {
		t.Fatalf("s0.Node = %+v", s0.Node)
	}
}

func TestContainerUsageOnZFSLeavesNodeMemoryAndDiskNull(t *testing.T) {
	cores := int32(8)
	nodeMem := int64(32 << 30)
	cpu := int64(1000)
	mem := int64(512 << 20)
	nodeUsed := int64(16 << 30)
	s := nodescontrol.ContainerUsageSeries{
		ContainerID:     "c1",
		Node:            "ws-proof",
		Cores:           &cores,
		NodeMemoryBytes: &nodeMem,
		DiskMeasured:    false,
		EverySeconds:    5,
		Points: []nodescontrol.ContainerUsagePoint{{
			At:              time.Unix(1000, 0).UTC(),
			CPUMs:           &cpu,
			MemoryBytes:     &mem,
			NodeMemoryBytes: &nodeUsed,
		}},
	}
	samples := s.Samples()
	if len(samples) != 1 {
		t.Fatalf("len(samples) = %d", len(samples))
	}
	got := samples[0]
	if !got.DiskEstimated || got.MemoryBytes != 0 || got.Node.MemoryBytes != 0 {
		t.Fatalf("ZFS sample = %+v", got)
	}
	if got.Own.ReadBytes != nil || got.Own.WriteBytes != nil || got.Node.ReadBytes != nil || got.Node.WriteBytes != nil {
		t.Fatalf("ZFS disk should be nil: own=%+v node=%+v", got.Own, got.Node)
	}
}

func TestContainerUsageUnknownAndErrors(t *testing.T) {
	status, body := http.StatusNotFound, `{"code":"unknown-container","message":"none"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	c := nodescontrol.New(srv.URL, token("abc"))
	if _, found, err := c.ContainerUsage(t.Context(), "x", nil, nil); found || err != nil {
		t.Fatalf("unknown container = %v, %v", found, err)
	}
	status, body = http.StatusNotFound, `proxy 404`
	if _, _, err := c.ContainerUsage(t.Context(), "x", nil, nil); err == nil {
		t.Fatal("expected error for proxy 404")
	}
	status, body = http.StatusBadGateway, ``
	if _, _, err := c.ContainerUsage(t.Context(), "x", nil, nil); err == nil {
		t.Fatal("expected error for 502")
	}
}
