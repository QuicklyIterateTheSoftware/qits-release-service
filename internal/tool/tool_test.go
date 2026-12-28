package tool

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Worktree opens only a worktree of the volume, by a clean path; ReadFile
// reads a file of it within a bound, and refuses a link out, a directory
// and a file over the bound. A missing file is no error.
func TestWorktreeAndReadFile(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	if err := os.MkdirAll(filepath.Join(fold, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, s := range map[string]string{filepath.Join(fold, "a.txt"): "abc", filepath.Join(volume, "secret"): "s"} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(volume, "secret"), filepath.Join(fold, "out")); err != nil {
		t.Fatal(err)
	}
	open := func(dir string) (int, string) {
		var errs bytes.Buffer
		root, code := Worktree(func(string) string { return dir }, &errs)
		if root != nil {
			root.Close()
		}
		return code, errs.String()
	}
	for _, bad := range []string{"", "fold", volume + "/other", volume + "/x/../fold", volume + "/src/.hidden"} {
		if code, errs := open(bad); code != 2 || !strings.Contains(errs, "not a worktree") {
			t.Fatalf("%q: %d %q", bad, code, errs)
		}
	}
	if code, errs := open(volume + "/auto/gone"); code != 1 || !strings.Contains(errs, "cannot be opened") {
		t.Fatalf("%d %q", code, errs)
	}
	root, code := Worktree(func(string) string { return fold }, &bytes.Buffer{})
	if code != 0 {
		t.Fatal(code)
	}
	defer root.Close()
	if b, err := ReadFile(root, "a.txt", 3); err != nil || string(b) != "abc" {
		t.Fatalf("%q %v", b, err)
	}
	if b, err := ReadFile(root, "none.txt", 3); err != nil || b != nil {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := ReadFile(root, "a.txt", 2); !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "a.txt: ") || !strings.Contains(err.Error(), " bytes, at most 2)") {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "dir", 2); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "out", 10); err == nil {
		t.Fatal("a link out of the worktree was read")
	}
}

// Secret reads a secret from the file <key>_FILE names (qits-3510), else
// from the variable; an unreadable file is no secret.
func TestSecret(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "QITS_TOKEN")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"QITS_TOKEN": "from-env", "QITS_TOKEN_FILE": file}
	getenv := func(k string) string { return env[k] }
	if got := Secret(getenv, "QITS_TOKEN"); got != "from-file" {
		t.Fatalf("%q", got)
	}
	env["QITS_TOKEN_FILE"] = ""
	if got := Secret(getenv, "QITS_TOKEN"); got != "from-env" {
		t.Fatalf("%q", got)
	}
	env["QITS_TOKEN_FILE"] = filepath.Join(dir, "gone")
	if got := Secret(getenv, "QITS_TOKEN"); got != "" {
		t.Fatalf("%q", got)
	}
}

// A worktree the repository's code swapped for a link out of the request's
// volume is not opened (qits-4249): in the preparer, which shows every
// request's directory, it would read another request's files. A link that
// stays in the volume is the request's own and opens.
func TestWorktreeOpensNoLinkOutOfTheVolume(t *testing.T) {
	base := t.TempDir()
	volume, other := filepath.Join(base, "rel-a"), filepath.Join(base, "rel-b")
	for _, d := range []string{filepath.Join(volume, "fold"), filepath.Join(volume, "rel"), filepath.Join(other, "rel", "1.0")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "rel", "1.0", "token"), []byte("t"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "rel", "1.0"), filepath.Join(volume, "rel", "1.0")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../fold", filepath.Join(volume, "rel", "2.0")); err != nil {
		t.Fatal(err)
	}
	var errs bytes.Buffer
	if root, code := Worktree(func(string) string { return filepath.Join(volume, "rel", "1.0") }, &errs); code != 1 || root != nil ||
		!strings.Contains(errs.String(), "cannot be opened") {
		t.Fatalf("a link out of the volume: %d %q", code, errs.String())
	}
	root, code := Worktree(func(string) string { return filepath.Join(volume, "rel", "2.0") }, &bytes.Buffer{})
	if code != 0 {
		t.Fatalf("a link in the volume: %d", code)
	}
	root.Close()
}

// The start of a text is redacted before it is cut, a bearer at the bound too,
// and a huge text costs no more than its start.
func TestRedactStart(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	if got := RedactStart("a " + jwt + " b"); got != "a <redacted> b" {
		t.Fatalf("%q", got)
	}
	for _, before := range []int{20, 100, len(jwt) - 10} {
		start := strings.Repeat("é", (maxStart-before)/2-1) + "  "
		if got := RedactStart(start + jwt + strings.Repeat(" x", 1<<20)); got != start+"<redacted>…" {
			t.Fatalf("cut %d bytes into the bearer: it ends %q", before, got[len(start):])
		}
	}
}

// A bearer that lost its end with the end of the text goes; a word that only
// looks like the start of one stays (qits-5561).
func TestRedactCut(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	for n := len("eyJ"); n <= len(jwt); n++ {
		for _, before := range []string{"", "é ", "a/", "token=", "a.b-", jwt + " "} {
			if got, want := RedactCut(before+jwt[:n]), Redact(before)+"<redacted>"; got != want {
				t.Fatalf("%d bytes of it after %q: %q", n, before, got)
			}
		}
	}
	real := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIi"
	if got := RedactCut("\x1b[31m" + real); got != "\x1b[31m<redacted>" {
		t.Errorf("behind a colour: %q", got)
	}
	for _, s := range []string{"", "a line\n", "TestKeyJson", "TestMonkeyJ", "p TestA/KeyJar.go", "eyJ of a word", strings.Repeat("x", 300)} {
		if got := RedactCut(s); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

// Cut where Settled says, a text and what follows it are redacted as the
// whole is, wherever the edge is (qits-5606).
func TestSettledCutsNoBearer(t *testing.T) {
	parts := []string{"eyJ", "e", "y", "J", "qits_tok_", "qits_", "q", "tok_", ".", ".", ".", "abcd", "a", "-", "_", " ", "\n", "é"}
	rnd := rand.New(rand.NewPCG(5606, 1))
	bearers := 0
	for range 20000 {
		var b strings.Builder
		for range 1 + rnd.IntN(14) {
			b.WriteString(parts[rnd.IntN(len(parts))])
		}
		s := b.String()
		if Redact(s) != s {
			bearers++
		}
		for edge := range len(s) + 1 {
			cut := Settled(s[:edge])
			if got, want := Redact(s[:cut])+Redact(s[cut:]), Redact(s); got != want {
				t.Fatalf("%q at %d, cut at %d: %q, want %q", s, edge, cut, got, want)
			}
		}
	}
	if bearers < 1000 {
		t.Fatalf("only %d texts had a bearer", bearers)
	}
	// Only the last word is held back, and not what stands before "..".
	for s, want := range map[string]int{"": 0, "a line\n": 7, "......": 6, "Downloading...": 14, "ok pkg/a": 7, "TestKeyJson": 0, "a..b.c": 3, "é50.": 2} {
		if got := Settled(s); got != want {
			t.Errorf("%q is cut at %d, want %d", s, got, want)
		}
	}
}

// The JWTs glued to a token go with it, and only they (qits-5633).
func TestRedactTakesGluedTokens(t *testing.T) {
	const jwt, other = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJtYWRlIn0.bWFkZS11cA", "eyJraWQiOiJ4In0.eyJwYXkiOiIyIn0.c2lnMg"
	for s, want := range map[string]string{
		jwt + other:                             "<redacted>",
		jwt + "-" + other + jwt + " x":          "<redacted> x",
		"qits_tok_abc" + other + "\n":           "<redacted>\n",
		"qits_tok_" + other:                     "<redacted>",
		jwt + "." + other:                       "<redacted>.<redacted>",
		jwt + ".." + other:                      "<redacted>..<redacted>",
		jwt + ".x":                              "<redacted>.x",
		jwt + ".TestKeyJson":                    "<redacted>.TestKeyJson",
		"eyJhbGciOiJub25lIn0.eyJzdWIiOiJ9. end": "<redacted> end",
	} {
		if got := Redact(s); got != want {
			t.Errorf("%q became %q, want %q", s, got, want)
		}
	}
}

// Pages answers a log in pages as Redact does the whole, wherever they end,
// and leaves out a word of MaxWord bytes, up to its end or a "..".
func TestPages(t *testing.T) {
	read := func(p Pages, size int, s string) string {
		var b strings.Builder
		for ; len(s) > size; s = s[size:] {
			b.WriteString(p.Next(s[:size]))
		}
		return b.String() + p.Next(s) + p.End()
	}
	const jwt = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJtYWRlIn0.bWFkZS11cA"
	s := "a é..." + jwt + jwt + "\nqits_tok_abc..x TestKeyJson " + jwt[:25]
	for size := 1; size <= len(s); size++ {
		if got, want := read(Pages{}, size, s), RedactCut(s); got != want {
			t.Errorf("pages of %d: %q, want %q", size, got, want)
		}
	}
	long := strings.Repeat("w", MaxWord)
	for size := MaxWord - 4; size <= MaxWord; size++ {
		for s, want := range map[string]string{
			"a " + long[1:] + " b":         "a " + long[1:] + " b",
			"a " + long + " b":             "a <redacted> b",
			"a " + long + long + ".b.\nb":  "a <redacted>\nb",
			"a " + long + long + "..b":     "a <redacted>b",
			"a " + long + ".c" + long[4:]:  "a <redacted>",
			long + "..." + jwt + " b":      "<redacted>.<redacted> b",
			strings.Repeat(".", 2*MaxWord): strings.Repeat(".", 2*MaxWord),
		} {
			if got := read(Pages{}, size, s); got != want {
				t.Errorf("pages of %d: %d bytes %.30q, want %d %.30q", size, len(got), got, len(want), want)
			}
		}
	}
	for _, c := range []struct{ before, s, want string }{{"a", "b.c d", " d"}, {"a", "b..c", "c"}, {".", ".c d", "c d"}, {"a", " d", " d"}} {
		for size := 1; size <= len(c.s); size++ {
			if got := read(PagesInside(c.before), size, c.s); got != c.want {
				t.Errorf("behind %q, %q in pages of %d: %q, want %q", c.before, c.s, size, got, c.want)
			}
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	for name, s := range map[string]string{
		"lines":  strings.Repeat("an ordinary line of a log, 0123456789\n", 4<<20/38),
		"word":   strings.Repeat("w", 4<<20),
		"starts": strings.Repeat("eyJabcd.", 4<<20/8),
		"glued":  strings.Repeat("eyJabcd.abcd.eyJ", 4<<20/16),
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			for b.Loop() {
				Redact(s)
			}
		})
	}
}
