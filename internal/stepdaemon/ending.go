package stepdaemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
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
	var errs [6]error
	p.pid, errs[0] = strconv.Atoi(strings.TrimSpace(stat[:open]))
	p.ppid, errs[1] = strconv.Atoi(f[1])
	p.pgrp, errs[2] = strconv.Atoi(f[2])
	p.sid, errs[3] = strconv.Atoi(f[3])
	p.threads, errs[4] = strconv.Atoi(f[17])
	p.born, errs[5] = strconv.ParseUint(f[19], 10, 64)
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

// family is the processes of one step. One seen once stays in it, also when
// its parent has ended and nothing else tells whose it is.
type family struct {
	pid  int    // the step's shell, whose pid is the session's id
	born uint64 // the shell's; 0: not known
	seen map[int]uint64
}

// left is the step's processes that have not ended.
func (f *family) left() ([]proc, error) {
	all, err := processes()
	if err != nil {
		return nil, err
	}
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
	}
	if !reused { // else the step's session is empty, and its id another's
		todo = append(todo, session...)
	}
	var out []proc
	done := map[int]bool{}
	for len(todo) > 0 {
		p := todo[0]
		todo = todo[1:]
		if done[p.pid] {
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
	go func() {
		defer close(s.ending)
		d.endProcesses(s.key, &family{pid: s.pid, born: s.born, seen: map[int]uint64{}})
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
