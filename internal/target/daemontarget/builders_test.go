package daemontarget_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// An image builder's step daemon (qits-5760): it binds by its token alone, survives the
// sweep though qits-system has no such lease, and what was looked at once is gone from
// the daemon and from the database, also after it connected again.
func TestAnImageBuildersDaemon(t *testing.T) {
	const builder = "00000000-0000-4000-8000-0000000000b2"
	e := setup(t)
	if _, err := e.pool.Exec(t.Context(), `insert into release_image_builder (node_id, node_name, enabled, memory_mb, changed_at, changed_by, container_id)
		values ('n', 'n', true, 6144, now(), 'x', $1)`, builder); err != nil {
		t.Fatal(err)
	}
	_, secrets, err := e.dt.BuilderEnv(t.Context(), builder)
	if err != nil {
		t.Fatal(err)
	}
	if _, again, err := e.dt.BuilderEnv(t.Context(), builder); err != nil || again["QITS_RELEASE_DAEMON_TOKEN"] != secrets["QITS_RELEASE_DAEMON_TOKEN"] {
		t.Fatalf("asked again it has another token (%v)", err)
	}
	state, shm := filepath.Join(t.TempDir(), "state"), ""
	if shm, err = os.MkdirTemp("/dev/shm", "daemontarget-test-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	serve := func() (stop func()) {
		d := stepdaemon.New(e.url, secrets["QITS_RELEASE_DAEMON_TOKEN"])
		d.State, d.WorkRoot, d.MirrorDir, d.ShmRoot = state, t.TempDir(), e.mirror, shm
		d.Environ = stepdaemon.Scrub(os.Environ())
		d.MemoryEvents = filepath.Join(t.TempDir(), "memory.events")
		d.Grace, d.BackoffBase, d.BackoffCap = time.Second, 10*time.Millisecond, 100*time.Millisecond
		d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
		if err := d.Recover(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = d.Serve(ctx) }()
		return func() { cancel(); <-done }
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("it never came: " + what)
			}
		}
	}
	stop := serve()
	until("the connection", func() bool { return e.dt.DaemonConnected(builder) })
	if err := e.dt.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.token("image-builder/"+builder).LeaseID == nil {
		t.Fatal("the sweep took the token of a builder")
	}
	for _, key := range []string{"look-1", "look-2"} {
		if _, err := e.dt.Run(t.Context(), builder, target.Exec{ID: key, Script: "echo " + key}); err != nil {
			t.Fatal(err)
		}
		until(key, func() bool {
			s, err := e.dt.State(t.Context(), builder, key)
			return err == nil && s.State == target.ExecExited
		})
	}
	e.dt.ForgetCommand(t.Context(), builder, "look-1")
	rows := func() []string {
		all, err := store.Open(e.pool).ListDaemonSteps(t.Context(), builder)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, r := range all {
			keys = append(keys, r.Key)
		}
		return keys
	}
	until("the daemon forgets it", func() bool { _, err := os.Stat(filepath.Join(state, "look-1", "forgotten")); return err == nil })
	stop()
	until("the connection ends", func() bool { return !e.dt.DaemonConnected(builder) })
	stop = serve()
	defer func() { stop() }()
	until("the connection", func() bool { return e.dt.DaemonConnected(builder) })
	if got := rows(); len(got) != 1 || got[0] != "look-2" {
		t.Fatalf("the rows are %q", got)
	}
	if err := e.dt.ForgetBuilder(t.Context(), builder); err != nil {
		t.Fatal(err)
	}
	if got := rows(); len(got) != 0 {
		t.Errorf("the rows of a builder that went are %q", got)
	}
}
