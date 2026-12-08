package testdb

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.Run(m))
}

// Each pool is a schema of its own with the migrations applied.
func TestDatabase(t *testing.T) {
	a, b := Database(t), Database(t)
	ctx := context.Background()
	var sa, sb string
	if err := a.QueryRow(ctx, "select current_schema()").Scan(&sa); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRow(ctx, "select current_schema()").Scan(&sb); err != nil {
		t.Fatal(err)
	}
	if sa == sb || !strings.HasPrefix(sa, "t_") {
		t.Fatal(sa, sb)
	}
	var n int
	if err := a.QueryRow(ctx, "select count(*) from release_request").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

// fatal is a test that records its failure instead of failing this one.
type fatal struct {
	testing.TB
	msg      string
	cleanups []func()
}

func (f *fatal) Helper()           {}
func (f *fatal) Fatal(args ...any) { f.msg = fmt.Sprint(args...); runtime.Goexit() }
func (f *fatal) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

// A database it cannot reach fails the test; it never skips.
func TestADatabaseItCannotReach(t *testing.T) {
	defer func(d func(testing.TB) string) { dsn = d }(dsn)
	for url, want := range map[string]string{
		"::not a url": "cannot parse",
		"postgres://x:y@127.0.0.1:1/none?sslmode=disable": "connect",
	} {
		dsn = func(testing.TB) string { return url }
		f := &fatal{TB: t}
		done := make(chan struct{})
		go func() {
			defer close(done)
			Database(f)
		}()
		<-done
		for _, c := range f.cleanups {
			c()
		}
		if !strings.Contains(f.msg, want) {
			t.Fatalf("%s: %q", url, f.msg)
		}
	}
}

// A migration that fails fails the test.
func TestAMigrationThatFails(t *testing.T) {
	defer func(m fs.FS) { schemaFS = m }(schemaFS)
	schemaFS = fstest.MapFS{"V1__broken.sql": {Data: []byte("create tabel x;")}}
	f := &fatal{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Database(f)
	}()
	<-done
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	if f.msg == "" {
		t.Fatal("a broken migration passed")
	}
}
