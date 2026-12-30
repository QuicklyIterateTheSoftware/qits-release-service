package stepdaemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

const procStat = `cpu  100 10 50 1000 200 5 5 30 7 0
cpu0 50 5 25 500 100 3 3 15 0 0
cpu1 50 5 25 500 100 2 2 15 0 0
intr 5
`

// fakeNode is a meter over files written from files, by path.
func fakeNode(t *testing.T, files map[string]string) *Meter {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &Meter{Cgroup: filepath.Join(root, "cg"), Proc: filepath.Join(root, "proc"), Sys: filepath.Join(root, "sys"),
		Work: "/workspace", Reaped: func() (int64, int64) { return 1000, 2000 }, Now: func() time.Time { return time.Unix(1000, 0) }}
}

func node(fs string) map[string]string {
	return map[string]string{
		"cg/cpu.stat":          "usage_usec 7000000\nuser_usec 1\n",
		"cg/memory.current":    "1000\n",
		"cg/memory.stat":       "anon 1\nactive_file 200\ninactive_file 300\n",
		"cg/cpu.pressure":      "some avg10=1.0 avg60=1.0 avg300=1.0 total=9000000\nfull avg10=0 avg60=0 avg300=0 total=1\n",
		"cg/io.stat":           "8:0 rbytes=10 wbytes=20 rios=1\n8:16 rbytes=1 wbytes=2\n",
		"proc/stat":            procStat,
		"proc/meminfo":         "MemTotal:  100 kB\nMemAvailable:  40 kB\n",
		"proc/pressure/io":     "some avg10=0 avg60=0 avg300=0 total=3000\n",
		"proc/mounts":          "overlay / overlay rw 0 0\nx /workspace " + fs + " rw 0 0\n",
		"proc/diskstats":       "8 0 sda 1 0 4 0 1 0 6 0\n8 1 sda1 1 0 4 0 1 0 6 0\n7 0 loop0 1 0 4 0 1 0 6 0\n",
		"proc/12/io":           "rchar: 9\nread_bytes: 100\nwrite_bytes: 200\n",
		"proc/13/io":           "read_bytes: 1\nwrite_bytes: 2\ncancelled_write_bytes: 5\n",
		"sys/block/sda/device": "",
		"sys/block/loop0/size": "1",
	}
}

func TestMeterReadsTheContainerAndItsNode(t *testing.T) {
	s, ok := fakeNode(t, node("ext4")).Read()
	if !ok || s.Cores != 2 || s.MemoryBytes != 100*1024 || s.DiskEstimated {
		t.Fatalf("sample = %+v, %v", s, ok)
	}
	if o := s.Own; o.CPUMs != 7000 || o.MemoryBytes != 500 || o.WaitCPUMs != 9000 || *o.ReadBytes != 11 || *o.WriteBytes != 22 {
		t.Fatalf("own = %+v", o)
	}
	// Idle, iowait and the guest's time, which user holds too, are not busy.
	if n := s.Node; n.CPUMs != 2000 || n.MemoryBytes != 60*1024 || n.WaitDiskMs != 3 || *n.ReadBytes != 4*512 || *n.WriteBytes != 6*512 {
		t.Fatalf("node = %+v", n)
	}
}

// On ZFS the kernel counts nothing for the container: its processes do, and
// this one for those that ended.
func TestMeterSumsTheProcessesOnZFS(t *testing.T) {
	s, ok := fakeNode(t, node("zfs")).Read()
	if !ok || !s.DiskEstimated || *s.Own.ReadBytes != 1101 || *s.Own.WriteBytes != 2202 || s.Node.WriteBytes != nil {
		t.Fatalf("sample = %+v, %v", s, ok)
	}
}

// A step's writes stay counted once it has ended and this process waited for
// it, though its file under /proc is gone.
func TestAnEndedStepsWritesStayCounted(t *testing.T) {
	const size = 4 << 20
	_, before := reaped()
	file := filepath.Join(t.TempDir(), "written")
	// Written by a grandchild, as a step's programs are.
	cmd := exec.Command("sh", "-c", "(head -c 4194304 /dev/zero > \"$0\"; sync \"$0\"); true", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(file, &fs); err != nil {
		t.Fatal(err)
	}
	want := int64(size)
	if fs.Type == 0x01021994 { // tmpfs: nothing goes to a disk
		want = 0
	}
	if _, after := reaped(); after-before < want {
		t.Fatalf("the ended step's writes count %d bytes, want %d", after-before, want)
	}
}

func TestMeterWithoutCountersReportsNothing(t *testing.T) {
	if s, ok := fakeNode(t, map[string]string{"proc/stat": procStat}).Read(); ok {
		t.Fatalf("sample = %+v", s)
	}
	var none *Meter
	if _, ok := none.Read(); ok {
		t.Fatal("no meter read something")
	}
}

// Samples taken with no connection go out with the next one, oldest first.
func TestSamplesWaitForTheConnection(t *testing.T) {
	d := New("", "")
	d.Meter = fakeNode(t, node("ext4"))
	d.unsent = []daemonproto.UsageSample{{Cores: 1}, {Cores: 2}}
	l := newLink(nil, d.Log, nil)
	d.attach(l)
	if len(l.frames) != 2 || len(d.unsent) != 0 {
		t.Fatalf("frames %d, unsent %d", len(l.frames), len(d.unsent))
	}
	v, err := daemonproto.Decode(l.frames[1])
	if u, ok := v.(*daemonproto.Usage); err != nil || !ok || len(u.Samples) != 2 || u.Samples[1].Cores != 2 {
		t.Fatalf("frame = %+v, %v", v, err)
	}
}

// On non-ZFS nodes, nodes-control measures the 5 s course over time and the
// step daemon's background measure loop exits immediately without sending
// TypeUsage frames (qits-5973).
func TestMeasureSkipsNonZFS(t *testing.T) {
	d := New("", "")
	d.Meter = fakeNode(t, node("ext4"))
	d.SampleEvery = 10 * time.Millisecond
	l := newLink(nil, d.Log, nil)
	d.attach(l)
	before := len(l.frames)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	d.measure(ctx)

	if len(l.frames) != before || len(d.unsent) != 0 {
		t.Fatalf("expected no usage frames on ext4: frames=%d (before %d), unsent=%d", len(l.frames), before, len(d.unsent))
	}
}

// On ZFS nodes, the step daemon runs only lightweight process disk sampling
// and sends disk-only UsageSamples (DiskEstimated: true, Cores: 0).
func TestMeasureSendsDiskOnlyOnZFS(t *testing.T) {
	d := New("", "")
	d.Meter = fakeNode(t, node("zfs"))
	d.SampleEvery = 10 * time.Millisecond
	l := newLink(nil, d.Log, nil)
	d.attach(l)
	before := len(l.frames)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.measure(ctx)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		n := len(l.frames)
		l.mu.Unlock()
		if n > before {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.frames) <= before {
		t.Fatalf("expected at least one usage frame on ZFS, got %d (before %d)", len(l.frames), before)
	}
	v, err := daemonproto.Decode(l.frames[before])
	u, ok := v.(*daemonproto.Usage)
	if err != nil || !ok || len(u.Samples) != 1 {
		t.Fatalf("frame = %+v, %v", v, err)
	}
	s := u.Samples[0]
	if !s.DiskEstimated || s.Cores != 0 || s.MemoryBytes != 0 || s.Own.CPUMs != 0 || s.Own.MemoryBytes != 0 ||
		s.Own.ReadBytes == nil || *s.Own.ReadBytes != 1101 || s.Own.WriteBytes == nil || *s.Own.WriteBytes != 2202 ||
		s.Node.ReadBytes != nil || s.Node.WriteBytes != nil {
		t.Fatalf("unexpected ZFS disk-only sample: %+v", s)
	}
}
