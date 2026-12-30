package stepdaemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// maxUnsent is the most samples kept while there is no connection: an hour's.
const maxUnsent = 720

// Meter reads what the container and its node have used so far (qits-5539).
// The files of a container show the whole node under /proc, and the container
// alone under /sys/fs/cgroup.
type Meter struct {
	Cgroup, Proc, Sys string
	// Work is the directory whose filesystem says how the disk is measured.
	Work string
	// Reaped is the disk use of this process and of every ended one it waited
	// for, a step's whole tree among them. Its own file under /proc is closed
	// to it: the daemon is not dumpable.
	Reaped func() (read, written int64)
	Now    func() time.Time
}

// NewMeter is the meter of the container it runs in.
func NewMeter() *Meter {
	return &Meter{Cgroup: "/sys/fs/cgroup", Proc: "/proc", Sys: "/sys", Work: "/workspace", Reaped: reaped, Now: time.Now}
}

// reaped reads the kernel's counters, which are in blocks of 512 bytes.
func reaped() (read, written int64) {
	for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
		var u syscall.Rusage
		if syscall.Getrusage(who, &u) == nil {
			read, written = read+int64(u.Inblock)*512, written+int64(u.Oublock)*512
		}
	}
	return read, written
}

// Read is the counters now; false where the container's CPU time or the
// node's cannot be read, so nothing is reported rather than a wrong number.
func (m *Meter) Read() (daemonproto.UsageSample, bool) {
	var s daemonproto.UsageSample
	if m == nil {
		return s, false
	}
	usec, ok := field(m.read(m.Cgroup, "cpu.stat"), "usage_usec")
	busy, cores := cpuOf(m.read(m.Proc, "stat"))
	if !ok || cores == 0 {
		return s, false
	}
	s.At, s.Cores = m.Now().UTC(), cores
	s.Own.CPUMs, s.Node.CPUMs = usec/1000, busy

	stat := m.read(m.Cgroup, "memory.stat")
	active, _ := field(stat, "active_file")
	inactive, _ := field(stat, "inactive_file")
	current, _ := strconv.ParseInt(strings.TrimSpace(m.read(m.Cgroup, "memory.current")), 10, 64)
	s.Own.MemoryBytes = max(current-active-inactive, 0)
	mem := m.read(m.Proc, "meminfo")
	total, _ := field(mem, "MemTotal:")
	free, _ := field(mem, "MemAvailable:")
	s.MemoryBytes, s.Node.MemoryBytes = total*1024, (total-free)*1024

	wait := func(c *daemonproto.Counters, dir, suffix string) {
		c.WaitCPUMs = waited(m.read(dir, "cpu"+suffix))
		c.WaitDiskMs = waited(m.read(dir, "io"+suffix))
		c.WaitMemoryMs = waited(m.read(dir, "memory"+suffix))
	}
	wait(&s.Own, m.Cgroup, ".pressure")
	wait(&s.Node, filepath.Join(m.Proc, "pressure"), "")

	if _, fs := tmpfsIn(m.read(m.Proc, "mounts"), m.Work); fs == "zfs" {
		// ZFS writes from threads of its own, outside every cgroup, and the
		// disks under it hold its copies too.
		s.DiskEstimated = true
		// The ZFS node is a virtual one, and /proc/meminfo has the memory of
		// the machine under it: no number rather than a wrong one.
		s.MemoryBytes, s.Node.MemoryBytes = 0, 0
		s.Own.ReadBytes, s.Own.WriteBytes = m.processes()
		return s, true
	}
	if b, err := os.ReadFile(filepath.Join(m.Cgroup, "io.stat")); err == nil {
		s.Own.ReadBytes, s.Own.WriteBytes = ptr(pairs(string(b), "rbytes=")), ptr(pairs(string(b), "wbytes="))
	}
	s.Node.ReadBytes, s.Node.WriteBytes = m.disks()
	return s, true
}

func (m *Meter) read(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

// processes sums the disk use of every process. An ended one counts in the
// process that waited for it; what this process waited for is in Reaped.
func (m *Meter) processes() (read, written *int64) {
	files, _ := filepath.Glob(filepath.Join(m.Proc, "[0-9]*", "io"))
	r, w := m.Reaped()
	own := filepath.Join(m.Proc, strconv.Itoa(os.Getpid()), "io")
	seen := false
	for _, f := range files {
		if f == own {
			continue // Reaped has it
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue // it ended, or is another user's
		}
		seen = true
		n, _ := field(string(b), "read_bytes:")
		r += n
		n, _ = field(string(b), "write_bytes:")
		w += n
	}
	if !seen {
		return nil, nil
	}
	return &r, &w
}

// disks sums the node's whole disks: a partition is part of one, and a
// device without a disk of its own (loop, dm, md) writes to them.
func (m *Meter) disks() (read, written *int64) {
	var r, w int64
	seen := false
	for line := range strings.SplitSeq(m.read(m.Proc, "diskstats"), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		if _, err := os.Stat(filepath.Join(m.Sys, "block", f[2], "device")); err != nil {
			continue
		}
		seen = true
		n, _ := strconv.ParseInt(f[5], 10, 64)
		r += n * 512
		n, _ = strconv.ParseInt(f[9], 10, 64)
		w += n * 512
	}
	if !seen {
		return nil, nil
	}
	return &r, &w
}

func ptr[T any](v T) *T { return &v }

// field is the number after name at the start of a line.
func field(text, name string) (int64, bool) {
	for line := range strings.SplitSeq(text, "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == name {
			n, err := strconv.ParseInt(f[1], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// pairs sums the values of key (with its "=") over a file of key=value pairs.
func pairs(text, key string) int64 {
	var sum int64
	for _, f := range strings.Fields(text) {
		if v, ok := strings.CutPrefix(f, key); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			sum += n
		}
	}
	return sum
}

// waited is the milliseconds of a pressure file's "some" line.
func waited(text string) int64 {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(line, "some ") {
			return pairs(line, "total=") / 1000
		}
	}
	return 0
}

// cpuOf is the node's busy CPU time in ms, and its cores. /proc/stat counts
// in hundredths of a second; a guest's time is already in user and nice.
func cpuOf(stat string) (busyMs int64, cores int) {
	for line := range strings.SplitSeq(stat, "\n") {
		f := strings.Fields(line)
		if len(f) < 9 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			cores++
			continue
		}
		for i, v := range f[1:9] {
			if i == 3 || i == 4 { // idle, iowait
				continue
			}
			n, _ := strconv.ParseInt(v, 10, 64)
			busyMs += n * 10
		}
	}
	return busyMs, cores
}

// isZFS says whether Work sits on ZFS, where nodes-control omits per-container
// disk I/O and the step daemon runs a lightweight process disk sampler instead.
func (m *Meter) isZFS() bool {
	if m == nil {
		return false
	}
	_, fs := tmpfsIn(m.read(m.Proc, "mounts"), m.Work)
	return fs == "zfs"
}

// ReadDisk reads only the container's process disk totals on ZFS (qits-5973).
func (m *Meter) ReadDisk() (daemonproto.UsageSample, bool) {
	if m == nil {
		return daemonproto.UsageSample{}, false
	}
	read, written := m.processes()
	if read == nil && written == nil {
		return daemonproto.UsageSample{}, false
	}
	return daemonproto.UsageSample{
		At:            m.Now().UTC(),
		DiskEstimated: true,
		Own: daemonproto.Counters{
			ReadBytes:  read,
			WriteBytes: written,
		},
	}, true
}

// measure sends a disk-only sample every SampleEvery on ZFS nodes until ctx
// ends. On non-ZFS nodes, nodes-control measures the 5 s course over time and
// this loop does not run (qits-5973).
func (d *Daemon) measure(ctx context.Context) {
	if d.Meter == nil || d.SampleEvery <= 0 || !d.Meter.isZFS() {
		return
	}
	tick := time.NewTicker(d.SampleEvery)
	defer tick.Stop()
	for {
		if s, ok := d.Meter.ReadDisk(); ok {
			d.mu.Lock()
			if d.link != nil {
				d.link.send(daemonproto.Usage{Type: daemonproto.TypeUsage, Samples: []daemonproto.UsageSample{s}})
			} else {
				if len(d.unsent) == maxUnsent {
					d.unsent = d.unsent[1:]
				}
				d.unsent = append(d.unsent, s)
			}
			d.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// meterStartLocked takes s's first reading, and marks it and every step that
// runs now as sharing the container.
func (d *Daemon) meterStartLocked(s *step) {
	first, ok := d.Meter.Read()
	if !ok {
		return
	}
	s.usage = &daemonproto.StepUsage{Start: first}
	for _, o := range d.steps {
		if o == s || o.state != daemonproto.StateRunning {
			continue
		}
		s.usage.Shared = true
		if o.usage != nil {
			o.usage.Shared = true
		}
	}
}
