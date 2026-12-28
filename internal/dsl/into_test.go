package dsl

import (
	"bytes"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shells are the shells a rendered step runs in: bash where the image has
// it, sh (dash) otherwise.
var shells = []string{"bash", "dash"}

// inShell runs text in shell with only env and PATH.
func inShell(t *testing.T, shell, text string, env ...string) (string, int) {
	t.Helper()
	if _, err := exec.LookPath(shell); err != nil {
		t.Fatal(shell+" is needed: ", err)
	}
	cmd := exec.Command(shell, "-c", text)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return out.String(), ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), 0
}

// physicalTemp is a temporary directory by its physical path.
func physicalTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// entries are the names under dir, however deep.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	mustDo(t, filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if p != dir {
			out = append(out, p)
		}
		return err
	}))
	return out
}

// otherRequest is another request's directory beside root in the
// preparer's work volume, with one file in it.
func otherRequest(t *testing.T, work string) string {
	t.Helper()
	write(t, work+"/rel-other/fold/theirs", "theirs\n", 0o644)
	return work + "/rel-other"
}

// renderedIn runs a rendered step in shell on the volume root.
func renderedIn(t *testing.T, shell string, s PlanStep, root, worktree string) (string, int) {
	t.Helper()
	tmp := physicalTemp(t)
	text := strings.ReplaceAll(Render(s), "/tmp/", tmp+"/")
	return inShell(t, shell, text, "QITS_DOMAIN=example.org", RootEnv+"="+root, "QITS_WORKTREE="+root+"/"+worktree,
		"QITS_CI_REPOSITORY_URL=https://githost.example.org/git/p/r.git", "QITS_TOKEN=tok")
}

// preparerSteps are steps that run in the target's preparer after the
// repository's code ran: they are the ones a planted link would mislead.
func preparerSteps(script string) map[string]PlanStep {
	return map[string]PlanStep{
		"publish artifacts":       {Phase: Publish, Name: PublishArtifactsStep, Owner: OwnerPlatform, Script: script},
		"an automation's publish": {Phase: Automation, Name: "publish openapi", Owner: OwnerPlatform, Script: script},
		"the deployed pacts":      {Phase: Dependencies, Name: DeployedPactsStep, Owner: OwnerPlatform, Script: script},
	}
}

// qits-4252: the prologue makes the shared stores and the state, and goes
// into the worktree, through no link. A build that swaps one of those
// directories for a link to another request's directory, which the preparer
// shows, gets nothing made there: the step stops before its script.
func TestThePrologueMakesNothingThroughALink(t *testing.T) {
	t.Parallel()
	links := map[string]string{ // the planted link, and where it leads
		"cache": "", "cache/m2": "", "cache/m2/repository": "", "cache/npm": "/fold", "cache/pnpm": "", "cache/go": "", "cache/go/mod": "",
		"cache/go/build": "/fold", "cache/xdg": "", "cache/gradle": "", "state": "", "auto": "", "auto/openapi-1": "/fold",
		"rel": "", "rel/1.0": "/fold",
	}
	for _, shell := range shells {
		for name, s := range preparerSteps("echo SCRIPT-STARTED\n") {
			for link, to := range links {
				worktree := "auto/openapi-1"
				if strings.HasPrefix(link, "rel") {
					worktree = "rel/1.0"
				}
				t.Run(shell+"/"+name+"/"+link, func(t *testing.T) {
					t.Parallel()
					work := physicalTemp(t)
					root, other := work+"/rel-mine", otherRequest(t, work)
					mustDo(t, os.MkdirAll(filepath.Dir(root+"/"+link), 0o755))
					mustDo(t, os.Symlink(other+to, root+"/"+link))
					before := entries(t, other)
					out, code := renderedIn(t, shell, s, root, worktree)
					if code != 2 || !strings.Contains(out, root+"/"+link+" is a link") || strings.Contains(out, "SCRIPT-STARTED") {
						t.Errorf("(%d):\n%s", code, out)
					}
					// The link outlives a rerun: the step says what helps.
					if !strings.Contains(out, "(qits release-request relocate --request <id>), then rerun the step") {
						t.Errorf("no remedy is named:\n%s", out)
					}
					if after := entries(t, other); len(after) != len(before) {
						t.Errorf("made in another request's directory: %v", after)
					}
				})
			}
		}
	}
}

// A volume without links is as before: every store and the worktree is made,
// twice over, and the script runs in the worktree. A release's own name for
// its fold's directory, rel/<version> -> ../fold, is the one link a step
// goes through, and it leads to the request's own fold whatever else the
// volume holds. A dangling link and a file in a directory's place stop it.
func TestThePrologueStillMakesTheStores(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		for name, s := range preparerSteps("env pwd -P\n") {
			t.Run(shell+"/"+name, func(t *testing.T) {
				root := physicalTemp(t)
				for range 2 {
					if out, code := renderedIn(t, shell, s, root, "auto/openapi-1"); code != 0 || !strings.Contains(out, root+"/auto/openapi-1\n") {
						t.Fatalf("(%d):\n%s", code, out)
					}
				}
				for _, dir := range []string{"cache/m2/repository", "cache/npm", "cache/pnpm", "cache/go/mod", "cache/go/build", "cache/xdg", "cache/gradle", "state"} {
					if info, err := os.Lstat(root + "/" + dir); err != nil || !info.IsDir() {
						t.Errorf("%s: %v %v", dir, info, err)
					}
				}
				mustDo(t, os.Mkdir(root+"/rel", 0o755))
				mustDo(t, os.Symlink("../fold", root+"/rel/1.0"))
				if out, code := renderedIn(t, shell, s, root, "rel/1.0"); code != 0 || !strings.Contains(out, root+"/fold\n") {
					t.Errorf("a release's name for its fold (%d):\n%s", code, out)
				}
				mustDo(t, os.Symlink("nowhere", root+"/auto/gone"))
				if out, code := renderedIn(t, shell, s, root, "auto/gone"); code != 2 || !strings.Contains(out, "is a link") {
					t.Errorf("a dangling link (%d):\n%s", code, out)
				}
				write(t, root+"/auto/file", "x", 0o644)
				if out, code := renderedIn(t, shell, s, root, "auto/file"); code == 0 || strings.Contains(out, root+"/auto/file\n") {
					t.Errorf("a file (%d):\n%s", code, out)
				}
			})
		}
	}
}

// The checkout and a release's move deal with a link in place of their
// worktree themselves: the checkout replaces it, the move refuses it. The
// prologue makes nothing through it for them either.
func TestTheCheckoutStartsBesideALinkedWorktree(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		for _, name := range []string{CheckoutStepName, ReleaseMoveStepName} {
			work := physicalTemp(t)
			root, other := work+"/rel-mine", otherRequest(t, work)
			mustDo(t, os.Mkdir(root, 0o755))
			mustDo(t, os.Symlink(other+"/fold", root+"/fold"))
			out, code := renderedIn(t, shell, PlanStep{Phase: Checkout, Name: name, Owner: OwnerPlatform, Script: "env pwd -P\n"}, root, "fold")
			if code != 0 || out != root+"\n" {
				t.Errorf("%s, %s (%d):\n%s", shell, name, code, out)
			}
			// Any other checkout step does not run in it.
			out, code = renderedIn(t, shell, PlanStep{Phase: Checkout, Name: "check migration versions", Owner: OwnerPlatform, Script: "echo SCRIPT-STARTED\n"}, root, "fold")
			if code != 2 || strings.Contains(out, "SCRIPT-STARTED") {
				t.Errorf("%s (%d):\n%s", shell, code, out)
			}
		}
	}
}

// The directories are swapped for links while the step makes them: whatever
// moment the swap hits, nothing is made in the other request's directory,
// as each directory is made from inside its parent and never by a path.
//
// Some tries must get through and some must be refused, else nothing was
// raced. On a busy node a try can take longer than the directory stays in
// place, and none gets through (qits-5236: 321 swaps, 0 made, 100 refused).
// So after its 3 seconds the test goes on until both were seen, for a minute
// at most, and leaves the directory in place longer while none gets through.
func TestQitsIntoIsNotMisledByASwap(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			t.Parallel()
			work := physicalTemp(t)
			root, other := work+"/rel-mine", work+"/rel-other"
			mustDo(t, os.MkdirAll(root+"/cache", 0o755))
			mustDo(t, os.Mkdir(other, 0o755))
			stop, stopped := make(chan struct{}), make(chan int)
			var inPlace atomic.Int64 // at most, in microseconds
			inPlace.Store(12000)
			go func() {
				swaps := 0
				for {
					select {
					case <-stop:
						stopped <- swaps
						return
					default:
					}
					// The directory and a link to the other request take
					// turns at the name.
					if os.Rename(root+"/cache", root+"/aside") == nil && os.Symlink(other, root+"/cache") == nil {
						swaps++
					}
					time.Sleep(time.Duration(rand.IntN(2000)) * time.Microsecond)
					_ = os.Remove(root + "/cache")
					_ = os.RemoveAll(root + "/aside/go")
					_ = os.Rename(root+"/aside", root+"/cache")
					time.Sleep(time.Duration(rand.Int64N(inPlace.Load())) * time.Microsecond)
				}
			}()
			made, refused := 0, 0
			start := time.Now()
			for time.Since(start) < 3*time.Second || ((made == 0 || refused == 0) && time.Since(start) < time.Minute) {
				out, _ := inShell(t, shell, platformScript("into.sh")+
					`for n in 1 2 3 4 5 6 7 8 9 10; do (qits_into "$ROOT" cache/go/build store) 2>/dev/null; if (qits_into "$ROOT" cache/go/mod make && : > mark) 2>/dev/null; then echo made; else echo refused; fi; done`, "ROOT="+root)
				made += strings.Count(out, "made")
				refused += strings.Count(out, "refused")
				if made == 0 {
					inPlace.Store(min(2*inPlace.Load(), 1_000_000))
				}
			}
			close(stop)
			swaps := <-stopped
			if swaps == 0 || made == 0 || refused == 0 {
				t.Fatalf("the race did not happen: %d swaps, %d made, %d refused", swaps, made, refused)
			}
			if got := entries(t, other); len(got) != 0 {
				t.Fatalf("made in another request's directory after %d swaps: %v", swaps, got)
			}
		})
	}
}

// qits_into never leaves its base, and says why it cannot go on.
func TestQitsInto(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		root := physicalTemp(t)
		mustDo(t, os.Mkdir(root+"/-dir with space", 0o755))
		for _, c := range []struct {
			rel, mk string
			code    int
			says    string
		}{
			{"-dir with space", "", 0, root + "/-dir with space\n"},
			{"a//b/./c/", "make", 0, root + "/a/b/c\n"},
			{"", "make", 0, root + "\n"},
			{"gone/b", "", 1, ""},
			{"a/../../x", "make", 2, "leaves"},
		} {
			out, code := inShell(t, shell, platformScript("into.sh")+`qits_into "$ROOT" "$REL" "$MK" && env pwd -P`, "ROOT="+root, "REL="+c.rel, "MK="+c.mk)
			if code != c.code || !strings.Contains(out, c.says) {
				t.Errorf("%s %q (%d, want %d):\n%s", shell, c.rel, code, c.code, out)
			}
		}
	}
}
