package checkout_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// growingLog is a System with one command's log, paged by the step daemon's
// own Page, of which each read finds grow bytes more (0: all of it). ended says
// that the daemon knows its end.
type growingLog struct {
	system.System
	log              string
	limit, grow, has int
	secrets          [][]byte
	ended            bool
}

func (g *growingLog) Seekable(string) bool { return true }

func (g *growingLog) LogPage(_ context.Context, _, after string) (system.LogPage, error) {
	if g.has += g.grow; g.grow == 0 || g.has > len(g.log) {
		g.has = len(g.log)
	}
	var from int64
	if after != "" {
		var err error
		if from, err = strconv.ParseInt(after, 10, 64); err != nil {
			return system.LogPage{}, target.ErrBadCursor
		}
	}
	text, next, err := stepdaemon.Page(strings.NewReader(g.log[:g.has]), from, g.limit, int64(g.has), g.secrets, !g.ended)
	p := system.LogPage{Text: text, End: strconv.FormatInt(next, 10)}
	if next > from && next < int64(g.has) {
		p.Truncated, p.Next = true, p.End
	}
	return p, err
}

const (
	madeUpJWT   = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJtYWRlLXVwIn0.bWFkZS11cC1zaWduYXR1cmU"
	madeUpToken = "qits_tok_made-up-0123456789abcdef"
)

// follow reads the live log of a step from its start as a reader that follows
// it, and ends the step (end) once all of the log is there and read.
func follow(t *testing.T, f *fixture, g *growingLog, requestID string, step int64, end func()) string {
	t.Helper()
	var all strings.Builder
	after, ended := "", false
	for range 20 * (len(g.log) + 1) {
		p, err := f.s.StepLog(f.ctx, requestID, step, after)
		if err != nil || p.Source.String() != "LEASE" {
			t.Fatalf("after %q: %+v %v", after, p, err)
		}
		all.WriteString(p.Text)
		idle := !p.Truncated && p.Next == after && g.has == len(g.log)
		after = p.Next
		switch {
		case ended && !p.Truncated:
			return all.String()
		case idle && !ended:
			end()
			ended, g.ended = true, true
		}
	}
	t.Fatalf("the log has no end: %q", all.String())
	return ""
}

// qits-5606: the pages of a live log together are what is stored of it: no
// token that crosses the edge of a page, or the end of a log that still grows,
// is shown in parts, and nothing else is lost or repeated.
func TestNoTokenIsShownOverTwoPagesOfALiveLog(t *testing.T) {
	parallel(t)
	secret := "known secret"
	start := "größe " + madeUpJWT + " über\n" + secret + " x=" + madeUpToken + "\nTestKeyJson …done\nlast "
	read := func(sys system.System, limit, grow int, last string) (*growingLog, string) {
		log := start + last
		masked := tool.RedactCut(strings.ReplaceAll(log, secret, stepdaemon.Redacted))
		if want := map[bool]int{true: 2, false: 3}[last == "TestKeyJson"]; strings.Count(masked, "<redacted>") != want {
			t.Fatal(masked)
		}
		return &growingLog{System: sys, log: log, limit: limit, grow: grow, secrets: [][]byte{[]byte(secret)}}, masked
	}
	check := func(t *testing.T, got, want string) {
		t.Helper()
		// A secret over an edge is masked on both pages.
		for strings.Contains(got, stepdaemon.Redacted+stepdaemon.Redacted) {
			got = strings.ReplaceAll(got, stepdaemon.Redacted+stepdaemon.Redacted, stepdaemon.Redacted)
		}
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
	type mode struct {
		limit, grow int
		last        string
	}
	var modes []mode
	for _, m := range []mode{{}, {limit: 7}, {limit: 16}, {limit: 33}, {limit: 64}, {limit: 100}, {grow: 1}, {grow: 5}, {grow: 41}, {limit: 11, grow: 13}} {
		// A token cut by the end of the log, and a name that looks like one.
		modes = append(modes, mode{m.limit, m.grow, madeUpJWT[:30]}, mode{m.limit, m.grow, "TestKeyJson"})
	}
	t.Run("step", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.building()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
		state := func(state string) {
			if _, err := f.s.DB.Exec(f.ctx, `update release_step_run set state = $2 where id = $1`, s.ID, state); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range modes {
			t.Run(fmt.Sprintf("%d,%d,%.4s", m.limit, m.grow, m.last), func(t *testing.T) {
				state("RUNNING")
				g, want := read(f.sys, m.limit, m.grow, m.last)
				f.s.System = g
				check(t, follow(t, f, g, r.ID, s.ID, func() { state("SUCCEEDED") }), want)
			})
		}
	})
	t.Run("image", func(t *testing.T) {
		f := newImageLogs(t)
		f.builds("qits/a", buildA)
		for _, m := range modes {
			t.Run(fmt.Sprintf("%d,%d,%.4s", m.limit, m.grow, m.last), func(t *testing.T) {
				f.built(buildA, "BUILDING")
				g, want := read(f.sys, m.limit, m.grow, m.last)
				f.s.System = g
				got := follow(t, f.fixture, g, f.r.ID, f.step, func() { f.built(buildA, "BUILT") })
				got, ok := strings.CutPrefix(got, buildLine("qits/a", buildA))
				if !ok {
					t.Fatalf("%q", got)
				}
				check(t, strings.TrimPrefix(got, "qits-release: no output yet.\n"), want)
			})
		}
	})
}
