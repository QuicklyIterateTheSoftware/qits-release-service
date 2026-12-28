package checkout

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
)

// pagedLog is a running command's log, read as the runner or the step's daemon
// reads it: pages of at most page bytes, the last one without a next.
type pagedLog struct {
	system.System
	log   string
	page  int
	lines bool // Pages end at a line's end, as the runner's do.
	reads int
}

func (p *pagedLog) LogPage(_ context.Context, _, after string) (system.LogPage, error) {
	p.reads++
	if p.log == "" {
		return system.LogPage{}, errors.New("no log yet")
	}
	at, _ := strconv.Atoi(after)
	size := len(p.log)
	text, next, err := stepdaemon.Page(strings.NewReader(p.log), int64(at), p.page, int64(size), nil, true)
	if err != nil || next >= int64(size) {
		return system.LogPage{Text: text}, err
	}
	if i := strings.LastIndexByte(text, '\n'); p.lines && i >= 0 && !strings.ContainsRune(text, '�') {
		text, next = text[:i+1], int64(at+i+1)
	}
	return system.LogPage{Text: text, Truncated: true, Next: strconv.FormatInt(next, 10)}, nil
}

// Every file is counted once, wherever a page ends, while the log grows by any
// part, also with bytes in it that read as others.
func TestEveryTestIsCountedOnceWhereverAPageEnds(t *testing.T) {
	file := " ✓ src/a.spec.ts (3 tests) 1ms\n"
	junk := "\xff\xfe\xfd\xfc é \xff" + strings.Repeat("\xf0", 5000) + strings.Repeat("y", 9000) + "\n"
	log := "start\n" + file + junk + strings.Repeat(file, 3) + "�\n" + file + " ❯ b (2 tests | 1 failed) 1ms\n   × no\n" + junk + file + "end"
	const run, failed = 6*3 + 2, 1
	for _, lines := range []bool{true, false} {
		for _, page := range []int{testcount.MaxLine + 1, 5000, 7001, 1 << 16} {
			for _, grow := range []int{7, 601, len(log)} {
				p := &pagedLog{page: page, lines: lines}
				s := &Service{System: p}
				r := &testRead{}
				last := int64(0)
				for end := 0; end < len(log); {
					end = min(end+grow, len(log))
					p.log = log[:end]
					got, err := s.readTests(context.Background(), "x", r)
					if err != nil {
						t.Fatal(err)
					}
					c, _ := got.Count(1, nil, strings.TrimSpace)
					if c.Run < last {
						t.Fatalf("the count fell from %d to %d", last, c.Run)
					}
					last = c.Run
				}
				got, _ := s.readTests(context.Background(), "x", r)
				c, _ := got.Count(1, nil, strings.TrimSpace)
				if c.Run != run || c.Failed != failed {
					t.Errorf("pages of %d (whole lines %v), grown by %d: counted %d, %d failed", page, lines, grow, c.Run, c.Failed)
				}
			}
		}
	}
}

// One read takes a bounded number of pages, and the next one goes on.
func TestALongLogIsCountedInParts(t *testing.T) {
	file := " ✓ src/a.spec.ts (3 tests) 1ms\n"
	file += strings.Repeat("y", testcount.MaxLine) + "\n"
	p := &pagedLog{log: strings.Repeat(file, 40), page: len(file), lines: true}
	s := &Service{System: p}
	r := &testRead{}
	for _, want := range []int64{3 * testCountPages, 6 * testCountPages, 120, 120} {
		got, err := s.readTests(context.Background(), "x", r)
		if c, _ := got.Count(1, nil, strings.TrimSpace); err != nil || c.Run != want {
			t.Fatalf("counted %d, want %d (%v)", c.Run, want, err)
		}
	}
}
