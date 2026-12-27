package usage

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

func ptr[T any](v T) *T { return &v }

// at is a sample sec seconds in, on a node of 12 cores that is busy with
// nodeCores of them, own by the container.
func at(sec, own, nodeCores, waitShare float64, written int64) daemonproto.UsageSample {
	ms := func(f float64) int64 { return int64(f * sec * 1000) }
	return daemonproto.UsageSample{At: time.Unix(1000, 0).Add(time.Duration(sec * float64(time.Second))), Cores: 12,
		MemoryBytes: 100, Own: daemonproto.Counters{CPUMs: ms(own), WaitCPUMs: ms(waitShare), ReadBytes: ptr(int64(0)), WriteBytes: &written, MemoryBytes: 10},
		Node: daemonproto.Counters{CPUMs: ms(nodeCores), ReadBytes: ptr(int64(0)), WriteBytes: ptr(2 * written), MemoryBytes: 50}}
}

// However long a request runs, its points stay few and evenly apart, and
// neither the total nor the memory peak is lost.
func TestSeriesThinsOutWithoutLosingAmounts(t *testing.T) {
	var s Series
	const n = 3000
	for i := range n {
		p := at(float64(5*i), 2, 6, 0, int64(i)*1000)
		if i == 1001 {
			p.Own.MemoryBytes = 999
		}
		s.Add(p)
		s.Add(p) // it came twice
	}
	if len(s.Points) > MaxPoints || len(s.Points) < MaxPoints/3 {
		t.Fatalf("%d points", len(s.Points))
	}
	for i := 2; i < len(s.Points)-1; i++ {
		if d := s.Points[i].At.Sub(s.Points[i-1].At); d != time.Duration(s.Every)*time.Second {
			t.Fatalf("points %d and %d are %s apart, every is %d s", i-1, i, d, s.Every)
		}
	}
	var total Total
	total.Add(s.Points)
	v := total.View()
	if *v.WrittenBytes != (n-1)*1000 || v.PeakMemoryBytes != 999 || v.Seconds != 5*(n-1) || v.CpuSeconds != 2*5*(n-1) {
		t.Fatalf("total = %+v, written %d", v, *v.WrittenBytes)
	}
}

func TestPointsAddUpTheBytes(t *testing.T) {
	p := Points([]daemonproto.UsageSample{at(5, 1, 2, 0, 100), at(10, 1, 2, 0, 250), at(15, 1, 2, 0, 300)})
	if len(p) != 2 || *p[0].WrittenBytes != 150 || *p[1].WrittenBytes != 200 || *p[1].NodeWrittenBytes != 400 || p[1].Cores != 1 || p[1].NodeCores != 2 {
		t.Fatalf("points = %+v", p)
	}
	zfs := at(5, 1, 2, 0, 100)
	zfs.MemoryBytes, zfs.Node.WriteBytes, zfs.Node.ReadBytes = 0, nil, nil
	if p := Points([]daemonproto.UsageSample{zfs, zfs}); p[0].NodeMemoryBytes != nil || p[0].NodeWrittenBytes != nil || p[0].WrittenBytes == nil {
		t.Fatalf("points = %+v", p)
	}
}

func TestShortage(t *testing.T) {
	step := func(sec, own, node, wait float64) *daemonproto.StepUsage {
		return &daemonproto.StepUsage{Start: at(0, 0, 0, 0, 0), End: at(sec, own, node, wait, 0)}
	}
	disk := step(60, 1, 2, 0)
	disk.End.Own.WaitDiskMs, disk.End.Node.WaitDiskMs = 30_000, 40_000
	disk.End.Own.WriteBytes, disk.End.Node.WriteBytes = ptr(int64(10)), ptr(int64(1000))
	ownDisk := step(60, 1, 2, 0)
	ownDisk.End.Own.WaitDiskMs, ownDisk.End.Node.WaitDiskMs = 30_000, 40_000
	ownDisk.End.Own.WriteBytes, ownDisk.End.Node.WriteBytes = ptr(int64(900)), ptr(int64(1000))
	for name, c := range map[string]struct {
		u    *daemonproto.StepUsage
		want string
	}{
		"a full node":               {step(60, 3, 12, 0.41), "the node was short of CPU: the step waited for it 41% of the time, and other work used 9 of 12 cores"},
		"the step alone fills it":   {step(60, 11.5, 12, 0.9), ""},
		"a node with free cores":    {step(60, 3, 7, 0.5), ""},
		"it hardly waited":          {step(60, 3, 12, 0.1), ""},
		"too short to say":          {step(2, 3, 12, 0.9), ""},
		"others keep the disk busy": {disk, "the node's disk was busy: the step waited for it 50% of the time"},
		"its own writes":            {ownDisk, ""},
		"not measured":              {nil, ""},
	} {
		if got := Shortage(c.u); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Only a failed step's detail has the hint, after what it says itself.
func TestDetailOfAFailedStep(t *testing.T) {
	raw := []byte(`{"start":{"at":"2026-12-27T10:00:00Z","cores":12},"end":{"at":"2026-12-27T10:01:00Z","cores":12,"own":{"cpuMs":60000,"waitCpuMs":30000},"node":{"cpuMs":720000}}}`)
	run := store.ReleaseStepRun{State: "FAILED", Detail: ptr("Exit 1."), Usage: raw}
	if d := Detail(run); d == nil || !strings.HasPrefix(*d, "Exit 1. The node was short of CPU:") {
		t.Fatalf("detail = %v", d)
	}
	run.State = "SUCCEEDED"
	if d := Detail(run); *d != "Exit 1." {
		t.Fatalf("detail = %q", *d)
	}
}
