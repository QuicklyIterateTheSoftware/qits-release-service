package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// sharedTime is the time fakeSystem puts before each line of a lease's log, as
// it is kept: no line's first word.
const sharedTime = "[2026-12-09T01:50:18.552706123Z] "

// keptRow is one kept log.
type keptRow struct {
	command, text string
	shared        bool
}

func (f *fixture) keptLogs() []keptRow {
	f.t.Helper()
	rows, err := f.s.DB.Query(f.ctx, `select command, text, shared from release_image_build_log order by id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []keptRow
	for rows.Next() {
		var k keptRow
		if err := rows.Scan(&k.command, &k.text, &k.shared); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, k)
	}
	if rows.Err() != nil {
		f.t.Fatal(rows.Err())
	}
	return out
}

// keep records text as the kept log of command.
func (f *imageLogFixture) keep(name, command, text string) {
	f.t.Helper()
	if err := f.q.KeepImageBuildLog(f.ctx, store.KeepImageBuildLogParams{RequestID: f.r.ID, Version: relVersion, Generation: f.gen,
		Name: name, Command: command, Text: text, WasRead: true}); err != nil {
		f.t.Fatal(err)
	}
}

// ends stores the step's own log and ends the step.
func (f *imageLogFixture) ends(state string, lease *string, own string) {
	f.t.Helper()
	if own != "" {
		f.exec(`insert into release_step_log (step_run_id, text, cut, stored_at) values ($1, $2, false, now())`, f.step, own)
	}
	f.setStep(state, lease)
}

// stored reads one page and wants it to be of the kept log.
func (f *imageLogFixture) stored(after, text string) {
	f.t.Helper()
	p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, after)
	if err != nil || p.Text != text || p.Source.String() != "STORED" || p.Truncated {
		f.t.Fatalf("after %q: %+v %v\nwant %q", after, p, err, text)
	}
}

// qits-5234: a build that ended well keeps the log of its command, redacted,
// and it is read before the lease ends.
func TestAnEndedImageBuildKeepsItsLog(t *testing.T) {
	parallel(t)
	for name, end := range map[string]struct {
		state string
		code  *int
		want  string
	}{
		"well": {system.Exited, code(0), checkout.ImageBuilt}, "failed": {system.Exited, code(1), checkout.ImageFailed},
		"no result": {system.Failed, nil, checkout.ImageFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			b := f.imageBuild(f.open(requests.Pending), "qits/x")
			sb := f.storedBuilds()
			f.build(sb, b, checkout.ImageBuilding)
			id := f.sys.order[len(f.sys.order)-1]
			secret := "qits_tok_" + strings.Repeat("x", 12)
			f.sys.readLog = func(_, _ string) (string, error) {
				if f.sys.ended[id] != "" {
					return "", system.ErrNoLog
				}
				return "#1 Bearer " + secret + "\n#2 done\n", nil
			}
			f.sys.set(id, end.state, end.code, false)
			f.build(sb, b, end.want)
			if got := f.keptLogs(); len(got) != 1 || got[0] != (keptRow{id, sharedTime + "#1 Bearer <redacted>\n" + sharedTime + "#2 done\n", true}) {
				t.Fatalf("%+v", got)
			}
			if f.sys.ended[id] == "" {
				t.Fatal("the lease goes on")
			}
		})
	}
}

// A log that cannot be read, is withheld or cannot be stored is a line, and
// the build ends as it would.
func TestAnImageBuildWhoseLogIsNotKeptEndsAllTheSame(t *testing.T) {
	parallel(t)
	built := func(t *testing.T, prepare func(f *fixture, id string)) (*fixture, *warnings) {
		f := newFixture(t)
		logs := f.warnings()
		b := f.imageBuild(f.open(requests.Pending), "qits/x")
		sb := f.storedBuilds()
		sb.Log = f.s.Log
		f.build(sb, b, checkout.ImageBuilding)
		id := f.sys.order[len(f.sys.order)-1]
		prepare(f, id)
		f.sys.set(id, system.Exited, code(0), false)
		f.build(sb, b, checkout.ImageBuilt)
		return f, logs
	}
	for name, err := range map[string]error{"unreadable": errors.New("DOCKER_TIMEOUT"), "withheld": errWithheld} {
		t.Run(name, func(t *testing.T) {
			f, _ := built(t, func(f *fixture, _ string) {
				f.sys.readLog = func(string, string) (string, error) { return "", err }
			})
			if got := f.keptLogs(); len(got) != 1 || !strings.HasPrefix(got[0].text, "qits-release: the output of this command was not kept: ") {
				t.Fatalf("%+v", got)
			}
		})
	}
	t.Run("the store is down", func(t *testing.T) {
		_, logs := built(t, func(f *fixture, _ string) { f.exec(`alter table release_image_build_log rename to away`) })
		if logs.count("an image build's log was not kept") != 1 {
			t.Fatal("no line says that the log was not kept")
		}
	})
	t.Run("the store is slow", func(t *testing.T) {
		var began time.Time
		built(t, func(f *fixture, _ string) {
			began = time.Now() // not the wait for the other tests
			tx, err := f.s.DB.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			if _, err := tx.Exec(f.ctx, `lock table release_image_build_log in access exclusive mode`); err != nil {
				t.Fatal(err)
			}
		})
		if took := time.Since(began); took > 30*time.Second {
			t.Fatalf("it took %s", took)
		}
	})
}

// hangingLogs is a System whose log reads answer nothing until their context
// ends.
type hangingLogs struct{ system.System }

func (hangingLogs) LogPage(ctx context.Context, _, _ string) (system.LogPage, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		return system.LogPage{}, errors.New("this read has no limit")
	}
	<-ctx.Done()
	return system.LogPage{}, ctx.Err()
}

func TestTheReadOfAKeptLogIsBounded(t *testing.T) {
	f := newFixture(t)
	b := f.imageBuild(f.open(requests.Pending), "qits/x")
	sb := f.storedBuilds()
	f.build(sb, b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	sb.System = hangingLogs{f.sys}
	f.sys.set(id, system.Exited, code(0), false)
	began := time.Now()
	f.build(sb, b, checkout.ImageBuilt)
	if took := time.Since(began); took > 25*time.Second {
		t.Fatalf("it took %s", took)
	}
	if got := f.keptLogs(); len(got) != 1 || !strings.Contains(got[0].text, "was not kept: context deadline exceeded") {
		t.Fatalf("%+v", got)
	}
	// A person's rerun waits for less.
	b.Name = "qits/y"
	f.build(sb, b, checkout.ImageBuilding)
	began = time.Now()
	if err := sb.Forget(f.ctx, b.RequestID); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 8*time.Second {
		t.Fatalf("it took %s", took)
	}
	if got := f.keptLogs(); len(got) != 2 || !strings.Contains(got[1].text, "was not kept: context deadline exceeded") {
		t.Fatalf("%+v", got)
	}
}

// A pass that fails after the log was kept comes again, and does not read the
// log again.
func TestAnEndedImageBuildsLogIsReadOnce(t *testing.T) {
	f := newFixture(t)
	b := f.imageBuild(f.open(requests.Pending), "qits/x")
	sb := f.storedBuilds()
	f.build(sb, b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	c := &commandLogs{System: f.sys, logs: map[string]string{id: "#1\n"}}
	sb.System = c
	f.sys.set(id, system.Exited, code(0), false)
	f.exec(`alter table release_image_build add constraint no_end check (state = 'BUILDING')`)
	for range 3 {
		if _, err := sb.Build(f.ctx, b); err == nil {
			t.Fatal("its outcome was stored")
		}
	}
	f.exec(`alter table release_image_build drop constraint no_end`)
	f.build(sb, b, checkout.ImageBuilt)
	if c.reads != 1 || len(f.keptLogs()) != 1 {
		t.Fatalf("%d reads, %+v", c.reads, f.keptLogs())
	}
}

// The end of the request's container ends no push, which runs elsewhere.
func TestAPushGoesOnPastTheRequestsContainer(t *testing.T) {
	f := newImageLogs(t)
	f.c.logs[pushA], f.c.logs[buildB] = "pushing\n", "b1\n"
	f.builds("qits/a", pushA)
	f.builds("qits/b", buildB)
	sb := f.storedBuilds()
	sb.System = f.c
	sb.KeepLogs(f.ctx, f.r.ID, "the request ended")
	if got := f.keptLogs(); len(got) != 1 || got[0].command != buildB || !strings.HasPrefix(got[0].text, "b1\n") {
		t.Fatalf("%+v", got)
	}
}

// Another run of the command replaces what was kept of it, and a failed read
// replaces nothing.
func TestAKeptLogIsReplacedOnlyByWhatWasRead(t *testing.T) {
	f := newImageLogs(t)
	f.keep("qits/a", buildA, "first\n")
	p := store.KeepImageBuildLogParams{RequestID: f.r.ID, Version: relVersion, Generation: f.gen, Name: "qits/a", Command: buildA, Text: "not kept\n"}
	if err := f.q.KeepImageBuildLog(f.ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := f.keptLogs(); len(got) != 1 || got[0].text != "first\n" {
		t.Fatalf("%+v", got)
	}
	f.keep("qits/a", buildA, "second\n")
	if got := f.keptLogs(); len(got) != 1 || got[0].text != "second\n" {
		t.Fatalf("%+v", got)
	}
}

// A rerun of the publish phase ends the command that runs: its log so far is
// kept, with a line that says so.
func TestARerunKeepsTheLogOfTheBuildItEnds(t *testing.T) {
	f := newFixture(t)
	b := f.imageBuild(f.open(requests.Pending), "qits/x")
	sb := f.storedBuilds()
	f.build(sb, b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	f.sys.readLog = func(_, _ string) (string, error) {
		if f.sys.ended[id] != "" {
			return "", system.ErrNoLog
		}
		return "#1 half\n", nil
	}
	f.sys.set(id, system.Running, nil, false)
	if err := sb.Forget(f.ctx, b.RequestID); err != nil {
		t.Fatal(err)
	}
	if got := f.keptLogs(); len(got) != 1 || got[0].text != sharedTime+"#1 half\nqits-release: it was ended before it was done: "+checkout.ReasonRebuild+"\n" {
		t.Fatalf("%+v", got)
	}
}

// A lease that went without a result leaves a line where its log is missing, and
// the build starts again.
func TestALostImageBuildLeavesALine(t *testing.T) {
	f := newFixture(t)
	b := f.imageBuild(f.open(requests.Pending), "qits/x")
	sb := f.storedBuilds()
	f.build(sb, b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	f.sys.readLog = func(string, string) (string, error) { return "", system.ErrNoLog }
	f.sys.set(id, system.Ended, nil, false)
	f.build(sb, b, checkout.ImageBuilding)
	if got := f.keptLogs(); len(got) != 1 || got[0].command != id || !strings.Contains(got[0].text, "was not kept") || len(f.imageLeases()) != 2 {
		t.Fatalf("%+v, %d leases", got, len(f.imageLeases()))
	}
}

// A build that ran out of memory under what it learned runs once more: both
// runs keep their logs. An image that an earlier move built is not built
// again, and keeps nothing new.
func TestABuildThatRunsAgainForItsMemoryKeepsBothLogs(t *testing.T) {
	f, sb, b, _ := ownRelease(t, false, func(dir string) { write(t, filepath.Join(dir, "oom-once"), "") })
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	if st := doneBy(t, f, sb, b); st.State != checkout.ImageBuilt {
		t.Fatalf("%+v", st)
	}
	got := f.keptLogs()
	if len(got) != 3 || !strings.Contains(got[0].text, "java.lang.OutOfMemoryError") || !strings.Contains(got[1].text, "fake: built\n") || !strings.HasPrefix(got[2].command, "imgp-") {
		t.Fatalf("%+v", got)
	}
	b.Generation++
	f.build(sb, b, checkout.ImageBuilt)
	if got := f.keptLogs(); len(got) != 3 {
		t.Fatalf("%+v", got)
	}
}

// ownRelease builds a release image in the request's container.
func ownRelease(t *testing.T, noBuilder bool, prepare func(dir string)) (*fixture, *checkout.SystemImageBuilds, checkout.ImageBuild, string) {
	t.Helper()
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	tgt.PageBytes = 256 << 10
	dir := fakeBuilder(t, tgt, noBuilder, 0)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+fakeCgroup(t), "QITS_MEMORY_PROC="+t.TempDir())
	prepare(dir)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	return f, ownBuilds(f), ownImage(f, r), dir
}

// In the request's container the build and the push each keep theirs, across
// a restart of the service in the middle.
func TestAnOwnBuildAndItsPushKeepTheirLogs(t *testing.T) {
	f, sb, b, dir := ownRelease(t, false, func(dir string) { write(t, filepath.Join(dir, "hold"), "") })
	t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "hold")) })
	f.until("the build runs", func() bool {
		if _, err := sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return len(builds(t, dir, "started")) == 1
	})
	f.restart()
	_ = os.Remove(filepath.Join(dir, "hold"))
	if st := doneBy(t, f, ownBuilds(f), b); st.State != checkout.ImageBuilt {
		t.Fatalf("%+v", st)
	}
	got := f.keptLogs()
	if len(got) != 2 || !strings.HasPrefix(got[0].command, "imgr-") || !strings.Contains(got[0].text, "fake: built\n") || !strings.Contains(got[0].text, "QITS_IMAGE_LAYOUT=") ||
		!strings.HasPrefix(got[1].command, "imgp-") || !strings.Contains(got[1].text, "QITS_IMAGE_DIGEST=") || got[0].shared || got[1].shared {
		t.Fatalf("%+v", got)
	}
}

// The request's container is ended while a build runs in it: its log so far is
// kept.
func TestABuildWhoseContainerIsEndedKeepsItsLog(t *testing.T) {
	f, sb, b, dir := ownRelease(t, false, func(dir string) { write(t, filepath.Join(dir, "hold"), "") })
	t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "hold")) })
	f.until("the build runs", func() bool {
		if _, err := sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return len(builds(t, dir, "started")) == 1
	})
	f.s.Builds = sb
	f.exec(`update release_request set state = 'WITHDRAWN' where id = $1`, b.RequestID)
	f.until("its container is ended", func() bool { return len(f.keptLogs()) > 0 })
	if got := f.keptLogs(); len(got) != 1 || !strings.HasSuffix(got[0].text, "qits-release: it was ended before it was done: the request ended\n") || strings.Contains(got[0].text, "not kept") {
		t.Fatalf("%+v", got)
	}
}

// A container without a builder hands the build to the shared builder under
// the same command: both logs are kept.
func TestABuildThatMovesToTheSharedBuilderKeepsBothLogs(t *testing.T) {
	f, sb, b, _ := ownRelease(t, true, func(string) {})
	f.sys.readLog = func(string, string) (string, error) { return "#1 shared\n", nil }
	f.until("the shared builder has it", func() bool {
		if _, err := sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return len(f.imageLeases()) == 1
	})
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	if st := doneBy(t, f, sb, b); st.State != checkout.ImageBuilt {
		t.Fatalf("%+v", st)
	}
	got := f.keptLogs()
	if len(got) != 2 || got[0].shared || !strings.Contains(got[0].text, "this image builds on the node's shared builder") ||
		!got[1].shared || got[1].text != sharedTime+"#1 shared\n" || got[0].command != got[1].command {
		t.Fatalf("%+v", got)
	}
}

// qits-5760: a release image whose Dockerfile needs a network of its own ends in the
// container, and the service restarts before it asked for the runner's builder. The next
// process goes there at once, and does not try the container again.
func TestAReleaseImageThatNeedsTheRunnerIsNotTriedAgainAfterARestart(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	tgt.PageBytes = 256 << 10
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.repo.Commit("main", "docker/Dockerfile", "FROM scratch\nRUN --network=none true\n")
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	if _, err := ownBuilds(f).Build(f.ctx, b); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // it exits, and nobody asks
	f.restart()
	sb := ownBuilds(f)
	f.until("the runner's builder has it", func() bool {
		if _, err := sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return len(f.imageLeases()) == 1
	})
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	if st := doneBy(t, f, sb, b); st.State != checkout.ImageBuilt {
		t.Fatalf("%+v", st)
	}
	if got := f.keptLogs(); len(got) != 2 || got[0].shared || !got[1].shared || got[0].command != got[1].command {
		t.Fatalf("want one try in the container and one on the runner's builder: %+v", got)
	}
	if n := len(builds(t, dir, "args")); n != 0 {
		t.Fatalf("%d builds ran in the container", n)
	}
}

// The caps: a log of 1 MiB is kept whole, a longer one without its middle, and
// the line there says how much that is. Its middle is not read.
func TestALongImageBuildLogKeepsItsStartAndItsEnd(t *testing.T) {
	keep := func(log string) (string, int) {
		f := newFixture(t)
		b := f.imageBuild(f.open(requests.Pending), "qits/x")
		sb := f.storedBuilds()
		f.build(sb, b, checkout.ImageBuilding)
		id := f.sys.order[len(f.sys.order)-1]
		c := &commandLogs{System: f.sys, logs: map[string]string{id: log}, pageBytes: 256 << 10}
		sb.System = c
		f.sys.set(id, system.Exited, code(0), false)
		f.build(sb, b, checkout.ImageBuilt)
		return f.keptLogs()[0].text, c.reads
	}
	line := strings.Repeat("x", 99) + "\n"
	secret := "qits_tok_" + strings.Repeat("y", 90)
	if whole := "first\n" + strings.Repeat(line, 10_000) + "last\n"; true {
		if got, _ := keep(whole); got != whole {
			t.Fatalf("%d bytes of %d", len(got), len(whole))
		}
	}
	// Longer than the cap, and read whole: the lines left out are counted.
	got, _ := keep("first\n" + strings.Repeat(line, 11_000) + "last\n")
	if !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "last\n") || !strings.Contains(got, " lines cut here] …\n") || len(got) > 1<<20+200 {
		t.Fatalf("%d bytes", len(got))
	}
	// 20 MB: the middle is not read, and its size is said.
	got, reads := keep("first\n" + strings.Repeat(line, 100_000) + strings.Repeat(secret+"\n", 100_000) + "last\n")
	if !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "last\n") || !strings.Contains(got, " bytes, unread, cut here] …\n") ||
		len(got) > 1<<20+400 || strings.Contains(got, "yyyy") || !strings.Contains(got, "<redacted>\n") {
		t.Fatalf("%d bytes", len(got))
	}
	if reads > 40 {
		t.Fatalf("%d pages read", reads)
	}
}

// The limits of the table: age, the size of all, and a batch at a time.
func TestTheKeptLogsArePruned(t *testing.T) {
	f := newImageLogs(t)
	c := f.clock()
	add := func(name string, n, kb int, at time.Time) {
		t.Helper()
		f.exec(`insert into release_image_build_log (request_id, version, generation, name, command, shared, text, stored_at)
			select $1, '1', 1, $2, $2 || i, false, repeat('x', $4 * 1024), $5 from generate_series(1, $3::int) i`, f.r.ID, name, n, kb, at)
	}
	left := func(name string) (n int) {
		t.Helper()
		if err := f.s.DB.QueryRow(f.ctx, `select count(*) from release_image_build_log where name = $1`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	now := f.s.Now()
	c.add(time.Hour)
	add("old", 250, 1, now.Add(-14*24*time.Hour))
	add("young", 1, 1, now.Add(-13*24*time.Hour))
	f.pass()
	if left("old") != 50 || left("young") != 1 {
		t.Fatalf("%d old, %d young", left("old"), left("young"))
	}
	f.pass()
	if left("old") != 0 || left("young") != 1 {
		t.Fatalf("%d old, %d young", left("old"), left("young"))
	}
	// The oldest go until the rest is within the limit of all.
	add("big", 5, 100, now)
	prune := func(limit int64) int64 {
		t.Helper()
		n, err := f.q.PruneImageBuildLogs(f.ctx, store.PruneImageBuildLogsParams{Before: now.Add(-14 * 24 * time.Hour), MaxBytes: limit, Batch: 200})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := prune(501 << 10); n != 0 {
		t.Fatalf("%d of 501 KB are deleted", n)
	}
	if n := prune(300 << 10); n != 3 || left("big") != 3 || left("young") != 0 {
		t.Fatalf("%d deleted, %d big, %d young left", n, left("big"), left("young"))
	}
	// Not before it is due again.
	add("old", 1, 1, now.Add(-15*24*time.Hour))
	f.pass()
	if left("old") != 1 {
		t.Fatal("it is pruned in every pass")
	}
	c.add(time.Hour)
	f.pass()
	if left("old") != 0 {
		t.Fatal("it is pruned once only")
	}
	// A failure fails no pass.
	c.add(time.Hour)
	f.exec(`alter table release_image_build_log rename to away`)
	f.pass()
}

// The ended step shows its images' logs, then its own, whichever cursor the
// reader comes with once the rest is not to be read where it ran.
func TestTheEndedPublishStepShowsItsImagesLogsFirst(t *testing.T) {
	f := newImageLogs(t)
	f.keep("qits/a", buildA, "a1\na2\n")
	f.keep("qits/a", pushA, "pushed a\n")
	f.keep("qits/b", buildB, "b1\n")
	images := buildLine("qits/a", buildA) + "a1\na2\n\n" + pushLine("qits/a", pushA) + "pushed a\n\n" + buildLine("qits/b", buildB) + "b1\n"
	whole := images + ownLine + "published\ndone\n"
	own := "step-own"
	// Not while it runs, though its own log is not to be read now.
	f.setStep("RUNNING", &own)
	f.stored("", "")
	f.c.logs[own] = "published\ndone\n"
	// While it runs a read from the start is its own log, as before.
	f.setStep("RUNNING", &own)
	f.read("", "published\ndone\n", false, "15")
	f.ends("SUCCEEDED", &own, "published\ndone\n")
	f.stored("", whole)
	// A reader of the step's own log goes on in it, to its end: no line twice.
	f.read("10", "done\n", false, "15")
	f.read("15", "", false, "15")
	// So does one that reads an image's log still.
	f.builds("qits/b", buildB)
	f.built(buildB, "BUILT")
	f.c.logs[buildB] = "b1\n"
	at := f.read("image:"+buildB+":0", "b1\n", true, "image:"+buildB+":3")
	f.read(at, ownLine+"published\ndone\n", false, "15")
	// What it had not read is gone where it ran: the kept logs, whole.
	delete(f.c.logs, buildB)
	f.stored("image:"+buildB+":0", whole)
	delete(f.c.logs, own)
	f.stored("10", whole)
	// Another move of the worktree has builds of its own.
	f.exec(`update release_image_build_log set generation = generation + 1`)
	f.stored("", "published\ndone\n")
	f.stored("image:"+buildB+":0", "published\ndone\n")
}

// The step whose image failed never ran, and shows why.
func TestTheSkippedPublishStepShowsTheFailedBuild(t *testing.T) {
	f := newImageLogs(t)
	f.builds("qits/a", buildA)
	f.built(buildA, "FAILED")
	f.keep("qits/a", buildA, "#1\nERROR: it broke\n")
	f.ends("SKIPPED", nil, "")
	whole := buildLine("qits/a", buildA) + "#1\nERROR: it broke\n"
	f.stored("", whole)
	f.c.logs[buildA] = "#1\nERROR: it broke\n"
	at := f.read("image:"+buildA+":3", "ERROR: it broke\n", false, "image:"+buildA+":19")
	f.read(at, "", false, at)
	delete(f.c.logs, buildA)
	f.stored("image:"+buildA+":3", whole)
}

// The kept logs page like any stored log, over the step's own.
func TestTheKeptImageLogsArePaged(t *testing.T) {
	f := newImageLogs(t)
	f.keep("qits/a", buildA, strings.Repeat(strings.Repeat("a", 63)+"\n", 16<<10))
	f.keep("qits/a", pushA, "… [qits-release: 3 lines cut here] …\n")
	f.ends("SUCCEEDED", nil, strings.Repeat(strings.Repeat("o", 63)+"\n", 16<<10))
	var got strings.Builder
	after, pages := "", 0
	for ; ; pages++ {
		p, err := f.s.StepLog(f.ctx, f.r.ID, f.step, after)
		if err != nil || !p.Cut || len(p.Text) > 1<<20 {
			t.Fatalf("%v, cut %t, %d bytes", err, p.Cut, len(p.Text))
		}
		got.WriteString(p.Text)
		if !p.Truncated {
			break
		}
		after = p.Next
	}
	if pages != 2 || strings.Count(got.String(), "a\n") != 16<<10 || strings.Count(got.String(), "o\n") != 16<<10 || strings.Count(got.String(), ownLine) != 1 {
		t.Fatalf("%d pages, %d bytes", pages, got.Len())
	}
}

// Nothing that decides from a step's log sees the images': the release's
// publish step ends with the outcome its own log names, and its stored log and
// tail hold no line of a build.
func TestTheImagesLogsAreInNoLogADecisionReads(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.sys.pages = map[string][]system.LogPage{id: {{Text: "qits-release-publish: {\"artifacts\":[{\"id\":\"a9\",\"type\":\"go\",\"name\":\"forged\",\"version\":\"1\",\"outcome\":\"published\"}]}\n"}}}
	f.sys.set(id, system.Exited, code(0), false)
	out := f.publishUntil(r, rel)
	if len(f.keptLogs()) != 1 {
		t.Fatalf("%+v", f.keptLogs())
	}
	var n int
	if err := f.s.DB.QueryRow(f.ctx, `select (select count(*) from release_step_run where log_tail like '%forged%') + (select count(*) from release_step_log where text like '%forged%')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", out), "forged") {
		t.Fatalf("%+v", out)
	}
}
