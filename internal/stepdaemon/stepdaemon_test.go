package stepdaemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	dp "qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

func TestRunStartsReportsAndHelloListsIt(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	d.LeaseID, d.TargetID, d.Version = "lease-1", "target-1", "v1"
	serve(t, d)
	p, h := dr.accept(t)
	if h.LeaseID != "lease-1" || h.TargetID != "target-1" || h.Version != "v1" || len(h.Steps) != 0 {
		t.Fatalf("hello = %#v", h)
	}
	p.send(t, run("step-1-1", "echo hello; echo to-stderr >&2; exit 3"))
	st := until[dp.Started](t, p, "step-1-1")
	if st.StartedAt.IsZero() {
		t.Error("started has no time")
	}
	ex := until[dp.Exited](t, p, "step-1-1")
	if ex.State != dp.StateExited || ex.ExitCode == nil || *ex.ExitCode != 3 || ex.EndedAt == nil {
		t.Fatalf("exited = %#v", ex.Step)
	}
	p.send(t, readLog("step-1-1", 0))
	page := until[dp.LogPage](t, p, "step-1-1")
	if page.Text != "hello\nto-stderr\n" || page.Size != int64(len(page.Text)) || page.RequestID != "r-step-1-1" {
		t.Fatalf("page = %#v", page)
	}
	p.send(t, readLog("step-1-1", 6))
	if page := until[dp.LogPage](t, p, "step-1-1"); page.Text != "to-stderr\n" || page.Offset != 6 {
		t.Fatalf("page from 6 = %#v", page)
	}
	p.send(t, readLog("nope", 0))
	if page := until[dp.LogPage](t, p, "nope"); !page.Missing {
		t.Fatalf("an unknown key's page = %#v", page)
	}
	// The exit file is on disk.
	b, err := os.ReadFile(filepath.Join(d.State, "step-1-1", "exit"))
	if err != nil || !strings.HasPrefix(string(b), "3 0 ") || !strings.HasSuffix(string(b), " EXITED\n") {
		t.Fatalf("exit file = %q, %v", b, err)
	}

	p.close()
	_, h = dr.accept(t)
	s, ok := stepsByKey(h)["step-1-1"]
	if !ok || s.State != dp.StateExited || *s.ExitCode != 3 || s.LogBytes != 16 {
		t.Fatalf("hello after reconnect = %#v", h.Steps)
	}
	for _, a := range dr.headers() {
		if a != "Bearer "+testToken {
			t.Fatalf("authorization = %q", a)
		}
	}
}

func TestARunRunsOnce(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	count := filepath.Join(t.TempDir(), "count")
	r := run("step-2-1", `echo ran >> "$COUNT"; sleep 0.5`)
	r.Env = map[string]string{"COUNT": count}
	p.send(t, r)
	until[dp.Started](t, p, "step-2-1")
	p.send(t, r)
	until[dp.Started](t, p, "step-2-1") // re-sent: it runs
	p.close()

	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-2-1"]; s.State != dp.StateRunning {
		t.Fatalf("hello = %#v", h.Steps)
	}
	p.send(t, r)
	until[dp.Exited](t, p, "step-2-1")
	p.send(t, r)
	if ex := until[dp.Exited](t, p, "step-2-1"); *ex.ExitCode != 0 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	time.Sleep(200 * time.Millisecond)
	b, _ := os.ReadFile(count)
	if string(b) != "ran\n" {
		t.Fatalf("the step ran %q", b)
	}
}

func TestBusyBeyondMaxRunning(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	if d.MaxRunning != dp.MaxRunning {
		t.Fatalf("MaxRunning = %d", d.MaxRunning)
	}
	for i := range dp.MaxRunning {
		p.send(t, run(fmt.Sprintf("step-3-%d", i), "sleep 30"))
		until[dp.Started](t, p, fmt.Sprintf("step-3-%d", i))
	}
	p.send(t, run("step-3-x", "echo x"))
	ref := until[dp.Refused](t, p, "step-3-x")
	if !ref.Busy {
		t.Fatalf("refused = %#v", ref)
	}
	p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "step-3-0"})
	until[dp.Exited](t, p, "step-3-0")
	p.send(t, run("step-3-x", "echo x"))
	until[dp.Started](t, p, "step-3-x")
	if ex := until[dp.Exited](t, p, "step-3-x"); *ex.ExitCode != 0 {
		t.Fatalf("exited = %#v", ex.Step)
	}
}

func TestCancel(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)

	p.send(t, run("step-4-1", "sleep 30"))
	until[dp.Started](t, p, "step-4-1")
	at := time.Now()
	p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "step-4-1"})
	ex := until[dp.Exited](t, p, "step-4-1")
	if ex.State != dp.StateCancelled || *ex.ExitCode != 128+15 || time.Since(at) > d.Grace {
		t.Fatalf("cancelled = %#v after %s", ex.Step, time.Since(at))
	}

	// One that ignores TERM is killed after the grace, with its group.
	p.send(t, run("step-4-2", `trap "" TERM; sleep 30 & wait; sleep 30`))
	until[dp.Started](t, p, "step-4-2")
	time.Sleep(200 * time.Millisecond)
	at = time.Now()
	p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "step-4-2"})
	ex = until[dp.Exited](t, p, "step-4-2")
	took := time.Since(at)
	if ex.State != dp.StateCancelled || *ex.ExitCode != 128+9 || took < d.Grace || took > d.Grace+3*time.Second {
		t.Fatalf("killed = %#v after %s", ex.Step, took)
	}
	// An ended or unknown key: nothing.
	p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "step-4-1"})
	p.send(t, dp.Cancel{Type: dp.TypeCancel, Key: "nope"})
	p.send(t, readLog("step-4-1", 0))
	nextIs[dp.LogPage](t, p)
}

func TestExitCodes(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	p.send(t, run("step-5-1", "kill -9 $$"))
	if ex := until[dp.Exited](t, p, "step-5-1"); *ex.ExitCode != 137 {
		t.Fatalf("killed = %#v", ex.Step)
	}
	// A missing workdir without a WorkKey: 126 with a line in the log, as the runner does.
	r := run("step-5-2", "echo never")
	r.Workdir = filepath.Join(d.WorkRoot, "missing")
	p.send(t, r)
	if ex := until[dp.Exited](t, p, "step-5-2"); *ex.ExitCode != 126 {
		t.Fatalf("no workdir = %#v", ex.Step)
	}
	p.send(t, readLog("step-5-2", 0))
	if page := until[dp.LogPage](t, p, "step-5-2"); !strings.Contains(page.Text, "cannot enter "+filepath.Join(d.WorkRoot, "missing")) {
		t.Fatalf("page = %#v", page)
	}
	// The work key's directory is the cwd.
	os.Mkdir(filepath.Join(d.WorkRoot, "wk"), 0o700)
	r = run("step-5-3", "pwd")
	r.WorkKey = "wk"
	p.send(t, r)
	until[dp.Exited](t, p, "step-5-3")
	p.send(t, readLog("step-5-3", 0))
	if page := until[dp.LogPage](t, p, "step-5-3"); page.Text != filepath.Join(d.WorkRoot, "wk")+"\n" {
		t.Fatalf("page = %#v", page)
	}
	// Bad keys are refused and not held.
	for _, k := range []string{"..", "a/b", ""} {
		p.send(t, run(k, "true"))
		if ref := until[dp.Refused](t, p, k); ref.Busy {
			t.Fatalf("refused = %#v", ref)
		}
	}
	// An unknown frame is skipped.
	if err := p.c.Write(t.Context(), 1, []byte(`{"type":"bogus"}`)); err != nil {
		t.Fatal(err)
	}
	p.send(t, readLog("step-5-1", 0))
	nextIs[dp.LogPage](t, p)
}

// A preparer step whose work folder is not there yet is refused and not
// remembered: the same key runs once the folder is made (qits-5443).
func TestAMissingWorkFolderIsRefused(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	folder := filepath.Join(d.WorkRoot, "rel-a")
	for key, workdir := range map[string]string{"step-6-1": "", "step-6-2": folder} {
		r := run(key, "true")
		r.WorkKey, r.Workdir = "rel-a", workdir
		p.send(t, r)
		ref := until[dp.Refused](t, p, key)
		if ref.Busy || ref.Reason != "the work volume of rel-a is not held on this target" {
			t.Fatalf("refused = %#v", ref)
		}
		if _, err := os.Stat(filepath.Join(d.State, key)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the refused key is remembered: %v", err)
		}
		p.send(t, ack(dp.TypeRefused, key))
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for key, workdir := range map[string]string{"step-6-1": "", "step-6-2": folder} {
		r := run(key, "true")
		r.WorkKey, r.Workdir = "rel-a", workdir
		p.send(t, r)
		if ex := until[dp.Exited](t, p, key); ex.State != dp.StateExited || ex.ExitCode == nil || *ex.ExitCode != 0 {
			t.Fatalf("exited = %#v", ex.Step)
		}
	}
}

func TestSecretFiles(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	// The daemon's own variables never reach a step.
	d.Environ = Scrub(append(os.Environ(), dp.EnvToken+"=leaked-token", dp.EnvURL+"=ws://x", dp.EnvState+"=/s", EnvTokenFD+"=3"))
	serve(t, d)
	p, _ := dr.accept(t)
	const secret = "s3cr3t-value-0042"
	r := run("step-6-1", `echo "env:${API_TOKEN:-unset}"
echo "file:$(cat "$API_TOKEN_FILE")"
stat -c %a "$API_TOKEN_FILE"
echo "dir:$(dirname "$API_TOKEN_FILE")"
echo "own:$(env | grep -c QITS_RELEASE_DAEMON)"
echo "plain:$PLAIN"
sleep 0.3`)
	r.Env = map[string]string{"API_TOKEN": secret, "PLAIN": "visible"}
	r.SecretFiles = true
	p.send(t, r)
	until[dp.Started](t, p, "step-6-1")
	shm := filepath.Join(d.ShmRoot, "qits-step.step-6-1")
	if fi, err := os.Stat(shm); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the secret dir: %v %v", fi, err)
	}
	until[dp.Exited](t, p, "step-6-1")
	if _, err := os.Stat(shm); !os.IsNotExist(err) {
		t.Fatalf("the secret dir stays: %v", err)
	}
	p.send(t, readLog("step-6-1", 0))
	page := until[dp.LogPage](t, p, "step-6-1")
	want := "env:unset\nfile:***\n400\ndir:" + shm + "\nown:0\nplain:visible\n"
	if page.Text != want {
		t.Fatalf("page = %q, want %q", page.Text, want)
	}
	// The raw log holds it (the step printed it), nothing else on disk does.
	filepath.WalkDir(d.State, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() == "log" {
			return err
		}
		if b, _ := os.ReadFile(path); bytes.Contains(b, []byte(secret)) {
			t.Errorf("%s holds the secret", path)
		}
		return nil
	})
	var acc accepted
	b, _ := os.ReadFile(filepath.Join(d.State, "step-6-1", "accepted"))
	if err := json.Unmarshal(b, &acc); err != nil || acc.Secrets != 1 || acc.SecretKeys[0] != "API_TOKEN" || acc.Env["PLAIN"] != "visible" {
		t.Fatalf("accepted = %s (%v)", b, err)
	}

	// Without secret files the variable stays, and its value is redacted.
	r = run("step-6-2", `echo "env:$API_TOKEN"`)
	r.Env = map[string]string{"API_TOKEN": secret}
	p.send(t, r)
	until[dp.Exited](t, p, "step-6-2")
	p.send(t, readLog("step-6-2", 0))
	if page := until[dp.LogPage](t, p, "step-6-2"); page.Text != "env:***\n" {
		t.Fatalf("page = %q", page.Text)
	}
}

func TestSecretFilesRefusedOffTmpfs(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	d.IsTmpfs = func(string) (bool, string) { return false, "ext4" }
	serve(t, d)
	p, _ := dr.accept(t)
	r := run("step-7-1", "true")
	r.Env = map[string]string{"GIT_PASSWORD": "whatever-it-is"}
	r.SecretFiles = true
	p.send(t, r)
	ref := until[dp.Refused](t, p, "step-7-1")
	if ref.Busy || !strings.Contains(ref.Reason, "not a tmpfs (ext4)") || !strings.Contains(ref.Reason, "GIT_PASSWORD") {
		t.Fatalf("refused = %#v", ref)
	}
	if _, err := os.Stat(filepath.Join(d.State, "step-7-1")); !os.IsNotExist(err) {
		t.Fatalf("a refused step has a directory: %v", err)
	}
}

func TestTmpfsIn(t *testing.T) {
	mounts := "overlay / overlay rw 0 0\nshm /dev/shm tmpfs rw 0 0\n/dev/sda1 /dev/shm/disk ext4 rw 0 0\n"
	for path, want := range map[string]bool{"/dev/shm": true, "/dev/shm/x": true, "/dev/shm/disk/y": false, "/tmp": false, "/dev/shmx": false} {
		if got, _ := tmpfsIn(mounts, path); got != want {
			t.Errorf("tmpfsIn(%s) = %v", path, got)
		}
	}
	if ok, fs := IsTmpfs("/dev/shm"); !ok {
		t.Errorf("/dev/shm of this container is %q, the secret-file tests need a tmpfs", fs)
	}
}

func TestReconnectKeepsTheStepAndResendsUntilAcked(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	p.send(t, run("step-8-1", "sleep 1; echo done"))
	until[dp.Started](t, p, "step-8-1")
	p.send(t, ack(dp.TypeStarted, "step-8-1"))
	time.Sleep(50 * time.Millisecond)
	p.close()

	p, h := dr.accept(t)
	if s := stepsByKey(h)["step-8-1"]; s.State != dp.StateRunning {
		t.Fatalf("hello = %#v", h.Steps)
	}
	ex := nextIs[dp.Exited](t, p) // the step ran on; Started was acked
	if ex.Key != "step-8-1" || *ex.ExitCode != 0 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	p.close()

	p, h = dr.accept(t)
	if s := stepsByKey(h)["step-8-1"]; s.State != dp.StateExited {
		t.Fatalf("hello = %#v", h.Steps)
	}
	if ex := nextIs[dp.Exited](t, p); ex.Key != "step-8-1" {
		t.Fatalf("re-sent = %#v", ex)
	}
	p.send(t, ack(dp.TypeExited, "step-8-1"))
	time.Sleep(50 * time.Millisecond)
	p.close()

	p, _ = dr.accept(t)
	p.send(t, readLog("step-8-1", 0))
	if page := nextIs[dp.LogPage](t, p); page.Text != "done\n" {
		t.Fatalf("page = %#v", page)
	}
	p.none(t, 200*time.Millisecond)
}

func TestRecoverMarksLostAndKeepsEnded(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	write := func(key, name, body string) {
		os.MkdirAll(filepath.Join(d.State, key), 0o700)
		if err := os.WriteFile(filepath.Join(d.State, key, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("step-9-1", "accepted", `{"key":"step-9-1","script":"sleep 1","secrets":0}`)
	write("step-9-1", "pid", fmt.Sprintf("%d %s\n", gone.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano)))
	write("step-9-1", "log", "half a log\n")
	write("step-9-2", "accepted", `{"key":"step-9-2","script":"true","secrets":1}`)
	write("step-9-2", "log", "a token was here\n")
	write("step-9-2", "exit", "0 0 2026-12-25T10:00:00Z EXITED\n")
	// A process that runs, but is not the step (another start time).
	write("step-9-3", "accepted", `{"key":"step-9-3","script":"true"}`)
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	write("step-9-3", "pid", fmt.Sprintf("%d 2020-01-01T00:00:00Z\n", other.Process.Pid))
	serve(t, d)
	p, h := dr.accept(t)
	steps := stepsByKey(h)
	if s := steps["step-9-1"]; s.State != dp.StateLost || s.ExitCode != nil || s.Detail != LostDetail || s.LogBytes != 11 {
		t.Fatalf("lost = %#v", s)
	}
	if s := steps["step-9-2"]; s.State != dp.StateExited || *s.ExitCode != 0 {
		t.Fatalf("ended = %#v", s)
	}
	if s := steps["step-9-3"]; s.State != dp.StateLost {
		t.Fatalf("pid of another = %#v", s)
	}
	seen := map[string]bool{}
	for range 2 {
		ex := nextIs[dp.Exited](t, p)
		if ex.State != dp.StateLost {
			t.Fatalf("exited = %#v", ex.Step)
		}
		seen[ex.Key] = true
	}
	if !seen["step-9-1"] || !seen["step-9-3"] {
		t.Fatalf("lost frames for %v", seen)
	}
	if b, _ := os.ReadFile(filepath.Join(d.State, "step-9-1", "exit")); !strings.HasSuffix(string(b), " LOST\n") || !strings.HasPrefix(string(b), "- 0 ") {
		t.Fatalf("exit file = %q", b)
	}
	// Its log is read as it is; one started with a secret is withheld.
	p.send(t, readLog("step-9-1", 0))
	if page := until[dp.LogPage](t, p, "step-9-1"); page.Text != "half a log\n" {
		t.Fatalf("page = %#v", page)
	}
	p.send(t, readLog("step-9-2", 0))
	if page := until[dp.LogPage](t, p, "step-9-2"); page.Error != Withheld || page.Text != "" {
		t.Fatalf("withheld page = %#v", page)
	}
	// A held key is never run again.
	p.send(t, run("step-9-1", "true"))
	if ex := until[dp.Exited](t, p, "step-9-1"); ex.State != dp.StateLost {
		t.Fatalf("re-run = %#v", ex.Step)
	}
}

func TestForget(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	p.send(t, run("step-10-1", "echo x"))
	until[dp.Exited](t, p, "step-10-1")
	p.send(t, dp.Forget{Type: dp.TypeForget, Key: "step-10-1"})
	p.send(t, readLog("step-10-1", 0))
	if page := until[dp.LogPage](t, p, "step-10-1"); !page.Missing {
		t.Fatalf("page = %#v", page)
	}
	dir := filepath.Join(d.State, "step-10-1")
	if _, err := os.Stat(filepath.Join(dir, "log")); !os.IsNotExist(err) {
		t.Fatalf("the log stays: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "forgotten")); err != nil {
		t.Fatal(err)
	}
	p.send(t, run("step-10-1", "echo again"))
	if ex := until[dp.Exited](t, p, "step-10-1"); *ex.ExitCode != 0 {
		t.Fatalf("exited = %#v", ex.Step)
	}
	if _, err := os.Stat(filepath.Join(dir, "log")); !os.IsNotExist(err) {
		t.Fatalf("a forgotten key ran again: %v", err)
	}
}

func TestUnauthorizedKeepsRetrying(t *testing.T) {
	dr := newDoor(t)
	dr.reject.Store(3)
	d := testDaemon(t, dr.url())
	serve(t, d)
	dr.accept(t)
	if n := dr.attempts.Load(); n < 4 {
		t.Fatalf("attempts = %d", n)
	}
}

func TestBackoff(t *testing.T) {
	d := New("ws://x", "t")
	for n, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second} {
		if got := d.Backoff(n); got != want {
			t.Errorf("Backoff(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestPageRedactsAcrossTheEdge(t *testing.T) {
	log := []byte("aaaaSECRETVALUEbbbb\nSECRETVALUE")
	secrets := [][]byte{[]byte("SECRETVALUE")}
	size := int64(len(log))
	var got []string
	for off := int64(0); off < size; {
		text, next, err := Page(bytes.NewReader(log), off, 8, size, secrets, false)
		if err != nil {
			t.Fatal(err)
		}
		if next != min(off+8, size) {
			t.Fatalf("next of %d = %d", off, next)
		}
		if strings.Contains(text, "SEC") || strings.Contains(text, "VAL") || strings.Contains(text, "UE") {
			t.Fatalf("a piece of the secret in %q", text)
		}
		got = append(got, text)
		off = next
	}
	if want := []string{"aaaa***", "***b", "bbb\n***", "***"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("pages = %q, want %q", got, want)
	}
	if text, next, _ := Page(bytes.NewReader(log), 0, 0, size, secrets, false); text != "aaaa***bbbb\n***" || next != size {
		t.Fatalf("whole = %q, %d", text, next)
	}
	if text, next, _ := Page(bytes.NewReader(log), size+5, 0, size, secrets, false); text != "" || next != size+5 {
		t.Fatalf("past the end = %q, %d", text, next)
	}
}

// pages reads all of log in pages of limit bytes: their texts, and the
// offsets each started at.
func pages(t *testing.T, log []byte, limit int) ([]string, []int64) {
	t.Helper()
	var texts []string
	var offs []int64
	size := int64(len(log))
	for off := int64(0); off < size; {
		text, next, err := Page(bytes.NewReader(log), off, limit, size, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if next <= off || next > min(off+int64(limit), size) {
			t.Fatalf("page at %d of %d: next %d", off, limit, next)
		}
		if !utf8.ValidString(text) {
			t.Fatalf("page at %d is not UTF-8: %q", off, text)
		}
		texts, offs = append(texts, text), append(offs, off)
		off = next
	}
	return texts, offs
}

func TestPageCutsOnWholeCharacters(t *testing.T) {
	log := []byte("ab€cd😀e") // € is 3 bytes, 😀 4
	texts, offs := pages(t, log, 4)
	if want := []string{"ab", "€c", "d", "😀", "e"}; strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Fatalf("pages = %q, want %q", texts, want)
	}
	if fmt.Sprint(offs) != "[0 2 6 7 11]" {
		t.Fatalf("offsets = %v", offs)
	}
	if strings.Join(texts, "") != string(log) {
		t.Fatal("the pages are not the log")
	}
	// A character larger than the page: its first byte alone, as U+FFFD,
	// then its rest, invalid on its own (a run of invalid bytes reads as one
	// U+FFFD, as strings.ToValidUTF8 and the runner have it); every page
	// advances.
	texts, offs = pages(t, []byte("x😀"), 2)
	if strings.Join(texts, "|") != "x|\uFFFD|\uFFFD|\uFFFD" || fmt.Sprint(offs) != "[0 1 2 4]" {
		t.Fatalf("pages = %q at %v", texts, offs)
	}
	// A lone invalid byte is taken, as U+FFFD.
	texts, _ = pages(t, []byte("a\xffb\xfe"), 1)
	if strings.Join(texts, "|") != "a|\uFFFD|b|\uFFFD" {
		t.Fatalf("pages = %q", texts)
	}
	texts, _ = pages(t, []byte("a\xffb"), 10)
	if strings.Join(texts, "|") != "a\uFFFDb" {
		t.Fatalf("pages = %q", texts)
	}
	// A character the log's end cuts off is left for the next page, unless
	// nothing else would fit.
	cut := []byte("ab\xe2\x82")
	text, next, _ := Page(bytes.NewReader(cut), 0, 10, int64(len(cut)), nil, false)
	if text != "ab" || next != 2 {
		t.Fatalf("page = %q, %d", text, next)
	}
	text, next, _ = Page(bytes.NewReader(cut), 2, 10, int64(len(cut)), nil, false)
	if text != "\uFFFD" || next != 3 {
		t.Fatalf("page = %q, %d", text, next)
	}
}

func TestLogPageNext(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	r := run("step-11-1", `printf 'x€y'; echo "$API_TOKEN"`)
	r.Env = map[string]string{"API_TOKEN": "tok-secret-1"}
	p.send(t, r)
	until[dp.Exited](t, p, "step-11-1")
	ask := func(off int64, max int) *dp.LogPage {
		p.send(t, dp.ReadLog{Type: dp.TypeReadLog, RequestID: "q", Key: "step-11-1", Offset: off, Max: max})
		return until[dp.LogPage](t, p, "step-11-1")
	}
	var texts []string
	off := int64(0)
	for {
		page := ask(off, 3)
		if page.Size != 18 || page.Offset != off {
			t.Fatalf("page = %#v", page)
		}
		texts = append(texts, page.Text)
		if page.Next == page.Size {
			break
		}
		off = page.Next
	}
	if got := strings.Join(texts, ""); strings.Contains(got, "tok") || strings.Contains(got, "secret") || !strings.HasPrefix(got, "x€y***") {
		t.Fatalf("pages = %q", texts)
	}
	if page := ask(18, 0); page.Text != "" || page.Next != 18 {
		t.Fatalf("at the end = %#v", page)
	}
	if page := ask(0, 0); page.Text != "x€y***\n" || page.Next != 18 {
		t.Fatalf("whole = %#v", page)
	}
	p.send(t, readLog("nope", 7))
	if page := until[dp.LogPage](t, p, "nope"); !page.Missing || page.Next != 7 {
		t.Fatalf("missing = %#v", page)
	}
}

// The mark of the container's spec is in every Hello (qits-5451); left out
// when there is none, as from an older daemon.
func TestTheHelloNamesTheSpec(t *testing.T) {
	for _, spec := range []string{"mark-1", ""} {
		dr := newDoor(t)
		d := testDaemon(t, dr.url())
		d.Spec = spec
		serve(t, d)
		p, h := dr.accept(t)
		if h.Spec != spec {
			t.Fatalf("the hello names %q, not %q", h.Spec, spec)
		}
		p.close()
		if _, h = dr.accept(t); h.Spec != spec {
			t.Fatalf("the second hello names %q", h.Spec)
		}
		if b, err := dp.Encode(*h); err != nil || strings.Contains(string(b), `"spec"`) != (spec != "") {
			t.Fatal(string(b), err)
		}
	}
}

func TestScrubAndCredentials(t *testing.T) {
	env := []string{"PATH=/bin", dp.EnvToken + "=t", dp.EnvURL + "=u", dp.EnvState + "=s", dp.EnvPreparerSpec + "=m", EnvTokenFD + "=3", dp.EnvLeaseID + "=l", "X=" + dp.EnvToken}
	if got := strings.Join(Scrub(env), " "); got != "PATH=/bin "+dp.EnvLeaseID+"=l X="+dp.EnvToken {
		t.Fatalf("scrub = %q", got)
	}
	u, tok, err := Decode(Encode("wss://door/release/daemon", "tok"))
	if err != nil || u != "wss://door/release/daemon" || tok != "tok" {
		t.Fatalf("decode = %q %q %v", u, tok, err)
	}
	if _, _, err := Decode([]byte("no-newline")); err == nil {
		t.Fatal("decoded a payload with no token")
	}
}

func TestIsSecret(t *testing.T) {
	for k, want := range map[string]bool{"API_TOKEN": true, "GIT_PASSWORD": true, "NPM_AUTH": true, "AUTH_HEADER": true,
		"PRIVATE_KEY": true, "QITS_DAEMON_SIGNING_KEY": true, "TOKENIZER": false, "PATH": false, "KEY": false, "AUTHOR": false} {
		if IsSecret(k) != want {
			t.Errorf("IsSecret(%s) != %v", k, want)
		}
	}
}
