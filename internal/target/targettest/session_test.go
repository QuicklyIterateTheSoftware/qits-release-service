package targettest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/target"
)

// under starts, as a command of a fake, a process that `timeout` puts in a group of its own. It answers
// the command's container, its session and the process. The `true` keeps bash from an exec of `timeout`.
func under(t *testing.T) (f *Fake, id string, sid, pid int) {
	t.Helper()
	dir := t.TempDir()
	f = &Fake{Volume: func(string) string { return dir }, Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, Tmp: t.TempDir()}
	t.Cleanup(f.Stop)
	c, err := f.Start(t.Context(), target.Spec{OwnerRef: "o", WorkKey: "rel-a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Run(t.Context(), c.ID, target.Exec{ID: "x", Workdir: "/workspace",
		Script: `echo $$ > sid; timeout 60 bash -c 'echo $$ > pid; while :; do sleep 0.05; done'; true`}); err != nil {
		t.Fatal(err)
	}
	read := func(name string) int {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			if n, err := strconv.Atoi(strings.TrimSuffix(string(b), "\n")); err == nil && strings.HasSuffix(string(b), "\n") {
				return n
			}
		}
		t.Fatalf("no %s", name)
		return 0
	}
	return f, c.ID, read("sid"), read("pid")
}

// qits-5576: what a cancelled or a forgotten command started has ended when Cancel or Forget returns.
func TestCancelAndForgetLeaveNoProcess(t *testing.T) {
	for name, end := range map[string]func(f *Fake, id string){
		"cancel": func(f *Fake, id string) {
			_ = f.Cancel(t.Context(), id, "x")
			if st, err := f.State(t.Context(), id, "x"); err != nil || st.State != target.ExecCancelled {
				t.Errorf("%+v %v", st, err)
			}
		},
		"forget": func(f *Fake, id string) { f.LoseCommand(id, "x") },
	} {
		t.Run(name, func(t *testing.T) {
			f, id, sid, _ := under(t)
			if len(members(map[int]bool{sid: true})) < 3 {
				t.Fatal("the command is not seen")
			}
			end(f, id)
			if left := members(map[int]bool{sid: true}); len(left) > 0 {
				t.Fatalf("it runs on: %v", left)
			}
		})
	}
}

// A process that does not end is named, and nobody waits for it without a word.
func TestKillSessionsPanicsWithWhatIsLeft(t *testing.T) {
	_, _, sid, pid := under(t)
	limit := killLimit
	defer func() { kill, killLimit = syscall.Kill, limit }()
	kill, killLimit = func(int, syscall.Signal) error { return nil }, 50*time.Millisecond
	defer func() {
		said := fmt.Sprint(recover())
		if !strings.Contains(said, fmt.Sprintf("{%d bash ", pid)) {
			t.Fatalf("panic = %s", said)
		}
	}()
	killSessions(map[int]bool{sid: true})
}
