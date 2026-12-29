package stepdaemon

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// How a step is ended (qits-5576). Its processes are those of the session its
// shell leads, in whatever group (`timeout` makes one of its own), and all
// their descendants, as a build step may have a session of its own.

const (
	// lookEvery is how often the processes of a step being ended are looked up.
	lookEvery = 100 * time.Millisecond
	// stuckAfter is how long after the first KILL what is left is logged, and
	// stuckEvery how often from then on.
	stuckAfter = 10 * time.Second
	stuckEvery = time.Minute
)

// proc is a process as /proc/<pid>/stat has it. born, its start in clock
// ticks, tells it from a later one with its pid.
type proc struct {
	pid, ppid, pgrp, sid int
	threads              int
	born                 uint64
	rssBytes             int64
	state, name          string
}

func (p proc) String() string { return fmt.Sprintf("%d %s %s", p.pid, p.name, p.state) }

// ended: a zombie has, but for one whose other threads still run.
func (p proc) ended() bool {
	return p.state == "X" || p.state == "Z" && p.threads <= 1
}

// parseStat reads "pid (name) state ppid pgrp session …"; the name can hold
// anything.
func parseStat(stat string) (proc, error) {
	open, end := strings.IndexByte(stat, '('), strings.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return proc{}, fmt.Errorf("not a stat line: %q", stat)
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 20 {
		return proc{}, fmt.Errorf("a stat line of %d fields", len(f))
	}
	p := proc{name: stat[open+1 : end], state: f[0]}
	var errs [7]error
	p.pid, errs[0] = strconv.Atoi(strings.TrimSpace(stat[:open]))
	p.ppid, errs[1] = strconv.Atoi(f[1])
	p.pgrp, errs[2] = strconv.Atoi(f[2])
	p.sid, errs[3] = strconv.Atoi(f[3])
	p.threads, errs[4] = strconv.Atoi(f[17])
	p.born, errs[5] = strconv.ParseUint(f[19], 10, 64)
	if len(f) > 21 {
		var rssPages int64
		rssPages, errs[6] = strconv.ParseInt(f[21], 10, 64)
		if rssPages > 0 {
			p.rssBytes = rssPages * int64(os.Getpagesize())
		}
	}
	return p, errors.Join(errs[:]...)
}

func readProc(pid int) (proc, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return proc{}, err
	}
	return parseStat(string(b))
}

// processes is every process. One that cannot be read, but for its end, is an
// error: it must not pass for ended.
func processes() ([]proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, err := readProc(pid)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// stepTagEnv is the environment variable injected into every step so even a
// process that called setsid and was reparented to PID 1 can still be tied
// back to its step (qits-5884).
const stepTagEnv = "QITS_STEP_TAG"

const (
	lingeringMarker      = "qits-release: stopped lingering processes: "
	otherProcessesMarker = "qits-release: other processes in the container: "
)

// readStepTag reads QITS_STEP_TAG from /proc/<pid>/environ, or "" if absent or unreadable.
func readStepTag(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return ""
	}
	prefix := []byte(stepTagEnv + "=")
	for entry := range bytes.SplitSeq(b, []byte{0}) {
		if v, ok := bytes.CutPrefix(entry, prefix); ok {
			return string(v)
		}
	}
	return ""
}

// hasStepTag reports whether /proc/<pid>/environ contains QITS_STEP_TAG=<tag>.
func hasStepTag(pid int, tag string) bool {
	if tag == "" {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	needle := []byte(stepTagEnv + "=" + tag)
	for entry := range bytes.SplitSeq(b, []byte{0}) {
		if bytes.Equal(entry, needle) {
			return true
		}
	}
	return false
}

// family is the processes of one step. One seen once stays in it, also when
// its parent has ended and nothing else tells whose it is.
type family struct {
	pid  int    // the step's shell, whose pid is the session's id
	born uint64 // the shell's; 0: not known
	tag  string // QITS_STEP_TAG value, if set
	seen map[int]uint64
}

// left is the step's processes that have not ended.
func (f *family) left() ([]proc, error) {
	all, err := processes()
	if err != nil {
		return nil, err
	}
	self := os.Getpid()
	children := map[int][]proc{}
	var todo, session []proc
	reused := false
	for _, p := range all {
		children[p.ppid] = append(children[p.ppid], p)
		if born, ok := f.seen[p.pid]; ok && born == p.born {
			todo = append(todo, p)
		}
		if p.sid == f.pid {
			session = append(session, p)
			reused = reused || p.pid == f.pid && f.born != 0 && p.born != f.born
		}
		if f.tag != "" && p.pid != 1 && p.pid != self && hasStepTag(p.pid, f.tag) {
			todo = append(todo, p)
		}
	}
	if !reused { // else the step's session is empty, and its id another's
		todo = append(todo, session...)
	}
	var out []proc
	done := map[int]bool{}
	for len(todo) > 0 {
		p := todo[0]
		todo = todo[1:]
		if done[p.pid] || p.pid == 1 || p.pid == self {
			continue
		}
		done[p.pid] = true
		f.seen[p.pid] = p.born
		if !p.ended() {
			out = append(out, p)
		}
		todo = append(todo, children[p.pid]...)
	}
	return out, nil
}

func formatMB(rssBytes int64) string {
	mb := (rssBytes + (1<<20)/2) / (1 << 20)
	if mb < 1 {
		return "<1 MB"
	}
	return fmt.Sprintf("%d MB", mb)
}

func formatLingering(procs []proc) string {
	sorted := append([]proc(nil), procs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].rssBytes > sorted[j].rssBytes })
	parts := make([]string, len(sorted))
	for i, p := range sorted {
		parts[i] = fmt.Sprintf("%s (%s)", p.name, formatMB(p.rssBytes))
	}
	return lingeringMarker + strings.Join(parts, ", ")
}

// otherProcesses returns up to 5 largest live non-step processes holding at least 1 MB RSS.
func otherProcesses(f *family) []proc {
	all, err := processes()
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var out []proc
	for _, p := range all {
		if p.pid == 1 || p.pid == self || p.ended() || p.rssBytes < 1<<20 {
			continue
		}
		if f != nil {
			if p.pid == f.pid || p.sid == f.pid {
				continue
			}
			if born, ok := f.seen[p.pid]; ok && born == p.born {
				continue
			}
			if f.tag != "" && hasStepTag(p.pid, f.tag) {
				continue
			}
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rssBytes > out[j].rssBytes })
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

func formatOtherProcesses(procs []proc) string {
	parts := make([]string, len(procs))
	for i, p := range procs {
		parts[i] = fmt.Sprintf("%s %d MB", p.name, p.rssBytes/(1<<20))
	}
	return otherProcessesMarker + strings.Join(parts, ", ")
}

func logHasOOMFooter(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	const tail = 4096
	off := max(int64(0), fi.Size()-tail)
	buf := make([]byte, fi.Size()-off)
	n, _ := f.ReadAt(buf, off)
	s := string(buf[:n])
	return strings.Contains(s, otherProcessesMarker) || strings.Contains(s, "qits-release: memory peak ")
}

// signalAll sends sig once to each of procs, by their process groups: so a
// shell cannot start its next command between the end of the last one and its
// own signal. The group of the step's shell, lead, comes first.
func (d *Daemon) signalAll(procs []proc, lead int, sig syscall.Signal) {
	done := map[int]bool{}
	send := func(p proc) {
		to := -p.pgrp
		if p.pgrp <= 1 { // no group of a step's: -1 and 0 are other processes
			to = p.pid
		}
		if !done[to] {
			done[to] = true
			_ = d.kill(to, sig)
		}
	}
	for _, p := range procs {
		if p.pgrp == lead {
			send(p)
		}
	}
	for _, p := range procs {
		send(p)
	}
}

// endProcessesLocked starts to end every process of s, once: s.ending is closed
// when none is left.
func (d *Daemon) endProcessesLocked(s *step) {
	if s.ending != nil {
		return
	}
	s.ending = make(chan struct{})
	f := &family{pid: s.pid, born: s.born, tag: s.tag, seen: map[int]uint64{}}
	go func() {
		defer close(s.ending)
		d.endProcesses(s.key, f)
	}()
}

// endProcesses sends TERM, KILLs after Grace what is left, also what was
// started meanwhile, and returns when none is left. There is no limit after
// which one that KILL does not end (it hangs in the kernel) counts as ended:
// it is logged.
func (d *Daemon) endProcesses(key string, f *family) {
	termed := false
	killAt := time.Now().Add(d.Grace)
	var warnAt time.Time
	for every := lookEvery; ; time.Sleep(every) {
		left, err := f.left()
		if err == nil && len(left) == 0 {
			// Again: a process started during a look, by one that ended
			// during it, is in none.
			if left, err = f.left(); err == nil && len(left) == 0 {
				return
			}
		}
		now := time.Now()
		switch {
		case !termed && err == nil:
			d.signalAll(left, f.pid, sigTERM)
			termed = true
		case !now.Before(killAt):
			d.signalAll(left, f.pid, sigKILL)
			if warnAt.IsZero() {
				warnAt = now.Add(d.stuckAfter)
			}
		}
		if !warnAt.IsZero() && !now.Before(warnAt) {
			// Never the command line: it may hold a secret.
			d.Log.Warn("step daemon: processes of a step do not end after KILL; the step stays RUNNING",
				"key", key, "processes", fmt.Sprint(left), "error", err)
			warnAt, every = now.Add(stuckEvery), time.Second
		}
	}
}

// lockEnded takes mu once s's shell has ended and, when s is being ended, all
// its other processes too.
func (d *Daemon) lockEnded(s *step) {
	d.mu.Lock()
	if ending := s.ending; ending != nil {
		d.mu.Unlock()
		<-ending
		d.mu.Lock()
	}
}

// cancel ends every process of key's step; it is CANCELLED when none is left.
// Unknown, ended or cancelled already: nothing, as a second TERM would run its
// clean-up twice.
func (d *Daemon) cancel(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.steps[key]
	if !ok || s.state != daemonproto.StateRunning || s.pid <= 0 || s.cancelled {
		return
	}
	s.cancelled = true
	d.Log.Info("step daemon: cancelling", "key", key)
	d.endProcessesLocked(s)
}

// stopAll ends every running step as a cancel does, and waits for them until
// shortly after the KILL.
func (d *Daemon) stopAll() {
	d.mu.Lock()
	for _, s := range d.steps {
		if s.state == daemonproto.StateRunning && s.pid > 0 {
			d.endProcessesLocked(s)
		}
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d.Grace + 2*time.Second):
	}
}
