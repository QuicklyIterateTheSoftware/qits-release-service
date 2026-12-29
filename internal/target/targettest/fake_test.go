package targettest_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

func fake(t *testing.T) (*targettest.Fake, string) {
	vol := t.TempDir()
	f := &targettest.Fake{Volume: func(key string) string { return filepath.Join(vol, key) },
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, Tmp: t.TempDir()}
	t.Cleanup(f.Stop)
	return f, vol
}

// wait waits for a command to leave RUNNING.
func wait(t *testing.T, f *targettest.Fake, cid, eid string) target.ExecState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := f.State(t.Context(), cid, eid)
		if err != nil {
			t.Fatal(err)
		}
		if st.State != target.ExecRunning {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestThePreparerRunsOnTheVolumeOfEachCommand(t *testing.T) {
	f, vol := fake(t)
	ctx := t.Context()
	_ = os.MkdirAll(filepath.Join(vol, "rel-a"), 0o700)
	p, err := f.Preparer(ctx, "t-1")
	if err != nil || p.State != target.Running {
		t.Fatalf("%+v %v", p, err)
	}
	if again, _ := f.Preparer(ctx, "t-1"); again.ID != p.ID {
		t.Fatal("a second preparer")
	}
	e, err := f.Run(ctx, p.ID, target.Exec{ID: "x", Script: "echo $GREETING > /workspace/out; echo /tmp/qits-x", Env: map[string]string{"GREETING": "hi"},
		Workdir: "/workspace", WorkKey: "rel-a"})
	if err != nil || e.State != target.ExecRunning {
		t.Fatalf("%+v %v", e, err)
	}
	if again, _ := f.Run(ctx, p.ID, target.Exec{ID: "x", Script: "exit 3"}); again.ID != "x" {
		t.Fatal("the same exec id ran twice")
	}
	st := wait(t, f, p.ID, "x")
	if st.ExitCode == nil || *st.ExitCode != 0 || st.OOMKilled {
		t.Fatalf("%+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(vol, "rel-a", "out")); string(b) != "hi\n" {
		t.Fatalf("%q", b)
	}
	pg, _ := f.Log(ctx, p.ID, "x", "")
	if !strings.Contains(pg.Text, filepath.Join(f.Tmp, p.ID, "x", "qits-x")) {
		t.Fatalf("the preparer's command has no /tmp of its own: %q", pg.Text)
	}
	if pg, _ := f.Log(ctx, p.ID, "x", "more"); pg.Text != "" {
		t.Fatal("a second page")
	}
	if pg, _ := f.Log(ctx, p.ID, "nope", ""); pg.Text != "" {
		t.Fatal("a log of nothing")
	}
	if _, err := f.Log(ctx, "nope", "x", ""); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	// The preparer holds memory only while a command runs in it (qits-3950).
	if c, err := f.Resize(ctx, p.ID, 10); err != nil || c.GrantedMB != 10 {
		t.Fatalf("the preparer did not grow: %+v %v", c, err)
	}
	f.FixedPreparer = true
	if _, err := f.Resize(ctx, p.ID, 0); !errors.Is(err, target.ErrFixed) {
		t.Fatal("an older qits-system's preparer resized")
	}
	f.FixedPreparer = false
	if c, _ := f.Resize(ctx, p.ID, 0); c.GrantedMB != 0 {
		t.Fatalf("the preparer did not shrink: %+v", c)
	}
	if f.Most() != 1 || f.MostOfOne() != 1 || len(f.Ran()) != 1 || !f.Ran()[0].Preparer || f.Ran()[0].WorkKey != "rel-a" {
		t.Fatalf("%d %+v", f.Most(), f.Ran())
	}
	if len(f.Requests()) != 0 || len(f.Containers()) != 1 {
		t.Fatal("containers")
	}
}

func TestARequestContainerStartsWaitsAndResizes(t *testing.T) {
	f, _ := fake(t)
	ctx := t.Context()
	f.Queue, f.Capacity = true, 100
	c, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a"})
	if c.State != target.Queued {
		t.Fatalf("%+v", c)
	}
	if again, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a"}); again.ID != c.ID || f.Starts() != 1 {
		t.Fatal("a second container for one owner ref")
	}
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "x", Script: "true"}); err == nil {
		t.Fatal("ran in a queued container")
	}
	f.Queue, f.Hold = false, true
	d, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-b-c1", WorkKey: "rel-b"})
	if d.State != target.Starting {
		t.Fatalf("%+v", d)
	}
	f.Release()
	if c, _ = f.Get(ctx, c.ID); c.State != target.Running {
		t.Fatalf("%+v", c)
	}
	// Memory: what is free is granted, the rest waits; given back at once.
	if c, _ = f.Resize(ctx, c.ID, 80); c.GrantedMB != 80 {
		t.Fatalf("%+v", c)
	}
	if d, _ = f.Resize(ctx, d.ID, 50); d.GrantedMB != 0 || d.RequestedMB != 50 {
		t.Fatalf("%+v", d)
	}
	if c, _ = f.Resize(ctx, c.ID, 0); c.GrantedMB != 0 {
		t.Fatalf("%+v", c)
	}
	if d, _ = f.Get(ctx, d.ID); d.GrantedMB != 50 {
		t.Fatalf("not granted once free: %+v", d)
	}
	f.Take(60)
	f.Take(-60)
	if _, err := f.Resize(ctx, "nope", 1); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, "nope"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "y", Script: "true", WorkKey: "rel-b"}); err == nil {
		t.Fatal("a container saw another request's volume")
	}
	if len(f.Requests()) != 2 {
		t.Fatal("requests")
	}
}

func TestCommandsEndCancelAndAreLost(t *testing.T) {
	f, vol := fake(t)
	ctx := t.Context()
	_ = os.MkdirAll(filepath.Join(vol, "rel-a"), 0o700)
	c, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a"})
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "oom", Script: "echo qits-test: oom; exit 137"}); err != nil {
		t.Fatal(err)
	}
	if st := wait(t, f, c.ID, "oom"); !st.OOMKilled || *st.ExitCode != 137 {
		t.Fatalf("%+v", st)
	}
	_, _ = f.Run(ctx, c.ID, target.Exec{ID: "long", Script: "sleep 600"})
	if err := f.Cancel(ctx, c.ID, "long"); err != nil {
		t.Fatal(err)
	}
	if st := wait(t, f, c.ID, "long"); st.State != target.ExecCancelled {
		t.Fatalf("%+v", st)
	}
	if err := f.Cancel(ctx, "nope", "long"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.State(ctx, "nope", "x"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.State(ctx, c.ID, "x"); !errors.Is(err, target.ErrNotFound) {
		t.Fatal(err)
	}
	_, _ = f.Run(ctx, c.ID, target.Exec{ID: "lost", Script: "sleep 600"})
	f.Lose(c.ID)
	if st := wait(t, f, c.ID, "lost"); st.State != target.ExecLost {
		t.Fatalf("%+v", st)
	}
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "z", Script: "true"}); !errors.Is(err, target.ErrNotFound) {
		t.Fatal("ran in an ended container")
	}
	if err := f.End(ctx, "nope", ""); err != nil {
		t.Fatal(err)
	}
	// A new container for the same owner ref once the old one ended.
	if d, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a"}); d.ID == c.ID {
		t.Fatal("an ended container answered")
	}
	// After Stop no command runs.
	f.Stop()
	p, _ := f.Preparer(ctx, "t-1")
	if st, _ := f.Run(ctx, p.ID, target.Exec{ID: "after", Script: "true"}); st.State != target.ExecRunning {
		t.Fatalf("%+v", st)
	}
}

// A command held at a gate the test names does no work; an open gate, or
// one the test does not name, leaves it working until it ends.
func TestACommandHeldAtAGateDoesNoWork(t *testing.T) {
	f, vol := fake(t)
	ctx := t.Context()
	_ = os.MkdirAll(filepath.Join(vol, "rel-a"), 0o700)
	c, _ := f.Start(ctx, target.Spec{OwnerRef: "rel-a-c1", WorkKey: "rel-a"})
	if f.Working() {
		t.Fatal("no command runs, and one works")
	}
	gate, other := filepath.Join(t.TempDir(), "gate"), filepath.Join(t.TempDir(), "other")
	script := func(gate string) string { return "while [ ! -f " + gate + " ]; do sleep 0.01; done" }
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "held", Script: script(gate)}); err != nil {
		t.Fatal(err)
	}
	if !f.Working() || f.Working(gate) {
		t.Fatal("only the gate's name says that the command is held")
	}
	if _, err := f.Run(ctx, c.ID, target.Exec{ID: "busy", Script: script(other)}); err != nil {
		t.Fatal(err)
	}
	if !f.Working(gate) || f.Working(gate, other) {
		t.Fatal("a command beside a held one works")
	}
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wait(t, f, c.ID, "busy")
	if f.Working(gate) {
		t.Fatal("a command that ended works")
	}
	if err := f.Cancel(ctx, c.ID, "held"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); f.Working(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a cancelled command never ended")
		}
	}
}

// Images lists the image of each request container asked for.
func TestImagesAreRecorded(t *testing.T) {
	f := &targettest.Fake{Volume: func(string) string { return t.TempDir() }}
	if _, err := f.Start(t.Context(), target.Spec{OwnerRef: "c-1", WorkKey: "rel-a", Image: "img:1"}); err != nil {
		t.Fatal(err)
	}
	if got := f.Images(); len(got) != 1 || got[0] != "img:1" {
		t.Fatalf("%v", got)
	}
}

// qits-5528: `timeout` puts what it runs in a process group of its own. It ends with its container all
// the same, and before End or Stop returns.
func TestNothingOutlivesTheContainerItRanIn(t *testing.T) {
	const script = `timeout 60 bash -c 'touch started; while [ ! -e go ]; do sleep 0.01; done; mkdir -p "$0"' "$PWD/late" | cat > /dev/null`
	for name, end := range map[string]func(f *targettest.Fake, id string){
		"its container ends": func(f *targettest.Fake, id string) { _ = f.End(t.Context(), id, "test") },
		"the target stops":   func(f *targettest.Fake, _ string) { f.Stop() },
		"it is cancelled, then the target stops": func(f *targettest.Fake, id string) {
			_ = f.Cancel(t.Context(), id, "x")
			f.Stop()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, vol := fake(t)
			dir := filepath.Join(vol, "rel-a")
			_ = os.MkdirAll(dir, 0o700)
			c, err := f.Start(t.Context(), target.Spec{OwnerRef: "o", WorkKey: "rel-a"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Run(t.Context(), c.ID, target.Exec{ID: "x", Script: script, Workdir: "/workspace"}); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("it never started")
				}
			}
			end(f, c.ID)
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(dir, "late")); err == nil {
				t.Fatal("it went on")
			}
		})
	}
}

// A forgotten command is never run again under its key, as the step daemon has it: the fake that
// ran it again hid a release that hung (qits-5342).
func TestAForgottenCommandNeverRunsAgain(t *testing.T) {
	dir := t.TempDir()
	f := &targettest.Fake{Volume: func(string) string { return dir }, Env: os.Environ(), Tmp: t.TempDir()}
	t.Cleanup(f.Stop)
	p, err := f.Preparer(t.Context(), "target-1")
	if err != nil {
		t.Fatal(err)
	}
	run := func() target.ExecState {
		t.Helper()
		st, err := f.Run(t.Context(), p.ID, target.Exec{ID: "x", WorkKey: "w", Script: "echo ran >> " + dir + "/ran"})
		for err == nil && st.State == target.ExecRunning {
			time.Sleep(10 * time.Millisecond)
			st, err = f.State(t.Context(), p.ID, "x")
		}
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	run()
	f.ForgetCommand(t.Context(), p.ID, "x")
	if _, err := f.State(t.Context(), p.ID, "x"); !errors.Is(err, target.ErrNotFound) {
		t.Errorf("its state: %v", err)
	}
	if st := run(); st.State != target.ExecExited || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Errorf("again: %+v", st)
	}
	if _, err := f.Log(t.Context(), p.ID, "x", ""); !errors.Is(err, target.ErrNotFound) {
		t.Errorf("its log: %v", err)
	}
	if b, _ := os.ReadFile(dir + "/ran"); string(b) != "ran\n" {
		t.Errorf("it ran %q", b)
	}
}
