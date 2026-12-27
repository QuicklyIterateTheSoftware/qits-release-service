package checkout

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
)

// qits-5462: which tests failed before a kill and which after it is told by
// the kill's place in the log, wherever a page ends, while the log grows by any
// part, and also where the place of a line is not certain and it is read twice.
func TestAFailureIsAfterAKillByItsPlaceInTheLog(t *testing.T) {
	kill := OOMKillMarker + " (1 OOM kills so far)\n"
	bad := " ❯ src/a.spec.ts (3 tests | 1 failed) 1ms\n   × no\n"
	good := " ✓ src/b.spec.ts (3 tests) 1ms\n"
	module := "qits-release-tests: root 9 run, 2 failed, 0 skipped\n"
	junk := "\xff\xfe é \xff" + strings.Repeat("y", 6000) + "\n"
	for name, c := range map[string]struct {
		log    string
		before int
		broken bool
	}{
		"no kill":                      {bad + good + module, 0, false},
		"failed before it alone":       {bad + module + kill + good, 3, false},
		"a module that counts on":      {module + kill + "qits-release-tests: root 12 run, 2 failed, 0 skipped\n" + good, 2, false},
		"a file failed after it":       {bad + good + kill + good + bad, 1, true},
		"a module's test failed after": {module + kill + "qits-release-tests: root 12 run, 3 failed, 0 skipped\n", 2, true},
		"behind bytes read as others":  {bad + junk + bad + kill + good + junk + good, 2, false},
		"failed behind such bytes":     {bad + junk + bad + kill + good + junk + bad, 2, true},
		"of two kills the first":       {bad + kill + bad + kill + good, 1, true},
		"in a line not ended":          {bad + "compiling" + kill + bad, 1, true},
	} {
		for _, lines := range []bool{true, false} {
			for _, page := range []int{testcount.MaxLine + 1, 5000, 7001, 1 << 16} {
				for _, grow := range []int{7, 61, len(c.log)} {
					p := &pagedLog{page: page, lines: lines}
					s := &Service{System: p}
					r := &testRead{}
					var now killTally
					for end := 0; end < len(c.log); {
						end = min(end+grow, len(c.log))
						p.log = c.log[:end]
						var err error
						if now, err = s.readTests(context.Background(), "x", r); err != nil {
							t.Fatal(err)
						}
						if r.broken(now) && !c.broken {
							t.Fatalf("%s: broken at byte %d, by pages of %d grown by %d", name, end, page, grow)
						}
					}
					if now.killed != strings.Contains(c.log, OOMKillMarker) || now.before != c.before || r.broken(now) != c.broken {
						t.Errorf("%s: pages of %d (whole lines %v), grown by %d: killed %v, %d failed before it, %d in all, broken %v",
							name, page, lines, grow, now.killed, now.before, now.Failed(), r.broken(now))
					}
				}
			}
		}
	}
}

// qits-5462: a log stands still while it does not grow at all, a line not
// ended yet included; a read that failed, and the time until the next one,
// say nothing.
func TestALogStandsStillOnlyWhileItIsReadAndDoesNotGrow(t *testing.T) {
	p := &pagedLog{page: 1 << 16}
	s := &Service{System: p}
	r := &testRead{}
	at := time.Date(2026, 12, 27, 1, 49, 0, 0, time.UTC)
	read := func(after time.Duration, more string, fails bool) bool {
		t.Helper()
		at = at.Add(after)
		p.log += more
		log := p.log
		if fails {
			p.log = "" // pagedLog answers an error.
		}
		end := r.end
		now, err := s.readTests(context.Background(), "x", r)
		if (err != nil) != fails {
			t.Fatal(err)
		}
		r.stood(at, end, err)
		p.log = log
		return r.broken(now)
	}
	read(0, "start\n", false)
	if read(10*time.Minute, "", false) {
		t.Fatal("broken with no kill")
	}
	read(10*time.Second, OOMKillMarker+" (1 OOM kills so far)\n", false)
	if read(80*time.Second, "", false) {
		t.Fatal("broken after 80 s")
	}
	if read(10*time.Second, ".", false) {
		t.Fatal("a dot is written: it goes on")
	}
	if read(80*time.Second, "\xc3", false) || read(80*time.Second, "\xa9", false) {
		t.Fatal("half a character is written, then the rest: it goes on")
	}
	if read(50*time.Second, "", false) || read(10*time.Minute, "", true) || read(10*time.Minute, "", true) || read(10*time.Second, "", false) {
		t.Fatal("a log that could not be read counts as silent")
	}
	if read(39*time.Second, "", false) {
		t.Fatal("broken after 89 s")
	}
	if !read(time.Second, "", false) {
		t.Fatal("not broken after 90 s with no growth")
	}
	// A process that starts counts the silence anew.
	r = &testRead{}
	if read(time.Second, "", false) || read(89*time.Second, "", false) || !read(time.Second, "", false) {
		t.Fatal("after a restart the silence is not counted from the first read")
	}
}

// qits-5462: a command that exited 0 did not run out of memory, also when the
// kernel killed a process of its container; it lost one all the same.
func TestACommandThatExitedZeroAfterAKillPassed(t *testing.T) {
	zero, one := 0, 1
	for _, c := range []struct {
		l            system.Lease
		log          string
		starved, saw bool
	}{
		{system.Lease{ExitCode: &zero, OOMKilled: true}, "", false, true},
		{system.Lease{ExitCode: &zero}, OOMKillMarker, false, true},
		{system.Lease{ExitCode: &zero}, "java.lang.OutOfMemoryError", false, false},
		{system.Lease{ExitCode: &one, OOMKilled: true}, "", true, true},
		{system.Lease{ExitCode: &one}, OOMKillMarker, true, true},
		{system.Lease{OOMKilled: true}, "", true, true},
		{system.Lease{ExitCode: &one}, "FAIL", false, false},
	} {
		if starved, saw := ranOutOfMemory(c.l, c.log), lostToMemory(c.l, c.log); starved != c.starved || saw != c.saw {
			t.Errorf("%+v %q: %v %v", c.l, c.log, starved, saw)
		}
	}
}

// qits-5462: a kill told in the middle of a long log is in what is kept of it.
func TestAKillInTheMiddleOfALongLogIsKept(t *testing.T) {
	k := logKeeper{}
	k.write(strings.Repeat("compiling\n", 20_000) + OOMKillMarker + " (1 OOM kills so far)\n" + strings.Repeat("testing\n", 100_000))
	if kept := k.text(); !logCut(kept) || !strings.Contains(kept, OOMKillMarker) {
		t.Fatal("the kill was cut out of the kept log")
	}
}
