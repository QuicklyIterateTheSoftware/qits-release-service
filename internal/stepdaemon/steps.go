package stepdaemon

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// keyRule is a step key and a WorkKey; "." and ".." are no key, as they are
// no directory of their own.
var keyRule = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)

func validKey(k string) bool { return keyRule.MatchString(k) && k != "." && k != ".." }

// envKeyRule is a variable a Run may set.
var envKeyRule = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MinSecret is the shortest secret value redacted, in characters.
const MinSecret = daemonproto.MinSecret

// Redacted is what a redacted secret reads as.
const Redacted = daemonproto.Redacted

// LostDetail is the detail of a LOST step, but for one the node mirror was
// stopped under (MirrorReplaced).
const LostDetail = "the step's process is gone with no exit code: the container or its step daemon restarted under it"

// Withheld is the error of a log page the daemon cannot redact.
const Withheld = daemonproto.Withheld

// The files of a step's directory, <state>/<key>/.
const (
	fileAccepted  = "accepted"
	filePid       = "pid"
	fileExit      = "exit"
	fileLog       = "log"
	fileForgotten = "forgotten"
)

// accepted is what <state>/<key>/accepted holds of a Run: never a secret's
// value, only its name.
type accepted struct {
	Key         string            `json:"key"`
	Script      string            `json:"script"`
	Env         map[string]string `json:"env,omitempty"`
	SecretKeys  []string          `json:"secretKeys,omitempty"`
	Workdir     string            `json:"workdir"`
	SecretFiles bool              `json:"secretFiles,omitempty"`
	// Secrets is how many values its log is redacted of: a daemon that
	// restarted withholds the log of a step with any.
	Secrets    int       `json:"secrets"`
	AcceptedAt time.Time `json:"acceptedAt"`
	Tag        string    `json:"tag,omitempty"`
}

// step is one step the daemon holds.
type step struct {
	key, dir  string
	state     string
	exitCode  *int
	oom       bool
	detail    string
	startedAt *time.Time
	endedAt   *time.Time
	pid       int
	born      uint64 // its shell's start (proc.born)
	tag       string // unique QITS_STEP_TAG value
	secrets   [][]byte
	withheld  bool
	forgotten bool
	cancelled bool
	shm       string
	tmpDir    string
	done      chan struct{} // closed once it has ended
	// ending is there once the step is being ended, closed when no process of
	// it is left.
	ending chan struct{}
	usage  *daemonproto.StepUsage
}

func (s *step) report() daemonproto.Step {
	r := daemonproto.Step{Key: s.key, State: s.state, ExitCode: s.exitCode, OOMKilled: s.oom, Detail: s.detail,
		StartedAt: s.startedAt, EndedAt: s.endedAt}
	if s.state != daemonproto.StateRunning {
		r.Usage = s.usage
	}
	if !s.forgotten {
		if fi, err := os.Stat(filepath.Join(s.dir, fileLog)); err == nil {
			r.LogBytes = fi.Size()
		}
	}
	return r
}

func (s *step) started() daemonproto.Started {
	var at time.Time
	if s.startedAt != nil {
		at = *s.startedAt
	}
	return daemonproto.Started{Type: daemonproto.TypeStarted, Key: s.key, StartedAt: at}
}

func (s *step) exited() daemonproto.Exited {
	return daemonproto.Exited{Type: daemonproto.TypeExited, Step: s.report()}
}

func (d *Daemon) refuseLocked(key string, busy bool, reason string) {
	d.Log.Warn("step daemon: refused a step", "key", key, "busy", busy, "reason", reason)
	d.stickLocked(daemonproto.TypeRefused, key,
		daemonproto.Refused{Type: daemonproto.TypeRefused, Key: key, Busy: busy, Reason: reason})
}

// resendLocked answers a Run of a key already held with its state.
func (d *Daemon) resendLocked(s *step) {
	if s.state == daemonproto.StateRunning {
		d.stickLocked(daemonproto.TypeStarted, s.key, s.started())
		return
	}
	d.stickLocked(daemonproto.TypeExited, s.key, s.exited())
}

// run takes one Run: a held key answers its state, anything else starts at
// most once.
func (d *Daemon) run(r *daemonproto.Run) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !validKey(r.Key) {
		d.refuseLocked(r.Key, false, fmt.Sprintf("%q is not a step key (%s, not . or ..)", r.Key, keyRule))
		return
	}
	if s, ok := d.steps[r.Key]; ok {
		d.resendLocked(s)
		return
	}
	running := 0
	for _, s := range d.steps {
		if s.state == daemonproto.StateRunning {
			running++
		}
	}
	if running >= d.MaxRunning {
		d.refuseLocked(r.Key, true, fmt.Sprintf("the daemon runs %d steps, its most", running))
		return
	}
	acc, secretFiles, err := d.accept(r)
	if err != nil {
		d.refuseLocked(r.Key, false, err.Error())
		return
	}
	// qits-5443: the runner makes a request's folder a moment after the hold. Refused in the words
	// checkout reads (volumeRefused), and not remembered, the step waits and is offered again; the
	// volume is held anew after volumePatience.
	if r.WorkKey != "" {
		if fi, err := os.Stat(filepath.Join(d.WorkRoot, r.WorkKey)); err != nil || !fi.IsDir() {
			d.refuseLocked(r.Key, false, fmt.Sprintf(daemonproto.VolumeNotHeld, r.WorkKey))
			return
		}
	}
	// qits-5518: the last check. Not remembered either: the key starts once the
	// new mirror serves. A build with the shared builder's address was let in by
	// the runner, which waits for its end; refused, both would wait.
	if r.Env[daemonproto.EnvSharedBuildHost] == "" {
		if why := d.mirrorWaitsLocked(); why != "" {
			d.refuseLocked(r.Key, false, why)
			return
		}
	}
	d.unstickLocked(daemonproto.TypeRefused, r.Key)
	dir := filepath.Join(d.State, r.Key)
	if err := os.MkdirAll(d.State, 0o700); err != nil {
		d.refuseLocked(r.Key, false, "the state directory: "+err.Error())
		return
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		// A directory of the key not held (a recovery that could not read it):
		// never run it again.
		d.refuseLocked(r.Key, false, "the step's directory: "+err.Error())
		return
	}
	b, _ := json.Marshal(acc)
	if err := writeAtomic(filepath.Join(dir, fileAccepted), b); err != nil {
		os.RemoveAll(dir)
		d.refuseLocked(r.Key, false, "the step was not accepted: "+err.Error())
		return
	}
	s := &step{key: r.Key, dir: dir, state: daemonproto.StateRunning, tag: acc.Tag, done: make(chan struct{})}
	for _, k := range sortedKeys(r.Env) {
		if v := r.Env[k]; utf8.RuneCountInString(v) >= MinSecret && IsSecret(k) {
			s.secrets = append(s.secrets, []byte(v))
		}
	}
	d.steps[r.Key] = s
	d.startLocked(s, r, acc, secretFiles)
}

// accept checks r and is what of it is written down; secretFiles are the
// variables that go to files.
func (d *Daemon) accept(r *daemonproto.Run) (accepted, []string, error) {
	var tagBytes [8]byte
	_, _ = rand.Read(tagBytes[:])
	acc := accepted{
		Key:         r.Key,
		Script:      r.Script,
		SecretFiles: r.SecretFiles,
		AcceptedAt:  time.Now().UTC(),
		Tag:         hex.EncodeToString(tagBytes[:]),
	}
	// Also beside a Workdir: run looks for its folder under WorkRoot.
	if r.WorkKey != "" && !validKey(r.WorkKey) {
		return acc, nil, fmt.Errorf("%q is not a work key", r.WorkKey)
	}
	switch {
	case r.Workdir != "":
		if !filepath.IsAbs(r.Workdir) {
			return acc, nil, fmt.Errorf("the workdir %q is not absolute", r.Workdir)
		}
		acc.Workdir = r.Workdir
	case r.WorkKey != "":
		acc.Workdir = filepath.Join(d.WorkRoot, r.WorkKey)
	default:
		acc.Workdir = "/tmp"
	}
	var secretFiles []string
	for _, k := range sortedKeys(r.Env) {
		v := r.Env[k]
		if !envKeyRule.MatchString(k) {
			return acc, nil, fmt.Errorf("%q is not a variable name", k)
		}
		if strings.ContainsRune(v, 0) {
			return acc, nil, fmt.Errorf("the value of %s holds a NUL", k)
		}
		if !IsSecret(k) {
			if acc.Env == nil {
				acc.Env = map[string]string{}
			}
			acc.Env[k] = v
			continue
		}
		acc.SecretKeys = append(acc.SecretKeys, k)
		if utf8.RuneCountInString(v) >= MinSecret {
			acc.Secrets++
		}
		if r.SecretFiles {
			secretFiles = append(secretFiles, k)
		}
	}
	if len(secretFiles) > 0 {
		if ok, fs := d.IsTmpfs(d.ShmRoot); !ok {
			return acc, nil, fmt.Errorf("%s is not a tmpfs (%s), so the secret files of %s would reach a disk",
				d.ShmRoot, orNone(fs), strings.Join(secretFiles, ", "))
		}
	}
	return acc, secretFiles, nil
}

func orNone(fs string) string {
	if fs == "" {
		return "no filesystem"
	}
	return fs
}

// startLocked starts s. A step that cannot start (its workdir, its secret
// files, its shell) ends at once with 126 and a line in its log, as the
// runner's Inner script has it.
func (d *Daemon) startLocked(s *step, r *daemonproto.Run, acc accepted, secretFiles []string) {
	workdir := acc.Workdir
	logPath := filepath.Join(s.dir, fileLog)
	logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		d.failLocked(s, nil, "qits: cannot open the step's log: "+err.Error())
		return
	}
	env := mergeEnv(d.Environ, r.Env)
	env = append(dropEnv(env, []string{stepTagEnv}), stepTagEnv+"="+s.tag)
	if r.Env["TMPDIR"] == "" {
		tmpDir := filepath.Join(os.TempDir(), "qits-step-"+s.tag)
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			d.failLocked(s, logf, "qits: cannot create the step's temporary directory: "+err.Error())
			return
		}
		s.tmpDir = tmpDir
		env = append(dropEnv(env, []string{"TMPDIR"}), "TMPDIR="+tmpDir)
	}
	if len(secretFiles) > 0 {
		s.shm = filepath.Join(d.ShmRoot, "qits-step."+s.key)
		files, err := writeSecretFiles(s.shm, secretFiles, r.Env)
		if err != nil {
			d.failLocked(s, logf, "qits: cannot write the step's secret files: "+err.Error())
			return
		}
		env = dropEnv(env, secretFiles)
		env = append(env, files...)
	}
	shell, flag := "/bin/sh", "-c"
	if p, err := exec.LookPath("bash"); err == nil {
		shell = p
	}
	cmd := exec.Command(shell, flag, r.Script)
	cmd.Env = env
	cmd.Dir = workdir
	cmd.Stdin = nil // os/exec: /dev/null
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if fi, err := os.Stat(workdir); err != nil || !fi.IsDir() {
		d.failLocked(s, logf, "qits: cannot enter "+workdir)
		return
	}
	oom0 := oomKills(d.MemoryEvents)
	d.meterStartLocked(s)
	if err := cmd.Start(); err != nil {
		d.failLocked(s, logf, "qits: cannot start the step in "+workdir+": "+err.Error())
		return
	}
	now := time.Now().UTC()
	s.pid, s.startedAt = cmd.Process.Pid, &now
	if p, err := readProc(s.pid); err == nil { // there until cmd.Wait, also when it has ended
		s.born = p.born
	}
	if err := writeAtomic(filepath.Join(s.dir, filePid), fmt.Appendf(nil, "%d %s\n", s.pid, now.Format(time.RFC3339Nano))); err != nil {
		d.Log.Warn("step daemon: the pid file was not written", "key", s.key, "error", err)
	}
	d.Log.Info("step daemon: started", "key", s.key, "pid", s.pid)
	d.stickLocked(daemonproto.TypeStarted, s.key, s.started())
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		err := cmd.Wait()
		ended := time.Now()
		code := exitCode(cmd.ProcessState, err)

		// Reap any lingering processes left by this step (qits-5884) before
		// closing logf and marking the step ended.
		f := &family{pid: s.pid, born: s.born, tag: s.tag, seen: map[int]uint64{}}
		if lingering := d.reapLingering(s, f); len(lingering) > 0 {
			line := formatLingering(lingering)
			d.Log.Info("step daemon: stopped lingering processes", "key", s.key, "processes", line)
			fmt.Fprintln(logf, line)
		}
		oom := oomKills(d.MemoryEvents) > oom0
		if oom && killedBySignal(cmd.ProcessState) && !logHasOOMFooter(logPath) {
			if others := otherProcesses(f); len(others) > 0 {
				fmt.Fprintln(logf, formatOtherProcesses(others))
			}
		}
		logf.Close()

		d.lockEnded(s)
		defer d.mu.Unlock()
		last, measured := d.Meter.Read()
		if s.usage != nil && measured {
			s.usage.End = last
		} else {
			s.usage = nil
		}
		state := daemonproto.StateExited
		if s.cancelled {
			state = daemonproto.StateCancelled
		}
		// From when it was accepted, before the look at the runner's wait: a
		// mirror stopped between that look and the start is stopped under it.
		if code != 0 && !s.cancelled && !oom && d.mirrorStoppedLocked(acc.AcceptedAt, ended) {
			d.Log.Warn("step daemon: a step failed after the node mirror was stopped under it; it is lost", "key", s.key, "exit", code)
			d.endLocked(s, daemonproto.StateLost, nil, false, MirrorReplaced)
			return
		}
		d.endLocked(s, state, &code, oom, "")
	}()
}

// failLocked ends s, which did not start, with 126 and line in its log.
func (d *Daemon) failLocked(s *step, logf *os.File, line string) {
	if logf != nil {
		fmt.Fprintln(logf, line)
		logf.Close()
	}
	now := time.Now().UTC()
	s.startedAt = &now
	d.stickLocked(daemonproto.TypeStarted, s.key, s.started())
	code := 126
	d.endLocked(s, daemonproto.StateExited, &code, false, line)
}

// endLocked records s ended: its exit file first, then the frame.
func (d *Daemon) endLocked(s *step, state string, code *int, oom bool, detail string) {
	if s.shm != "" {
		os.RemoveAll(s.shm)
	}
	if s.tmpDir != "" {
		os.RemoveAll(s.tmpDir)
	}
	now := time.Now().UTC()
	s.state, s.exitCode, s.oom, s.detail, s.endedAt = state, code, oom, detail, &now
	if err := writeAtomic(filepath.Join(s.dir, fileExit), []byte(exitLine(s))); err != nil {
		d.Log.Warn("step daemon: the exit file was not written", "key", s.key, "error", err)
	}
	d.Log.Info("step daemon: ended", "key", s.key, "state", state, "exit", codeString(code), "oom", oom)
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	d.stickLocked(daemonproto.TypeExited, s.key, s.exited())
}

// exitMirror is the exit file's fifth field for MirrorReplaced. A daemon from
// before qits-5518 reads four and gives LostDetail.
const exitMirror = "mirror"

// exitLine is the exit file: "<code> <oom 0|1> <ended RFC3339> <state>",
// "-" for no code, and exitMirror after it for MirrorReplaced.
func exitLine(s *step) string {
	oom := 0
	if s.oom {
		oom = 1
	}
	line := fmt.Sprintf("%s %d %s %s", codeString(s.exitCode), oom, s.endedAt.Format(time.RFC3339Nano), s.state)
	if s.state == daemonproto.StateLost && s.detail == MirrorReplaced {
		line += " " + exitMirror
	}
	return line + "\n"
}

func codeString(code *int) string {
	if code == nil {
		return "-"
	}
	return strconv.Itoa(*code)
}

// parseExit reads an exit file back into s.
func parseExit(s *step, b []byte) error {
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return fmt.Errorf("not an exit line: %q", b)
	}
	if f[0] != "-" {
		c, err := strconv.Atoi(f[0])
		if err != nil {
			return err
		}
		s.exitCode = &c
	}
	s.oom = f[1] == "1"
	t, err := time.Parse(time.RFC3339Nano, f[2])
	if err != nil {
		return err
	}
	s.endedAt = &t
	s.state = daemonproto.StateExited
	if len(f) > 3 {
		s.state = f[3]
	}
	if s.state == daemonproto.StateLost {
		s.detail = LostDetail
		if len(f) > 4 && f[4] == exitMirror {
			s.detail = MirrorReplaced
		}
	}
	return nil
}

// exitCode is a process's code; one killed by a signal is 128+signal.
func exitCode(ps *os.ProcessState, err error) int {
	if ps == nil {
		return 126
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

func killedBySignal(ps *os.ProcessState) bool {
	if ps == nil {
		return false
	}
	ws, ok := ps.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// forget drops an ended step's log and files and keeps its key, its exit and
// a forgotten marker.
func (d *Daemon) forget(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.steps[key]
	if !ok || s.state == daemonproto.StateRunning {
		return
	}
	for _, f := range []string{fileLog, fileAccepted, filePid} {
		os.Remove(filepath.Join(s.dir, f))
	}
	if err := writeAtomic(filepath.Join(s.dir, fileForgotten), nil); err != nil {
		d.Log.Warn("step daemon: the forgotten marker was not written", "key", key, "error", err)
	}
	s.forgotten, s.secrets = true, nil
}

// Recover reads the state directory: an ended step keeps its state, one with
// no exit and no live process is LOST (a sticky Exited says so), one whose
// process lives is RUNNING and polled until it ends.
func (d *Daemon) Recover() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.steps == nil {
		d.steps = map[string]*step{}
	}
	if err := os.MkdirAll(d.State, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(d.State)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !validKey(e.Name()) {
			continue
		}
		s := &step{key: e.Name(), dir: filepath.Join(d.State, e.Name()), done: make(chan struct{})}
		d.steps[s.key] = s
		if _, err := os.Stat(filepath.Join(s.dir, fileForgotten)); err == nil {
			s.forgotten = true
		}
		var acc accepted
		if b, err := os.ReadFile(filepath.Join(s.dir, fileAccepted)); err == nil {
			if json.Unmarshal(b, &acc) == nil {
				s.withheld = acc.Secrets > 0
				if len(acc.SecretKeys) > 0 && acc.SecretFiles {
					s.shm = filepath.Join(d.ShmRoot, "qits-step."+s.key)
				}
			}
		}
		pid, started := readPid(filepath.Join(s.dir, filePid))
		s.pid = pid
		if !started.IsZero() {
			s.startedAt = &started
		}
		if b, err := os.ReadFile(filepath.Join(s.dir, fileExit)); err == nil {
			if err := parseExit(s, b); err == nil {
				close(s.done)
				continue
			}
		}
		if pid > 0 && alive(pid, started) {
			s.state = daemonproto.StateRunning
			if p, err := readProc(pid); err == nil {
				s.born = p.born
			}
			s.tag = acc.Tag
			if s.tag != "" && acc.Env["TMPDIR"] == "" {
				s.tmpDir = filepath.Join(os.TempDir(), "qits-step-"+s.tag)
			}
			d.Log.Info("step daemon: a step from before runs on", "key", s.key, "pid", pid)
			d.wg.Add(1)
			go d.poll(s)
			continue
		}
		d.Log.Warn("step daemon: a step from before is lost", "key", s.key)
		d.endLocked(s, daemonproto.StateLost, nil, false, LostDetail)
	}
	return nil
}

// reapLingering reaps processes still running after a step's shell has ended
// (qits-5884). When cancel or stopAll is already ending the step, it waits for
// that teardown to finish and returns nil so no lingering-process line is
// logged (qits-6125).
func (d *Daemon) reapLingering(s *step, f *family) []proc {
	d.mu.Lock()
	if ending := s.ending; ending != nil {
		d.mu.Unlock()
		<-ending
		return nil
	}
	d.mu.Unlock()

	lingering, _ := f.left()
	if len(lingering) == 0 {
		return nil
	}

	d.mu.Lock()
	if ending := s.ending; ending != nil {
		d.mu.Unlock()
		<-ending
		return nil
	}
	ending := make(chan struct{})
	s.ending = ending
	d.mu.Unlock()

	d.endProcesses(s.key, f)
	close(ending)
	return lingering
}

// poll waits on a step that is not the daemon's child: its code is unknown.
func (d *Daemon) poll(s *step) {
	defer d.wg.Done()
	started := time.Time{}
	if s.startedAt != nil {
		started = *s.startedAt
	}
	for alive(s.pid, started) {
		time.Sleep(500 * time.Millisecond)
	}
	f := &family{pid: s.pid, born: s.born, tag: s.tag, seen: map[int]uint64{}}
	if lingering := d.reapLingering(s, f); len(lingering) > 0 {
		line := formatLingering(lingering)
		d.Log.Info("step daemon: stopped lingering processes", "key", s.key, "processes", line)
		if logf, err := os.OpenFile(filepath.Join(s.dir, fileLog), os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			fmt.Fprintln(logf, line)
			logf.Close()
		}
	}
	d.lockEnded(s)
	defer d.mu.Unlock()
	state := daemonproto.StateLost
	if s.cancelled {
		state = daemonproto.StateCancelled
	}
	d.endLocked(s, state, nil, false, LostDetail)
}

func readPid(path string) (int, time.Time) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, time.Time{}
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, time.Time{}
	}
	pid, _ := strconv.Atoi(f[0])
	var t time.Time
	if len(f) > 1 {
		t, _ = time.Parse(time.RFC3339Nano, f[1])
	}
	return pid, t
}

// alive says pid runs and is the process started at started: a pid of
// another container's life is another process, told apart by its start
// time (/proc/<pid>/stat against the boot time).
func alive(pid int, started time.Time) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// Fields after the command, which is in parentheses and may hold spaces.
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 || f[0] == "Z" {
		return false
	}
	if started.IsZero() {
		return true
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return true
	}
	boot := bootTime()
	if boot.IsZero() {
		return true
	}
	at := boot.Add(time.Duration(ticks) * time.Second / clockTicks)
	diff := at.Sub(started)
	return diff > -3*time.Second && diff < 3*time.Second
}

// clockTicks is USER_HZ, 100 on every Linux the platform runs.
const clockTicks = 100

func bootTime() time.Time {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err == nil {
				return time.Unix(n, 0)
			}
		}
	}
	return time.Time{}
}

// oomKills is memory.events' oom_kill, 0 when unreadable.
func oomKills(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

// writeSecretFiles writes each of keys' values to dir/<KEY> (dir 0700, file
// 0400) and answers the <KEY>_FILE variables naming them.
func writeSecretFiles(dir string, keys []string, env map[string]string) ([]string, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	var out []string
	for _, k := range keys {
		p := filepath.Join(dir, k)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
		if err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
		_, werr := f.WriteString(env[k])
		cerr := f.Close()
		if err := errors.Join(werr, cerr); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
		out = append(out, k+"_FILE="+p)
	}
	return out, nil
}

// IsTmpfs says whether path is on a tmpfs, by the longest mount point of
// /proc/mounts that holds it (as the runner's Start script reads it), and
// names the filesystem it is on.
func IsTmpfs(path string) (bool, string) {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false, ""
	}
	return tmpfsIn(string(b), path)
}

func tmpfsIn(mounts, path string) (bool, string) {
	p := strings.TrimSuffix(filepath.Clean(path), "/") + "/"
	best, fs := "", ""
	for line := range strings.SplitSeq(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		mp := strings.TrimSuffix(f[1], "/") + "/"
		if strings.HasPrefix(p, mp) && len(mp) >= len(best) {
			best, fs = mp, f[2]
		}
	}
	return fs == "tmpfs", fs
}

// writeAtomic writes path through a temporary file and a rename.
func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mergeEnv is base with add set over it (add wins).
func mergeEnv(base []string, add map[string]string) []string {
	drop := make([]string, 0, len(add))
	for k := range add {
		drop = append(drop, k)
	}
	out := dropEnv(base, drop)
	for _, k := range sortedKeys(add) {
		out = append(out, k+"="+add[k])
	}
	return out
}

// dropEnv is env without the variables keys names.
func dropEnv(env []string, keys []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(keys, k) {
			out = append(out, kv)
		}
	}
	return out
}

const (
	sigTERM = syscall.SIGTERM
	sigKILL = syscall.SIGKILL
)
