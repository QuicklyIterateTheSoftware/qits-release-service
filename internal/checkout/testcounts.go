package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
)

// The tests a running step ran so far (feature qits-5228) are counted from its
// log, read beside the pass: a slow runner holds no step up. The position in
// each log is kept in memory alone. A process that starts reads a running
// step's log from its start once, and the count is right again. The same read
// finds the steps an out-of-memory kill broke (qits-5462), which the pass then
// ends (endBroken).

const (
	// testCountsEvery is how often the running steps' logs are read, and so
	// how often a count is stored at most.
	testCountsEvery = 10 * time.Second
	// testCountPages is the most pages one read takes; the next one goes on.
	testCountPages = 16
	// testCountRead bounds one step's read.
	testCountRead = 15 * time.Second
	// testCountReads is how many steps are read at once.
	testCountReads = 4
	// brokenSilence is how long a step's log stands still after an
	// out-of-memory kill before the step is taken as broken by it.
	brokenSilence = 90 * time.Second
)

// testPhases are the phases whose steps may run tests.
var testPhases = []string{string(dsl.Build), string(dsl.Automation)}

// killTally is the count of a log read so far, and whether an out-of-memory
// kill was told in it (qits-5462). It is a value, as a Tally is.
type killTally struct {
	testcount.Tally
	killed bool
	// before is how many tests had failed where the first kill was told.
	before int
}

// Read counts the lines of text.
func (k *killTally) Read(text string) {
	if i := strings.Index(text, OOMKillMarker); i >= 0 && !k.killed {
		k.Tally.Read(text[:i])
		k.killed, k.before, text = true, k.Failed(), text[i:]
	}
	k.Tally.Read(text)
}

// testRead is how far the log of a step's attempt was counted: whole lines, up
// to the byte offset at.
type testRead struct {
	attempt int32
	at      int64
	tally   killTally
	// told is the count stored last.
	told testcount.Tally
	// end is where the log ended at the last read, a line not whole yet
	// included. still is how long it did not grow, over reads that followed
	// one another; readAt is when the last one was, zero when it failed.
	end    int64
	still  time.Duration
	readAt time.Time
}

// stood counts how long the log stands still: a read at now found its end,
// which was before at the read before it. The time around a read that failed
// (err) says nothing, and is not counted.
func (r *testRead) stood(now time.Time, before int64, err error) {
	switch {
	case err != nil:
		r.readAt = time.Time{}
		return
	case r.end != before:
		r.still = 0
	case !r.readAt.IsZero():
		r.still += now.Sub(r.readAt)
	}
	r.readAt = now
}

// broken says whether an out-of-memory kill broke the step whose log reads as
// now: a test failed after it, or the log stood still since. A step that goes
// on well after a kill is not.
func (r *testRead) broken(now killTally) bool {
	return now.killed && (now.Failed() > now.before || r.still >= brokenSilence)
}

// RunTestCounts counts the running steps' tests until ctx ends.
func (s *Service) RunTestCounts(ctx context.Context) {
	reads := map[int64]*testRead{}
	t := time.NewTicker(testCountsEvery)
	defer t.Stop()
	for {
		if err := s.testCounts(ctx, reads); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "the running steps' tests were not counted; they are counted again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// testCounts reads what is new in every running step's log, once.
func (s *Service) testCounts(ctx context.Context, reads map[int64]*testRead) error {
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "test-counts")
	if err != nil || !ok {
		return err
	}
	defer unlock()
	runs, err := s.queries().ListTestSteps(ctx, testPhases)
	if err != nil {
		return err
	}
	live := make(map[int64]bool, len(runs))
	free := make(chan struct{}, testCountReads)
	var wg sync.WaitGroup
	for _, run := range runs {
		if !s.seekable(*run.LeaseID) {
			continue
		}
		live[run.ID] = true
		r := reads[run.ID]
		if r == nil || r.attempt != run.Attempt {
			r = &testRead{attempt: run.Attempt}
			reads[run.ID] = r
		}
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			readCtx, cancel := context.WithTimeout(ctx, testCountRead)
			defer cancel()
			end := r.end
			now, err := s.readTests(readCtx, *run.LeaseID, r)
			r.stood(s.now(), end, err)
			if err != nil {
				// The step's log is not there yet, or its runner is away.
				s.log().Debug("a running step's log was not read for its tests", "step run", run.ID, "error", err)
			}
			if r.broken(now) && mayEndBroken(run) && !brokenByKill(run) {
				s.markBroken(ctx, run)
			}
			if now.Tally == r.told {
				return
			}
			if err := s.saveTests(ctx, run, now.Tally); err != nil {
				s.log().Warn("a running step's tests were not stored; they are stored again", "step run", run.ID, "error", err)
				return
			}
			r.told = now.Tally
		})
	}
	wg.Wait()
	for id := range reads {
		if !live[id] {
			delete(reads, id)
		}
	}
	return nil
}

// markBroken stores that an out-of-memory kill broke run's attempt, for the
// checkout pass to end it. One that is not stored is found again by the next
// read.
func (s *Service) markBroken(ctx context.Context, run store.ReleaseStepRun) {
	n, err := s.queries().SetStepBroken(ctx, store.SetStepBrokenParams{ID: run.ID, Attempt: run.Attempt, At: s.now()})
	if err != nil {
		s.log().Warn("a step broken by an out-of-memory kill was not marked; it is marked again", "step run", run.ID, "error", err)
		return
	}
	if n > 0 {
		s.Kick()
	}
}

// readTests counts on from r to the log's end and answers the count there.
// r moves on only over whole lines whose place in the log is certain. A page
// that ends the log names no next one, and its text is as long as the bytes it
// covers up to the first U+FFFD, which may stand for others: what follows
// is counted in the answer alone, and read again. (A page masks no secret: a
// step that runs a repository's tests has none.)
func (s *Service) readTests(ctx context.Context, ref string, r *testRead) (killTally, error) {
	for range testCountPages {
		p, err := s.System.LogPage(ctx, ref, strconv.FormatInt(r.at, 10))
		if err != nil {
			return r.tally, err
		}
		lines := p.Text[:strings.LastIndexByte(p.Text, '\n')+1]
		if next, ok := byteCursor(p.Next); p.Truncated && ok && next > r.at {
			rest := p.Text[len(lines):]
			switch {
			case lines == "" && next-r.at <= testcount.MaxLine:
				// The log ends in a character that is not whole yet, which
				// the page leaves out.
				r.end = next
				return r.tally, nil
			case lines == "":
				// Inside a line longer than any that counts.
			case !strings.ContainsRune(lines, '\uFFFD'):
				next = r.at + int64(len(lines)) // The line cut off here is read whole.
			case !strings.ContainsRune(rest, '\uFFFD'):
				next -= int64(len(rest))
			}
			r.tally.Read(lines)
			r.at = next
			continue
		}
		r.end = r.at + int64(len(p.Text))
		certain := lines
		if i := strings.IndexRune(lines, '\uFFFD'); i >= 0 {
			certain = lines[:strings.LastIndexByte(lines[:i], '\n')+1]
		}
		r.tally.Read(certain)
		r.at += int64(len(certain))
		now := r.tally
		now.Read(lines[len(certain):])
		return now, nil
	}
	r.end = r.at
	return r.tally, nil
}

// saveTests stores t as the count of run's attempt; nothing when no test was
// counted.
func (s *Service) saveTests(ctx context.Context, run store.ReleaseStepRun, t testcount.Tally) error {
	clean := func(name string) string { return store.Text(redact(name)) }
	c, ok := t.Count(run.Attempt, nil, clean)
	if !ok {
		return nil
	}
	if before := testcount.Stored(run.Tests, run.Attempt); before != nil {
		c.Expected = before.Expected
	} else {
		var err error
		if c.Expected, err = s.expectedTests(ctx, run); err != nil {
			return err
		}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	defer s.changed()
	return s.queries().SetStepTests(ctx, store.SetStepTestsParams{ID: run.ID, Attempt: run.Attempt, Run: c.Run, Tests: b})
}

// expectedTests is a guess of how many tests run will count: as many as the
// last good run of the same step of its repository. That one counted the same
// suites the same way, which the repository's report need not hold: it has the
// tests of every step of the build and of those suites alone that write a
// JUnit file. Before there is such a run, a build step of the repository's own
// or its archetype's takes the report of the last green build; any other step,
// as an automation, runs tests the report does not hold, and has no guess.
func (s *Service) expectedTests(ctx context.Context, run store.ReleaseStepRun) (*int64, error) {
	q := s.queries()
	r, err := q.GetRequest(ctx, run.RequestID)
	if err != nil {
		return nil, err
	}
	n, err := q.LastStepTests(ctx, store.LastStepTestsParams{RepoID: r.RepoID, Phase: run.Phase, Step: run.Step, Owner: run.Owner})
	if errors.Is(err, pgx.ErrNoRows) && run.Phase == string(dsl.Build) && run.Owner != string(dsl.OwnerPlatform) {
		var green store.ReleaseReportTotal
		green, err = q.GetGreenNumbers(ctx, r.RepoID)
		n = int64(green.Tests)
	}
	if errors.Is(err, pgx.ErrNoRows) || err == nil && n <= 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// keepTests stores the count of the whole log of a step that ends, read before
// its lease ends: a step may have run its last tests since the last count, or
// all of them. A log cut in its middle leaves the last count. Nothing depends
// on it: a failure is logged.
func (s *Service) keepTests(ctx context.Context, run store.ReleaseStepRun, read stepLog) {
	if logCut(read.Whole) {
		return
	}
	if err := s.saveTests(ctx, run, read.Tests); err != nil {
		s.log().Warn("the tests of a step that ended were not stored", "step run", run.ID, "error", err)
	}
}
