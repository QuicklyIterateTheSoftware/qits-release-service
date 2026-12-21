package checkout_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// cliReleases is the registry's newest qits CLI.
type cliReleases struct {
	mu      sync.Mutex
	version string
	err     error
	asked   int
}

func (c *cliReleases) Latest(_ context.Context, pkg string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if pkg != "qits-platform-access-cli" {
		return "", errors.New("another package: " + pkg)
	}
	return c.version, c.err
}

func (c *cliReleases) set(version string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.version, c.err = version, err
}

// cliStep is the newest lease of the step that fetches the qits CLI.
func (f *fixture) cliLeases() []system.StepLease {
	var out []system.StepLease
	for _, l := range f.sys.leaseList() {
		if strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: dependencies/"+dsl.CliStepName) {
			out = append(out, l)
		}
	}
	return out
}

// exitQueued lets every lease that waits exit 0, and one that ends end.
func (f *fixture) exitQueued() {
	f.sys.mu.Lock()
	ids := []string{}
	for id, l := range f.sys.leases {
		switch l.State {
		case system.Queued:
			ids = append(ids, id)
		case system.Ending:
			l.State = system.Ended
		}
	}
	f.sys.mu.Unlock()
	zero := 0
	for _, id := range ids {
		f.sys.set(id, system.Exited, &zero, false)
	}
}

// With no version pinned, a fold's plan reads the newest qits CLI from the
// registry once and records it: every step of that plan, a rerun too, gets
// that version. A registry that does not answer leaves the plan waiting.
func TestAPlanUsesTheNewestCLIItRead(t *testing.T) {
	f := newFixture(t)
	rel := &cliReleases{version: "2026.1201.1"}
	f.s.CLIReleases = rel
	f.s.Platform.CLIPackage = "qits-platform-access-cli"
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsYML,
		"  - name: build\n", "  - name: build\n    qits-cli: true\n", 1))
	r, _ := f.folded()
	f.until("the CLI step asks for its lease", func() bool {
		f.exitQueued()
		return len(f.cliLeases()) == 1
	})
	l := f.cliLeases()[0]
	if l.Env["QITS_ARTIFACTS_CLI_PACKAGE"] != "qits-platform-access-cli" || l.Env["QITS_ARTIFACTS_CLI_VERSION"] != "2026.1201.1" {
		t.Fatalf("%v %v", l.Env["QITS_ARTIFACTS_CLI_PACKAGE"], l.Env["QITS_ARTIFACTS_CLI_VERSION"])
	}
	// A newer release does not move the plan: its lost step runs again
	// with the CLI it had.
	rel.set("2026.1202.1", nil)
	f.sys.mu.Lock()
	for _, lease := range f.sys.leases {
		if lease.OwnerRef == l.OwnerRef {
			lease.State = system.Ended
		}
	}
	f.sys.mu.Unlock()
	f.until("the CLI step runs again", func() bool { return len(f.cliLeases()) == 2 })
	if v := f.cliLeases()[1].Env["QITS_ARTIFACTS_CLI_VERSION"]; v != "2026.1201.1" {
		t.Fatalf("the rerun got %s", v)
	}
	if rel.asked != 1 {
		t.Fatalf("the registry was read %d times for one plan", rel.asked)
	}

	// Nor does a later move of the fold (qits-4251): held anew, it fetches
	// the CLI its one pipeline recorded, in jobs of that pipeline.
	if err := checkout.MoveAnew(f.s, f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	f.until("the CLI step runs on the new volume", func() bool {
		f.exitQueued()
		return len(f.cliLeases()) == 3
	})
	if v := f.cliLeases()[2].Env["QITS_ARTIFACTS_CLI_VERSION"]; v != "2026.1201.1" || rel.asked != 1 {
		t.Fatalf("the later move got %s, the registry was read %d times", v, rel.asked)
	}
	pipes := f.pipelines(r.ID)
	if len(pipes) != 1 || pipes[0].CliVersion == nil || *pipes[0].CliVersion != "2026.1201.1" || pipes[0].Jobs[len(pipes[0].Jobs)-1].Generation != 2 {
		t.Fatalf("pipelines: %+v", pipes)
	}

	// The next fold's plan reads it again; one the registry does not
	// answer waits.
	rel.set("", errors.New("registry down"))
	f.fold(f.request(r.ID), requests.Folded, nil)
	f.until("the plan waits for the registry", func() bool {
		for _, w := range f.view(r.ID).Worktrees {
			if w.Kind == checkout.KindFold && strings.Contains(detail(w.Detail), "once the registry names the newest qits CLI") {
				return true
			}
		}
		return false
	})
	rel.set("2026.1203.1", nil)
	f.until("the new plan's CLI step asks for its lease", func() bool {
		f.exitQueued()
		ls := f.cliLeases()
		return ls[len(ls)-1].Env["QITS_ARTIFACTS_CLI_VERSION"] == "2026.1203.1"
	})
}

// A pinned version wins, and the registry is not read.
func TestAPinnedCLIVersionWins(t *testing.T) {
	f := newFixture(t)
	rel := &cliReleases{version: "2026.1201.1"}
	f.s.CLIReleases = rel
	f.s.Platform.CLIPackage, f.s.Platform.CLIVersion = "qits-platform-access-cli", "2026.1100.1"
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsYML,
		"  - name: build\n", "  - name: build\n    qits-cli: true\n", 1))
	f.folded()
	f.until("the CLI step asks for its lease", func() bool {
		f.exitQueued()
		return len(f.cliLeases()) == 1
	})
	if v := f.cliLeases()[0].Env["QITS_ARTIFACTS_CLI_VERSION"]; v != "2026.1100.1" || rel.asked != 0 {
		t.Fatalf("%s, read %d times", v, rel.asked)
	}
}
