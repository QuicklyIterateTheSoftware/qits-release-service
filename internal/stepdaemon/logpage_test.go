package stepdaemon

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dp "qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// joined is text with each run of Redacted as one: a secret over a page's edge
// is masked on both pages.
func joined(text string) string {
	for strings.Contains(text, Redacted+Redacted) {
		text = strings.ReplaceAll(text, Redacted+Redacted, Redacted)
	}
	return text
}

// followed is what a reader has of log that follows it from its start in pages
// of limit bytes. Each read finds more() bytes more; the last ones find a log
// that has ended.
func followed(t *testing.T, log string, limit int, secrets [][]byte, more func() int) string {
	t.Helper()
	var all strings.Builder
	var at int64
	size, ended := 0, false
	for range 1000 {
		text, next, err := Page(strings.NewReader(log[:size]), at, limit, int64(size), secrets, !ended)
		if err != nil || next < at || next > int64(size) || (text == "") != (next == at) {
			t.Fatalf("log %q secrets %q: the page at %d of %d is %q, next %d, %v", log, secrets, at, size, text, next, err)
		}
		all.WriteString(text)
		if ended && next == int64(size) {
			return all.String()
		}
		ended = size == len(log) && next == at
		at, size = next, min(len(log), size+more())
	}
	t.Fatalf("log %q secrets %q: no end after %q", log, secrets, all.String())
	return ""
}

// qits-5628: a log that grows can end inside a secret. No page shows a part of
// it, wherever it is split, and nothing is lost or repeated.
func TestAGrowingLogShowsNoPartOfASecret(t *testing.T) {
	const pem = "-----BEGIN KEY-----\nTUFERVVQ\n-----END KEY-----\n"
	for _, c := range []struct {
		log, want string
		secrets   []string
	}{
		{"x known secret y\nkno\n", "x *** y\nkno\n", []string{"known secret"}},
		{"a\n" + pem + "b", "a\n***b", []string{pem}},
		{"ü geheimnüß€ ü", "ü *** ü", []string{"geheimnüß€"}},
		{"1 abcdefgh 2 abcdefghijkl 3 abcdefghij 4", "1 *** 2 *** 3 ***ij 4", []string{"abcdefgh", "efghijkl", "abcdefghijkl"}},
		{"-aaaaaaaaa-", "-***-", []string{"aaaaaa"}},
	} {
		var secrets [][]byte
		for _, s := range c.secrets {
			secrets = append(secrets, []byte(s))
		}
		for _, limit := range []int{0, 4, 7} {
			for split := range len(c.log) + 1 {
				writes := []int{split, len(c.log) - split}
				got := followed(t, c.log, limit, secrets, func() int {
					// The second write comes once the first was read.
					if len(writes) == 0 {
						return 0
					}
					n := writes[0]
					writes = writes[1:]
					return n
				})
				if joined(got) != c.want {
					t.Errorf("pages of %d, split at %d: %q, want %q", limit, split, got, c.want)
				}
			}
			if got := followed(t, c.log, limit, secrets, func() int { return 1 }); joined(got) != c.want {
				t.Errorf("pages of %d, byte for byte: %q, want %q", limit, got, c.want)
			}
		}
	}
}

// The same with logs made at random, dense with whole and half secrets that
// overlap and hold newlines and characters of two bytes.
func TestAGrowingLogReadsAsTheWholeOne(t *testing.T) {
	r := rand.New(rand.NewSource(5628))
	letters, others := []rune("abé\n"), []string{"a", "b", "é", "\n", "x", "ab"}
	for range 10000 {
		var secrets [][]byte
		for range 1 + r.Intn(3) {
			s := make([]rune, MinSecret+r.Intn(8))
			for i := range s {
				s[i] = letters[r.Intn(len(letters))]
			}
			secrets = append(secrets, []byte(string(s)))
		}
		var b strings.Builder
		for range r.Intn(8) {
			switch s := secrets[r.Intn(len(secrets))]; r.Intn(4) {
			case 0, 1:
				b.Write(s)
			case 2:
				b.WriteString(string([]rune(string(s))[:r.Intn(MinSecret)]))
			default:
				b.WriteString(others[r.Intn(len(others))])
			}
		}
		log, limit := b.String(), []int{0, 4, 5, 9, 17}[r.Intn(5)]
		want := wholeLog(log, secrets)
		if got := followed(t, log, limit, secrets, func() int { return r.Intn(9) }); joined(got) != joined(want) {
			t.Fatalf("log %q secrets %q pages of %d:\ngot  %q\nwant %q", log, secrets, limit, got, want)
		}
	}
}

// wholeLog is log as it reads once it ended, worked out byte by byte.
func wholeLog(log string, secrets [][]byte) string {
	hidden := make([]bool, len(log))
	hide := func(from, to int) {
		for i := from; i < to; i++ {
			hidden[i] = true
		}
	}
	for i := range log {
		for _, s := range secrets {
			if strings.HasPrefix(log[i:], string(s)) {
				hide(i, i+len(s))
			} else if strings.HasPrefix(string(s), log[i:]) && len([]rune(log[i:])) >= MinSecret {
				hide(i, len(log))
			}
		}
	}
	var b strings.Builder
	for i := range len(log) {
		if !hidden[i] {
			b.WriteByte(log[i])
		} else if i == 0 || !hidden[i-1] {
			b.WriteString(Redacted)
		}
	}
	return b.String()
}

func TestTheEndOfALogInsideASecret(t *testing.T) {
	secrets := [][]byte{[]byte("known secret"), []byte("gehéimnis"), []byte("secret door")}
	for _, c := range []struct {
		log         string
		offset      int64
		grows       bool
		text        string
		next, limit int64
	}{
		{"x known se", 0, true, "x ", 2, 0},
		{"x known se", 2, true, "", 2, 0},
		{"x known se", 2, false, "***", 10, 0},
		{"x known se", 0, false, "x ***", 10, 0},
		{"x known se", 0, false, "x ***", 5, 5},
		{"x known se", 0, true, "x ", 2, 5},
		{"known known", 0, false, "known known", 11, 0}, // five characters
		{"known known ", 0, false, "known ***", 12, 0},  // six, and only at the end
		{"known known ", 0, true, "known ", 6, 0},
		{"x known secret", 0, true, "x ***", 14, 0}, // whole, and its end starts another
		{"x known secret d", 0, true, "x ***", 14, 0},
		{"x k", 0, true, "x ", 2, 0},
		{"x k", 2, false, "k", 3, 0},
		{"gehéi", 0, false, "gehéi", 6, 0}, // six bytes, five characters
		{"gehéim", 0, false, "***", 7, 0},
		{"geh\xc3", 0, true, "", 0, 0},
		{"ab\xe2\x82", 0, true, "ab", 2, 0}, // a character half written
		{"ab\xe2\x82", 2, true, "", 2, 0},
		{"ab\xe2\x82", 2, false, "\uFFFD", 3, 0},
		{"ab\xff", 2, true, "\uFFFD", 3, 0}, // no start of a character
	} {
		text, next, err := Page(strings.NewReader(c.log), c.offset, int(c.limit), int64(len(c.log)), secrets, c.grows)
		if err != nil || text != c.text || next != c.next {
			t.Errorf("%q from %d, grows %v: %q, %d, %v; want %q, %d", c.log, c.offset, c.grows, text, next, err, c.text, c.next)
		}
	}
}

// The daemon holds the end back while the step runs and answers it once the
// step ended, from the same next.
func TestAHeldBackEndComesOnceTheStepEnded(t *testing.T) {
	dr := newDoor(t)
	d := testDaemon(t, dr.url())
	serve(t, d)
	p, _ := dr.accept(t)
	gate := filepath.Join(t.TempDir(), "go")
	r := run("step-12-1", `printf 'x %s' "${API_TOKEN%-1}"; until [ -e '`+gate+`' ]; do sleep 0.02; done`)
	r.Env = map[string]string{"API_TOKEN": "tok-secret-1"}
	p.send(t, r)
	until[dp.Started](t, p, "step-12-1")
	ask := func(offset int64) *dp.LogPage {
		p.send(t, readLog("step-12-1", offset))
		return until[dp.LogPage](t, p, "step-12-1")
	}
	page := ask(0)
	for end := time.Now().Add(10 * time.Second); page.Size < 12 && time.Now().Before(end); page = ask(0) {
		time.Sleep(10 * time.Millisecond)
	}
	if page.Text != "x " || page.Next != 2 || page.Size != 12 {
		t.Fatalf("while it runs: %#v", page)
	}
	if page = ask(2); page.Text != "" || page.Next != 2 || page.Size != 12 {
		t.Fatalf("asked again: %#v", page)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until[dp.Exited](t, p, "step-12-1")
	if page = ask(2); page.Text != Redacted || page.Next != 12 {
		t.Fatalf("once it ended: %#v", page)
	}
}

// qits-5665: readLog reads the step's state before the log's size. If the step
// finishes writing and exits right as the log is statted, the page built from
// the pre-final size still treats the log as growing so neither a partial
// secret under MinSecret runes nor a split multi-byte UTF-8 character leaks.
func TestReadLogTakesStepStateBeforeLogSize(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initial, rest string
		secrets       [][]byte
		offset        int64
		firstText     string
		firstNext     int64
		followText    string
	}{
		{
			name:       "partial secret",
			initial:    "x tok-s",
			rest:       "ecret-1",
			secrets:    [][]byte{[]byte("tok-secret-1")},
			offset:     0,
			firstText:  "x ",
			firstNext:  2,
			followText: Redacted,
		},
		{
			name:       "split rune",
			initial:    "ab\xe2\x82",
			rest:       "\xac",
			offset:     2,
			firstText:  "",
			firstNext:  2,
			followText: "€",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, fileLog)
			if err := os.WriteFile(logPath, []byte(tc.initial), 0o600); err != nil {
				t.Fatal(err)
			}
			const key = "step-5665"
			s := &step{
				key:     key,
				dir:     dir,
				state:   dp.StateRunning,
				secrets: tc.secrets,
			}
			d := New("", "")
			d.steps[key] = s
			hooked := false
			d.statLog = func(f *os.File) (int64, error) {
				fi, err := f.Stat()
				if err != nil {
					return 0, err
				}
				size := fi.Size()
				if !hooked {
					hooked = true
					af, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
					if err != nil {
						return 0, err
					}
					_, werr := af.WriteString(tc.rest)
					cerr := af.Close()
					if werr != nil {
						return 0, werr
					}
					if cerr != nil {
						return 0, cerr
					}
					d.mu.Lock()
					s.state = dp.StateExited
					d.mu.Unlock()
				}
				return size, nil
			}

			req := readLog(key, tc.offset)
			first := d.readLog(&req)
			if first.Error != "" || first.Missing {
				t.Fatalf("first page failed: %#v", first)
			}
			if !hooked {
				t.Fatal("statLog hook did not run")
			}
			wantPreSize := int64(len(tc.initial))
			if first.Text != tc.firstText || first.Next != tc.firstNext || first.Size != wantPreSize {
				t.Fatalf("first page: text=%q next=%d size=%d; want text=%q next=%d size=%d",
					first.Text, first.Next, first.Size, tc.firstText, tc.firstNext, wantPreSize)
			}

			req = readLog(key, first.Next)
			follow := d.readLog(&req)
			if follow.Error != "" || follow.Missing {
				t.Fatalf("follow-up page failed: %#v", follow)
			}
			wantFinalSize := int64(len(tc.initial) + len(tc.rest))
			if follow.Text != tc.followText || follow.Next != wantFinalSize || follow.Size != wantFinalSize {
				t.Fatalf("follow-up page: text=%q next=%d size=%d; want text=%q next=%d size=%d",
					follow.Text, follow.Next, follow.Size, tc.followText, wantFinalSize, wantFinalSize)
			}
		})
	}
}

// A page of a large log with many long secrets, the worst ones for a search:
// all alike, and the log full of their first bytes.
func BenchmarkPage(b *testing.B) {
	line := bytes.Repeat([]byte("a"), 4000)
	var secrets [][]byte
	for i := range 50 {
		secrets = append(secrets, append(bytes.Clone(line), byte('b'+i%20)))
	}
	log := bytes.Repeat([]byte("a"), dp.PageBytes)
	b.SetBytes(int64(len(log)))
	for b.Loop() {
		if _, _, err := Page(bytes.NewReader(log), 0, 0, int64(len(log)), secrets, true); err != nil {
			b.Fatal(err)
		}
	}
}
