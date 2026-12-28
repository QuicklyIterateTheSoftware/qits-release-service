package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// commandLogs is a System whose logs are paged by byte offset, as the
// pipeline's commands are, pageBytes at a time.
type commandLogs struct {
	system.System
	logs      map[string]string
	errs      map[string]error
	pageBytes int
	reads     int
}

func (c *commandLogs) Seekable(string) bool { return true }

func (c *commandLogs) LogPage(_ context.Context, id, after string) (system.LogPage, error) {
	c.reads++
	if err := c.errs[id]; err != nil {
		return system.LogPage{}, err
	}
	log, ok := c.logs[id]
	if !ok {
		return system.LogPage{}, system.ErrNoLog
	}
	from := 0
	if after != "" {
		var err error
		if from, err = strconv.Atoi(after); err != nil {
			return system.LogPage{}, target.ErrBadCursor
		}
	}
	rest := log[min(from, len(log)):]
	if c.pageBytes == 0 || len(rest) <= c.pageBytes {
		return system.LogPage{Text: rest}, nil
	}
	cut := c.pageBytes
	if nl := strings.LastIndexByte(rest[:cut], '\n'); nl >= 0 {
		cut = nl + 1
	}
	return system.LogPage{Text: rest[:cut], Truncated: true, Next: strconv.Itoa(from + cut)}, nil
}

const (
	buildA = "imgr-00000000000000aa-6000"
	pushA  = "imgp-00000000000000aa-deadbeef"
	buildB = "imgr-00000000000000bb-6000"
	pushB  = "imgp-00000000000000bb-deadbeef"
)

// imageLogFixture is a release whose publish artifacts step waits for its
// images; the test writes the image builds and their logs.
type imageLogFixture struct {
	*fixture
	r    store.ReleaseRequest
	step int64
	gen  int64
	c    *commandLogs
}

func newImageLogs(t *testing.T) *imageLogFixture {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	if _, err := f.s.DB.Exec(f.ctx, `delete from release_image_build`); err != nil {
		t.Fatal(err)
	}
	st := f.publishStep(r)
	c := &commandLogs{System: f.s.System, logs: map[string]string{}, errs: map[string]error{}}
	f.s.System = c
	return &imageLogFixture{fixture: f, r: r, step: st.ID, gen: st.Generation, c: c}
}

// builds records command as what the image's build runs now.
func (f *imageLogFixture) builds(name, command string) {
	f.t.Helper()
	if err := f.q.UpsertImageBuildLease(f.ctx, store.UpsertImageBuildLeaseParams{OwnerRef: "img-" + command[5:21],
		RequestID: f.r.ID, Version: relVersion, Generation: f.gen, Name: name, LeaseID: &command}); err != nil {
		f.t.Fatal(err)
	}
}

// built records that the image's build ended.
func (f *imageLogFixture) built(command, state string) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(f.ctx, `update release_image_build set state = $2 where lease_id = $1`, command, state); err != nil {
		f.t.Fatal(err)
	}
}

func (f *imageLogFixture) setStep(state string, lease *string) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(f.ctx, `update release_step_run set state = $2, lease_id = $3 where id = $1`, f.step, state, lease); err != nil {
		f.t.Fatal(err)
	}
}

// read reads one page and wants text, whether more is there and the next.
func (f *imageLogFixture) read(after, text string, more bool, next string) string {
	f.t.Helper()
	p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, after)
	if err != nil || p.Text != text || p.Truncated != more || p.Next != next || p.Source.String() != "LEASE" || p.StepRunID != f.step {
		f.t.Fatalf("after %q: %+v %v\nwant %q, more %t, next %q", after, p, err, text, more, next)
	}
	return p.Next
}

func buildLine(name, command string) string {
	return "--- build of the image " + name + " " + relVersion + ", command " + command + " ---\n"
}

func pushLine(name, command string) string {
	return "--- push of the image " + name + " " + relVersion + ", command " + command + " ---\n"
}

const ownLine = "\n--- publish/publish artifacts: the step's own output ---\n"

// qits-5234: a reader that follows the waiting publish step reads every
// build's command from its first to its last line, once, and then the step.
func TestTheWaitingPublishStepShowsItsImageBuilds(t *testing.T) {
	f := newImageLogs(t)
	// Before the first build: nothing yet, as before.
	if _, err := f.s.StepLog(f.ctx, f.r.ID, f.step, ""); !errors.Is(err, checkout.ErrNoLogYet) {
		t.Fatal(err)
	}
	f.builds("qits/a", buildA)
	at := f.read("", buildLine("qits/a", buildA)+"qits-release: no output yet.\n", false, "image:"+buildA+":")
	secret := "qits_tok_" + strings.Repeat("x", 12)
	first := "#1 one\nBearer " + secret + "\n"
	f.c.logs[buildA] = first
	// The offset counts what the command wrote, not what is shown.
	at = f.read(at, "#1 one\nBearer <redacted>\n", false, fmt.Sprintf("image:%s:%d", buildA, len(first)))
	at = f.read(at, "", false, at)
	// It ends and its push starts, with a line of it not read yet.
	f.c.logs[buildA] += "#2 two\n"
	f.c.logs[pushA] = "pushing\n"
	f.builds("qits/a", pushA)
	at = f.read(at, "#2 two\n", true, fmt.Sprintf("image:%s:%d", buildA, len(first)+7))
	at = f.read(at, "\n"+pushLine("qits/a", pushA)+"pushing\n", false, "image:"+pushA+":8")
	// Between two builds: empty, and the same place.
	f.built(pushA, "BUILT")
	at = f.read(at, "", false, at)
	f.c.logs[pushA] += "pushed\n"
	at = f.read(at, "pushed\n", false, "image:"+pushA+":15")
	// The second image, longer than a page.
	f.c.pageBytes = 10
	f.c.logs[buildB] = "b1 ......\nb2 ......\nb3\n"
	f.builds("qits/b", buildB)
	at = f.read(at, "\n"+buildLine("qits/b", buildB)+"b1 ......\n", true, "image:"+buildB+":10")
	at = f.read(at, "b2 ......\n", true, "image:"+buildB+":20")
	at = f.read(at, "b3\n", false, "image:"+buildB+":23")
	// The restart keeps nothing in memory that is needed.
	f.c.pageBytes = 0
	f.c.logs[buildB] += "b4\n"
	f.built(buildB, "BUILT")
	// The step has its own lease: the build's end first, then its own log.
	own := "step-own"
	f.setStep("RUNNING", &own)
	f.c.logs[own] = "published\n"
	at = f.read(at, "b4\n", true, "image:"+buildB+":26")
	at = f.read(at, ownLine+"published\n", false, "10")
	f.c.logs[own] += "done\n"
	f.read(at, "done\n", false, "15")
	f.read("", "published\ndone\n", false, "15")
	// The build's container is gone.
	delete(f.c.logs, buildB)
	f.read("image:"+buildB+":3", ownLine+"published\ndone\n", false, "15")
}

// Reading writes nothing.
func TestReadingAnImageBuildsLogChangesNothing(t *testing.T) {
	f := newImageLogs(t)
	f.builds("qits/a", buildA)
	f.c.logs[buildA] = "#1\n"
	state := func() string {
		t.Helper()
		var out string
		if err := f.s.DB.QueryRow(f.ctx, `select (select string_agg(b::text, '|' order by owner_ref) from release_image_build b) ||
			(select string_agg(s::text, '|' order by id) from release_step_run s) || (select string_agg(r::text, '|' order by id) from release_request r) ||
			(select string_agg(w::text, '|' order by id) from release_worktree w)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := state()
	for _, after := range []string{"", "image:" + buildA + ":0", "image:" + pushA + ":0"} {
		if _, err := f.s.StepLog(f.ctx, f.r.ID, f.step, after); err != nil {
			t.Fatal(err)
		}
	}
	if after := state(); after != before {
		t.Fatalf("%s\n%s", before, after)
	}
}

// The command in a cursor is read only when it is the request's own.
func TestACursorOfAnotherRequestsImageBuildIsRefused(t *testing.T) {
	f := newImageLogs(t)
	f.builds("qits/a", buildA)
	f.c.logs[buildA] = "mine\n"
	other := f.open(requests.Pending)
	foreign, lease := buildB, "01a2aa39-ff47-7207-a484-9f04ff75af55"
	for owner, command := range map[string]string{"img-00000000000000bb": foreign, "img-00000000000000cc": lease} {
		if err := f.q.UpsertImageBuildLease(f.ctx, store.UpsertImageBuildLeaseParams{OwnerRef: owner,
			RequestID: other.ID, Version: relVersion, Generation: 1, Name: "qits/other", LeaseID: &command}); err != nil {
			t.Fatal(err)
		}
		f.c.logs[command] = "SECRET OF ANOTHER\n"
	}
	own := "step-own"
	f.c.logs[own] = "published\n"
	for _, state := range []string{"QUEUED", "RUNNING", "SKIPPED"} {
		f.setStep(state, map[string]*string{"RUNNING": &own}[state])
		for _, command := range []string{foreign, pushB, lease} {
			f.c.logs[pushB] = "SECRET OF ANOTHER\n"
			for _, offset := range []string{"", "0", "3"} {
				if p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, "image:"+command+":"+offset); !errors.Is(err, checkout.ErrBadCursor) {
					t.Fatalf("%s, %s:%s: %+v %v", state, command, offset, p, err)
				}
			}
		}
	}
	// One no build names any more (a rerun dropped it) is not read: the
	// reader is taken to what runs now.
	f.setStep("QUEUED", nil)
	gone := "imgr-00000000000000dd-6000"
	f.c.logs[gone] = "OF NOBODY\n"
	f.read("image:"+gone+":3", "\n"+buildLine("qits/a", buildA)+"mine\n", false, "image:"+buildA+":5")
}

// A log that is withheld, gone or not readable now is a line or an empty
// page, and the reader goes on.
func TestAnImageBuildsLogThatCannotBeRead(t *testing.T) {
	f := newImageLogs(t)
	f.builds("qits/a", pushA)
	f.c.logs[pushA] = "pushing\n"
	at := f.read("", pushLine("qits/a", pushA)+"pushing\n", false, "image:"+pushA+":8")
	// qits-system does not answer: the reader stays where it is.
	away := system.Refusal("read", 409, "TARGET_UNAVAILABLE")
	f.c.errs[pushA] = away
	at = f.read(at, "", false, at)
	f.read("", pushLine("qits/a", pushA)+"qits-release: the output cannot be read from qits-system now.\n", false, "image:"+pushA+":")
	// Withheld for good: said once.
	f.c.errs[pushA] = errWithheld
	p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, at)
	if err != nil || !strings.Contains(p.Text, "withheld") || p.Truncated || p.Next != "image:"+pushA+":withheld" {
		t.Fatalf("%+v %v", p, err)
	}
	at = f.read(p.Next, "", false, p.Next)
	if p, err = f.s.StepLog(f.ctx, f.r.ID, f.step, ""); err != nil || !strings.HasPrefix(p.Text, pushLine("qits/a", pushA)) || !strings.Contains(p.Text, "withheld") || p.Next != at {
		t.Fatalf("%+v %v", p, err)
	}
	// The next build is read all the same.
	f.built(pushA, "BUILT")
	f.builds("qits/b", buildB)
	f.c.logs[buildB] = "b1\n"
	at = f.read(at, "\n"+buildLine("qits/b", buildB)+"b1\n", false, "image:"+buildB+":3")
	// Its log is another one now (it went to the shared builder and back).
	f.read("image:"+buildB+":2026-12-24T22:44:17Z", "\n"+buildLine("qits/b", buildB)+"b1\n", false, "image:"+buildB+":3")
	// It ended and its rest is not readable, but the push's log is.
	lost := "qits-release: the rest of the output of " + buildB + ", if there was any, could not be read.\n"
	f.builds("qits/b", pushB)
	for _, err := range []error{away, system.ErrNoLog} {
		f.c.errs[buildB] = err
		f.c.logs[pushB] = "p1\n"
		f.read(at, lost+"\n"+pushLine("qits/b", pushB)+"p1\n", false, "image:"+pushB+":3")
	}
	// Neither is: nothing is skipped.
	f.c.errs[buildB], f.c.errs[pushB] = away, away
	f.read(at, "", false, at)
}

// The step never ran, as its image failed: who followed reads the end of the
// failed build, and what it read is not taken away by an empty stored log.
func TestTheEndOfAFailedImageBuildIsReadOnTheSkippedStep(t *testing.T) {
	f := newImageLogs(t)
	f.builds("qits/a", buildA)
	f.c.logs[buildA] = "#1\nERROR: it broke\n"
	f.built(buildA, "FAILED")
	f.setStep("SKIPPED", nil)
	at := f.read("image:"+buildA+":3", "ERROR: it broke\n", false, "image:"+buildA+":19")
	f.read(at, "", false, at)
	delete(f.c.logs, buildA)
	f.read(at, "", false, at)
	// A read from the start is as before.
	if p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, ""); err != nil || p.Source.String() != "STORED" || p.Text != "" {
		t.Fatalf("%+v %v", p, err)
	}
}

// The shared builder's lease has a log of its own kind: instants for
// cursors, and a time on each line, which is no line's first word.
func TestTheSharedBuildersLogIsShown(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	f.sys.pages = map[string][]system.LogPage{id: {
		{Text: "2026-12-24T22:44:17.5Z #1 one\n", Truncated: true, Next: "2026-12-24T22:44:17.5Z"},
		{Text: "2026-12-24T22:44:18Z #2 two\n", Next: "2026-12-24T22:44:18Z"},
		{Next: "2026-12-24T22:44:18Z"},
	}}
	l := &imageLogFixture{fixture: f, r: r, step: f.publishStep(r).ID}
	at := l.read("", buildLine("qits/x", id)+"[2026-12-24T22:44:17.5Z] #1 one\n", true, "image:"+id+":2026-12-24T22:44:17.5Z")
	at = l.read(at, "[2026-12-24T22:44:18Z] #2 two\n", false, "image:"+id+":2026-12-24T22:44:18Z")
	l.read(at, "", false, at)
}

func TestTheFormOfAnImageCursor(t *testing.T) {
	for after, want := range map[string]bool{
		"image:" + buildA + ":": true, "image:" + buildA + ":12": true, "image:" + buildA + ":withheld": true,
		"image:lease-1:2026-12-24T22:44:17.5Z": true, "image:" + buildA: false, "image::1": false, "image:" + buildA + ":-1": false,
		"image:" + buildA + ":x": false, "image:a/b:1": false, "image:a:1\n": false, "12": false, "stored:1": false, "": false,
	} {
		if got := checkout.IsImageCursor(after); got != want {
			t.Errorf("%q: %t", after, got)
		}
	}
}

// followed reads a step's log as `qits release-request step --follow` does.
type followed struct {
	after, text string
	seen        map[string]bool
}

func (w *followed) read(f *fixture, id string, step int64) {
	f.t.Helper()
	for range 100 {
		p, err := f.s.StepLog(f.ctx, id, step, w.after)
		if errors.Is(err, checkout.ErrNoLogYet) {
			return
		}
		if err != nil {
			f.t.Fatal(err)
		}
		if p.Source.String() == "STORED" {
			return
		}
		w.text += p.Text
		more := p.Truncated && p.Next != "" && p.Next != w.after
		if p.Next != "" {
			w.after = p.Next
		}
		if !more {
			return
		}
	}
	f.t.Fatalf("the reader has no end at %q", w.after)
}

// qits-5234 in the whole release: the image builds in the request's
// container, the preparer pushes it, the service restarts in between, and a
// reader of the publish step reads each of it once and in order.
func TestAReaderFollowsAReleasesImageToItsEnd(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	tgt.PageBytes = 256 << 10
	dir := fakeBuilder(t, tgt, false, 0)
	hold, pushHold := filepath.Join(dir, "hold"), filepath.Join(dir, "push-hold")
	write(t, hold, "")
	write(t, pushHold, "")
	t.Cleanup(func() { _, _ = os.Remove(hold), os.Remove(pushHold) })
	r, rel := imageAndPackageRelease(t, f)
	// In the preparer the step's token is a file (qits-3510), not the
	// variable the shim asks for.
	shim := filepath.Join(f.sys.shim, "qits-release-service")
	body, err := os.ReadFile(shim)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shim, []byte(strings.Replace(string(body), `test -n "$QITS_TOKEN" || exit 7`, "true", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt.Env = append(tgt.Env, "PATH="+f.sys.shim+":"+lastPath(tgt.Env))
	f.s.Builds = ownBuilds(f)
	w := &followed{}
	var step int64
	publish := func() requests.PublishOutcome {
		t.Helper()
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		if step != 0 {
			w.read(f, r.ID, step)
		}
		return out
	}
	f.until("the build runs", func() bool { publish(); return len(builds(t, dir, "started")) == 1 })
	step = f.publishStep(r).ID
	publish()
	if !strings.Contains(w.text, "--- build of the image qits/x ") {
		t.Fatalf("%q", w.text)
	}
	releases := f.s.Releases
	f.restart()
	f.s.Releases, f.s.Builds = releases, ownBuilds(f)
	_ = os.Remove(hold)
	f.until("the push runs", func() bool { publish(); return len(builds(t, dir, "push-started")) == 1 })
	publish()
	_ = os.Remove(pushHold)
	var out requests.PublishOutcome
	f.until("it is published", func() bool { out = publish(); return out.State != requests.PhasePending })
	if out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	rest := w.text
	for _, want := range []string{"--- build of the image qits/x ", "fake: built\n", "QITS_IMAGE_LAYOUT=", "--- push of the image qits/x ",
		"QITS_IMAGE_DIGEST=", "the step's own output ---\n", "qits-release-publish: "} {
		_, after, found := strings.Cut(rest, want)
		if !found {
			t.Fatalf("%q is missing or out of order in\n%s", want, w.text)
		}
		rest = after
	}
	// The step ended while the reader followed it. It reads nothing twice, and
	// who opens the log now reads the same from what is kept.
	w.read(f, r.ID, step)
	kept, err := f.s.StepLog(f.ctx, r.ID, step, "")
	if followed := strings.ReplaceAll(w.text, "qits-release: no output yet.\n", ""); err != nil || kept.Source.String() != "STORED" || kept.Text != followed {
		t.Fatalf("%v, %s\n%s\nfollowed:\n%s", err, kept.Source, kept.Text, followed)
	}
	for _, once := range []string{"--- build of", "--- push of", "own output ---", "fake: built"} {
		if n := strings.Count(w.text, once); n != 1 {
			t.Fatalf("%q is there %d times in\n%s", once, n, w.text)
		}
	}
}

func lastPath(env []string) string {
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	return path
}

// qits-5234: the detail of a failed build has the last lines of its whole
// log, not of its first page, and a huge log does not hold the pass.
func TestAFailedImageBuildNamesTheEndOfALongLog(t *testing.T) {
	parallel(t)
	for name, lines := range map[string]int{"two pages": 12_000, "16 MiB": 500_000} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			dir := fakeBuilder(t, tgt, false, 0)
			write(t, filepath.Join(dir, "build-fails"), "")
			tgt.PageBytes = 256 << 10
			long := strings.Repeat("#7 1.2 a line of the build's noise\n", lines)
			write(t, filepath.Join(dir, "noise"), long)
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			r, _ := f.folded()
			f.until("the fold is ready", f.all(r.ID, checkout.Ready))
			if lines > 100_000 {
				noisyBefore(t, tgt.Env)
			} else {
				noisy(t, tgt.Env)
			}
			before := tgt.LogReads()
			st := doneBy(t, f, ownBuilds(f), ownImage(f, r))
			if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "fake: a RUN step failed") || !strings.Contains(st.Detail, "exited with 1") || strings.Contains(st.Detail, "Z] ") {
				t.Fatalf("%+v", st)
			}
			// The read for the kept log, learn's for the memory peak, then this one.
			if n := tgt.LogReads() - before; n > 5+14+4+32+12+2+12+4 {
				t.Fatalf("%d pages read", n)
			}
		})
	}
}

// noisy makes the fake buildctl print the file noise before it fails.
func noisy(t *testing.T, env []string) {
	t.Helper()
	bin, _, _ := strings.Cut(lastPath(env), ":")
	p := filepath.Join(bin, "buildctl")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(b), `if [ -e "$FAKE_BUILDS/build-fails" ]; then`, `if [ -e "$FAKE_BUILDS/build-fails" ]; then cat "$FAKE_BUILDS/noise";`, 1)
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
}

// noisyBefore prints the file noise ahead of the build, from the script's
// flock: the times of a build's lines are written by bash, which takes a
// minute for 16 MiB, more than a real build prints.
func noisyBefore(t *testing.T, env []string) {
	t.Helper()
	real, err := exec.LookPath("flock")
	if err != nil {
		t.Fatal(err)
	}
	bin, _, _ := strings.Cut(lastPath(env), ":")
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/bash\ncat \"$FAKE_BUILDS/noise\"\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A log whose end is not reached says so, and never shows other lines as
// its last.
func TestAFailedImageBuildWhoseLogsEndIsNotRead(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.sys.pages = map[string][]system.LogPage{id: {{Text: "the start\n", Truncated: true, Next: "2026-12-24T22:44:17Z"}}}
	f.sys.readLog = func(string, string) (string, error) { return "", errors.New("DOCKER_TIMEOUT") }
	f.sys.set(id, system.Exited, code(1), false)
	out := f.publishUntil(r, rel)
	if !strings.Contains(out.Detail, "exited with 1; its log could not be read: DOCKER_TIMEOUT") || strings.Contains(out.Detail, "the start") {
		t.Fatalf("%+v", out)
	}
}
