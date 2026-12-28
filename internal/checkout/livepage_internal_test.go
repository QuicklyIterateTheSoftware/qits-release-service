package checkout

import (
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// commandLog is a System with one command's log, of which has bytes are there,
// paged by the step daemon's own Page. It counts the reads.
type commandLog struct {
	system.System
	log        string
	has, limit int
	grows      bool
	secrets    [][]byte
	reads      int
}

func (g *commandLog) Seekable(string) bool { return true }

func (g *commandLog) LogPage(_ context.Context, _, after string) (system.LogPage, error) {
	g.reads++
	from, _ := strconv.ParseInt(after, 10, 64)
	text, next, err := stepdaemon.Page(strings.NewReader(g.log[:g.has]), from, g.limit, int64(g.has), g.secrets, g.grows)
	p := system.LogPage{Text: text, End: strconv.FormatInt(next, 10)}
	if next > from && next < int64(g.has) {
		p.Truncated, p.Next = true, p.End
	}
	return p, err
}

func (g *commandLog) page(t *testing.T, after string) system.LogPage {
	t.Helper()
	p, err := (&Service{System: g}).livePage(context.Background(), "a", after, !g.grows)
	if err != nil {
		t.Fatal(err)
	}
	if p.Truncated && (p.Next == after || p.Next == "0") {
		t.Fatalf("a reader at %q would ask again at once, without end: %+v", after, p)
	}
	return p
}

// live follows log in pages of limit bytes: its first has bytes, then the rest,
// then its end.
func live(t *testing.T, log string, limit, has int) string {
	t.Helper()
	g := &commandLog{log: log, limit: limit, has: has, grows: true}
	var b strings.Builder
	after := ""
	for range 4*len(log) + 10 {
		p := g.page(t, after)
		b.WriteString(p.Text)
		after = p.Next
		switch {
		case p.Truncated:
		case !g.grows:
			return b.String()
		case g.has < len(log):
			g.has = len(log)
		default:
			g.grows = false
		}
	}
	t.Fatalf("no end of %.200q", log)
	return ""
}

func readWhole(t *testing.T, sys system.System) stepLog {
	t.Helper()
	got, err := (&Service{System: sys}).readLog(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const (
	shortJWT = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJtYWRlLXVwIn0.bWFkZS11cC1zaWduYXR1cmU"
	otherJWT = "eyJraWQiOiJ4In0.eyJwYXlsb2FkIjoiMiJ9.c2lnMg"
)

// A cursor made by hand inside a token shows none of it, and one that is not
// inside a word loses nothing (qits-5633).
func TestAPageFromInsideATokenShowsNoneOfIt(t *testing.T) {
	for _, token := range []string{shortJWT, "qits_tok_made-up-0123456789"} {
		log := "a line\nx=" + token + " end\n"
		start := strings.Index(log, token)
		for at := start + 1; at < start+len(token); at++ {
			g := &commandLog{log: log, has: len(log), grows: true}
			if p := g.page(t, strconv.Itoa(at)); p.Text != " end\n" || p.Next != strconv.Itoa(len(log)) {
				t.Errorf("%d bytes into %.12q: %+v", at-start, token, p)
			}
			// The rest of it is not there yet.
			g.has = start + len(token)
			if p := g.page(t, strconv.Itoa(at)); p.Text != "" || p.Truncated {
				t.Errorf("%d bytes into %.12q, unfinished: %+v", at-start, token, p)
			}
		}
	}
	secret := "known secret"
	for before, want := range map[string]string{"a ": "b c", "é": "b c", secret: "b c", "*": "b c", "a..": "b c", "a...": "b c", "a": " c", "a.": " c"} {
		g := &commandLog{log: before + "b c\n", secrets: [][]byte{[]byte(secret)}, grows: true}
		g.has = len(g.log)
		if p := g.page(t, strconv.Itoa(len(before))); p.Text != want+"\n" {
			t.Errorf("behind %q: %q, want %q", before, p.Text, want)
		}
	}
	// The first byte of a character, or the start of a secret, ends what can be
	// read now: the page has no next one, so a reader waits (page checks it).
	for _, end := range []string{"\xc3", "known se"} {
		log := "a line\n" + end
		g := &commandLog{log: log, has: len(log), secrets: [][]byte{[]byte(secret)}, grows: true}
		if p := g.page(t, "7"); p.Text != "" || p.Truncated || p.Next != "7" {
			t.Errorf("before %q: %+v", end, p)
		}
	}
	// Once the log has ended, its cut-off last character is still answered.
	g := &commandLog{log: "a line\n\xc3", has: 8}
	if p := g.page(t, "7"); p.Text != "\uFFFD" || p.Truncated || p.Next != "8" {
		t.Errorf("a log that ended inside a character: %+v", p)
	}
}

// A token longer than what a keeper holds is redacted in all that is kept, and
// in the live log; the text around it stays (qits-5633).
func TestAVeryLongTokenIsRedactedWhereverItIsKept(t *testing.T) {
	const unit = "eyJ1"
	for _, kib := range []int{255, 300, 700, 1100, 2000, 3072} {
		long := strings.Repeat(unit, kib<<10/len(unit))
		for shape, token := range map[string]string{"jwt": "eyJhbGciOiJub25lIn0." + long + ".c2ln", "token": "qits_tok_" + long} {
			sys := seekLog{log: "start\nx=" + token + " end\nthe last line\n"}
			got := readWhole(t, sys)
			image, err := readImageLog(context.Background(), sys, "a")
			if err != nil {
				t.Fatal(err)
			}
			last, err := lastLogLines(context.Background(), sys, "a", 10)
			if err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"whole": got.Whole, "kept": got.Kept, "tail": got.Tail, "image": image, "last lines": last, "live": live(t, sys.log, 0, len(sys.log))} {
				if strings.Contains(text, unit) || !strings.HasSuffix(strings.TrimSuffix(text, "\n"), "the last line") {
					t.Errorf("%d KiB %s, %s: %d bytes, %d units, ending %q", kib, shape, where, len(text), strings.Count(text, unit), text[max(0, len(text)-40):])
				}
				// Past their bounds these two seek to the end, and lose the line there.
				sought := where == "last lines" || where == "image" && kib > (imageLogHead+imageLogTail)>>10
				if !sought && text != "start\nx=<redacted> end\nthe last line\n" {
					t.Errorf("%d KiB %s, %s: %d bytes, %.60q", kib, shape, where, len(text), text)
				}
			}
		}
	}
}

// A JWT glued to a token is redacted with it, live and stored (qits-5633).
func TestGluedTokensAreRedactedInBothLogs(t *testing.T) {
	for _, glued := range []string{shortJWT + otherJWT, "qits_tok_abc" + otherJWT, shortJWT + "-" + otherJWT, shortJWT + "." + otherJWT, shortJWT + otherJWT + shortJWT} {
		for _, end := range []string{"", ".", "..", "\n", " word\n"} {
			log := "last " + glued + end
			want := tool.RedactCut(log)
			for _, part := range []string{"eyJ", "bWFk", "c2ln"} {
				if strings.Contains(want, part) {
					t.Fatalf("%q", want)
				}
			}
			if got := readWhole(t, seekLog{log: log}).Whole; strings.TrimSuffix(got, "\n") != strings.TrimSuffix(want, "\n") {
				t.Errorf("stored %q, want %q", got, want)
			}
			for n := range len(log) + 1 {
				if got := live(t, log, 0, n); got != want {
					t.Errorf("live, cut at %d: %q, want %q", n, got, want)
				}
				if got := live(t, log, n+4, len(log)); got != want {
					t.Errorf("live, pages of %d: %q, want %q", n+4, got, want)
				}
			}
		}
	}
}

// Whatever a log holds, its live pages together are its stored redaction.
func TestTheLivePagesTogetherAreTheStoredLog(t *testing.T) {
	parts := []string{"eyJhbGci", ".", ".", "eyJzdWIi", "c2lnbmF0", "qits_tok_abcd", " ", "\n", "..", "é", "*", "***", "e", "-", "TestKeyJson", "word "}
	r := rand.New(rand.NewPCG(5633, 1))
	for range 1500 {
		var b strings.Builder
		for range 1 + r.IntN(12) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		log := b.String()
		want := tool.RedactCut(log)
		if got := live(t, log, 4+r.IntN(30), r.IntN(len(log)+1)); got != want {
			t.Fatalf("%q: %q, want %q", log, got, want)
		}
	}
	// A log of ordinary lines takes one read for each page (qits-5633).
	log := strings.Repeat("an ordinary line of a log, 0123456789\n", 2<<20/38)
	g := &commandLog{log: log, has: len(log)}
	after, pages, size := "", 0, 0
	for more := true; more; pages++ {
		p := g.page(t, after)
		after, more = p.Next, p.Truncated
		size += len(p.Text)
	}
	// Each page but the first has a byte less, and is cut before a word.
	if size != len(log) || pages != g.reads || pages > len(log)/logPageBytes+2 {
		t.Errorf("%d of %d bytes in %d pages by %d reads", size, len(log), pages, g.reads)
	}
}
