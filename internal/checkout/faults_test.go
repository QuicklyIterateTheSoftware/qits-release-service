package checkout_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// stages bring a fixture to a point where each phase of a pass has work.
var stages = map[string]func(f *fixture) string{
	"a new request": func(f *fixture) string { return f.open(requests.Pending).ID },
	"a new fold": func(f *fixture) string {
		f.repo.Commit("ticket/qits-1", "a.go", "1\n")
		r := f.open(requests.Pending, "ticket/qits-1")
		f.fold(r, requests.Folded, nil)
		f.sys.holdErr = nil
		return r.ID
	},
	"a running step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		return r.ID
	},
	"an exited step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		f.sys.set(*s.LeaseID, system.Exited, code(0), false)
		return r.ID
	},
	"a failed step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		f.sys.set(*s.LeaseID, system.Exited, code(1), false)
		return r.ID
	},
	"a lost step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		f.sys.set(*s.LeaseID, system.Ended, nil, false)
		return r.ID
	},
	"a moved fold": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		f.fold(f.request(r.ID), requests.Folded, nil)
		return r.ID
	},
	"a dependency step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		for _, n := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), n, 0, false)
		}
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
		f.through(r.ID, buildChecks...)
		f.built(r.ID)
		f.fold(f.request(r.ID), requests.Folded, map[string]string{"x": "1"})
		f.pass()
		for _, n := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), n, 0, false)
		}
		return r.ID
	},
	"an ending step": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		f.setState(r.ID, requests.Withdrawn, nil)
		f.pass()
		return r.ID
	},
	"an ended request": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		f.setState(r.ID, requests.Withdrawn, nil)
		return r.ID
	},
	"a build step": func(f *fixture) string {
		r, _ := f.building()
		return r.ID
	},
	"a built fold": func(f *fixture) string {
		r, _ := f.building()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
		return r.ID
	},
	"a spent token": func(f *fixture) string {
		r, _ := f.folded()
		f.pass()
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
		f.creds.deleteBad = true
		f.pass()
		f.creds.deleteBad = false
		return r.ID
	},
}

// A database that refuses a table, or writes to it, mid-pass makes the pass
// answer the error; nothing is half done that the next pass cannot finish.
func TestADatabaseThatFailsMidPass(t *testing.T) {
	parallel(t)
	tables := []string{"release_request", "release_volume", "release_worktree", "release_step_run", "release_build_verdict"}
	for name, stage := range stages {
		for _, table := range tables {
			for _, mode := range []string{"access exclusive", "exclusive"} {
				t.Run(fmt.Sprintf("%s/%s/%s", name, table, mode), func(t *testing.T) {
					f := newFixture(t)
					c := f.clock()
					id := stage(f)
					c.add(time.Hour)
					tx, err := f.s.DB.Begin(f.ctx)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec(f.ctx, "lock table "+table+" in "+mode+" mode"); err != nil {
						t.Fatal(err)
					}
					// Each call waits for the lock until its context ends.
					for _, call := range []func(context.Context){
						func(ctx context.Context) { _ = f.s.Pass(ctx) },
						func(ctx context.Context) {
							_, _ = f.s.RunAutomation(ctx, id, "bump", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
						},
						func(ctx context.Context) { _, _ = f.s.Read(ctx, id) },
						func(ctx context.Context) { _, _ = f.s.Steps(ctx, id) },
						func(ctx context.Context) { _, _ = f.s.Watch(ctx, id) },
						func(ctx context.Context) { _, _ = f.s.StepLog(ctx, id, 1, "") },
						func(ctx context.Context) { _ = f.s.Rerun(ctx, id) },
					} {
						ctx, cancel := context.WithTimeout(f.ctx, 150*time.Millisecond)
						call(ctx)
						cancel()
					}
					if err := tx.Rollback(context.Background()); err != nil {
						t.Fatal(err)
					}
					// The next passes finish what this one left.
					for range 3 {
						f.pass()
					}
				})
			}
		}
	}
}
