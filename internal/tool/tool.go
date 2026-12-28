// Package tool holds what the commands of this service's binary share when
// a release step runs them in a container (feature qits-3377): the step's
// worktree, opened so that no link reaches out of it, and the bounded read
// of one of its files.
//
// A tool command runs in a 0-MB platform step with no token, in the image
// QITS_RELEASE_TOOLS_IMAGE names. It reads the worktree's files as data:
// the volume is written by steps that run the repository's code.
package tool

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Main is a tool command: it reads its inputs from getenv and the worktree,
// writes what a person reads to stdout and stderr, and answers the step's
// exit code: 0 passed, 1 refused or unreadable, 2 a wrong environment.
type Main func(getenv func(string) string, stdout, stderr io.Writer) int

// worktreeRule is a worktree of the request's volume (the volume is
// /workspace in a step), as the step's prologue checks it too.
var worktreeRule = regexp.MustCompile(`^((?:/[A-Za-z0-9_-][A-Za-z0-9._-]*)+)/(fold|(?:src|auto|rel)/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99})$`)

// EnvNonce is the nonce the service gives a platform step; its summary line
// carries it.
const EnvNonce = "QITS_STEP_NONCE"

var nonceRule = regexp.MustCompile(`^[0-9a-f]{32}$`)

// IsNonce says whether s has a nonce's shape.
func IsNonce(s string) bool { return nonceRule.MatchString(s) }

// bearer is anything shaped like a JWT or a commissioned qits-idp token.
var bearer = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*|qits_tok_[A-Za-z0-9_-]+`)

// Redact is s with every bearer in it replaced: a log line, an error or a
// report never carries one into the store.
func Redact(s string) string { return bearer.ReplaceAllString(s, "<redacted>") }

// maxStart is how much of a text RedactStart reads: more than a name or a line
// that is kept shows, with several bearers in it.
const maxStart = 16 << 10

// cutBearer is a JWT without its end, in the InBearer characters a text ends
// with. Right behind a letter or a digit it is one only with the usual first
// words of a header (alg, typ, kid): TestKeyJson is a name.
var cutBearer = regexp.MustCompile(`(^|[._-])eyJ[A-Za-z0-9._-]*$|eyJ(?:hbGciO|0eXAiO|raWQiO)[A-Za-z0-9._-]*$`)

// RedactCut is Redact for a text that may have been cut before it came here (a
// name the step's container cut, a log whose read stopped inside a line): a
// bearer that lost its end there is replaced too (qits-5561).
func RedactCut(s string) string {
	s = Redact(s)
	before := strings.TrimRightFunc(s, InBearer)
	return before + cutBearer.ReplaceAllString(s[len(before):], "${1}<redacted>")
}

// Unfinished is where the InBearer characters that s ends with start, when what
// follows s may make them, or some of them, a bearer or a longer one; else it
// is len(s). s cut there cuts no bearer in two (qits-5606).
func Unfinished(s string) int {
	run := len(strings.TrimRightFunc(s, InBearer))
	// A bearer has at most two dots, so its start is in the last three words.
	rest, last := s[run:], ""
	for words := 0; words < 3; words++ {
		dot := strings.LastIndexByte(rest, '.')
		word := rest[dot+1:]
		if words == 0 {
			if strings.Contains(word, tokenStart) || endsInStart(word, tokenStart) || strings.Contains(word, jwtStart) || endsInStart(word, jwtStart) {
				return run
			}
		} else if i := strings.Index(word, jwtStart); i >= 0 && len(word)-i-len(jwtStart) >= minWord && (words == 1 || len(last) >= minWord) {
			return run
		}
		if dot < 0 {
			break
		}
		rest, last = rest[:dot], word
	}
	return len(s)
}

// The parts of bearer that Unfinished looks for.
const (
	jwtStart   = "eyJ"
	tokenStart = "qits_tok_"
	minWord    = 4
)

// endsInStart says whether s ends in the first characters of start.
func endsInStart(s, start string) bool {
	for n := min(len(s), len(start)); n > 0; n-- {
		if strings.HasSuffix(s, start[:n]) {
			return true
		}
	}
	return false
}

// RedactStart is Redact for a text of which only the start is kept, so that it
// is redacted before it is cut there. Of a longer text it is the first maxStart
// bytes, with "…", and a bearer cut by that bound is replaced too: a line of
// many megabytes costs no more than a short one.
func RedactStart(s string) string {
	if len(s) <= maxStart {
		return Redact(s)
	}
	return RedactCut(strings.ToValidUTF8(s[:maxStart], "")) + "…"
}

// InBearer says whether r may stand in a bearer: a text cut between two
// that may not holds no part of one.
func InBearer(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.'
}

// Bound is what a platform step writes before its summary line: its nonce
// and a space, "" when it was given none.
func Bound(getenv func(string) string) string {
	if n := getenv(EnvNonce); nonceRule.MatchString(n) {
		return n + " "
	}
	return ""
}

// stamp is the RFC 3339 time docker puts before each line of a step's log
// (qits-system's log page).
var stamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2}) `)

// BoundLines keeps the lines of log that carry nonce, without it: only
// those are the platform step's own. A line may start with docker's time,
// as qits-system's log pages have it. An empty or malformed nonce keeps
// nothing.
func BoundLines(log, nonce string) string {
	if !nonceRule.MatchString(nonce) {
		return ""
	}
	var kept []string
	for _, line := range strings.Split(log, "\n") {
		line = stamp.ReplaceAllString(strings.TrimSpace(line), "")
		if rest, ok := strings.CutPrefix(line, nonce+" "); ok {
			kept = append(kept, rest)
		}
	}
	return strings.Join(kept, "\n")
}

// IsWorktree says whether dir is a worktree of the volume.
func IsWorktree(dir string) bool {
	return worktreeRule.MatchString(dir) && filepath.Clean(dir) == dir
}

// Worktree opens the worktree QITS_WORKTREE names as an os.Root, so no link
// reaches out of it. code is not 0 when it cannot: 2 when QITS_WORKTREE is
// not a worktree of the volume, 1 when it cannot be opened. The reason is
// written to stderr.
//
// It is opened from the volume's root, the request's directory, which the
// runner makes: a worktree the repository's code swapped for a link (rel/<v>
// to another request's directory, say) cannot lead out of the volume. That
// matters in the target's preparer (qits-4249), which shows every request's
// directory and holds other requests' secret files.
func Worktree(getenv func(string) string, stderr io.Writer) (root *os.Root, code int) {
	dir := getenv("QITS_WORKTREE")
	if !IsWorktree(dir) {
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is not a worktree of the volume")
		return nil, 2
	}
	root, err := OpenWorktree(dir)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release:", err)
		return nil, 1
	}
	return root, 0
}

// OpenWorktree opens the worktree dir of the volume from the volume's root
// (Worktree).
func OpenWorktree(dir string) (*os.Root, error) {
	if !IsWorktree(dir) {
		return nil, fmt.Errorf("%s is not a worktree of the volume", dir)
	}
	m := worktreeRule.FindStringSubmatch(dir)
	vol, err := os.OpenRoot(m[1])
	if err != nil {
		return nil, fmt.Errorf("the volume cannot be opened: %w", err)
	}
	defer vol.Close()
	root, err := vol.OpenRoot(m[2])
	if err != nil {
		return nil, fmt.Errorf("the worktree cannot be opened: %w", err)
	}
	return root, nil
}

// ErrTooLarge is a file over the size a tool reads.
var ErrTooLarge = errors.New("the file is larger than this check reads")

// ReadFile reads path of root, at most max bytes. It answers nil and no
// error when the file is not there; a link out of root, a file over max
// (ErrTooLarge, which names the file, its size and max) or what is no
// regular file, a named pipe too, is an error at once (Open).
func ReadFile(root *os.Root, path string, max int64) ([]byte, error) {
	f, err := Open(root, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		size := int64(len(b))
		if info, err := f.Stat(); err == nil && info.Size() > size {
			size = info.Size()
		}
		return nil, fmt.Errorf("%s: %w (%d bytes, at most %d)", path, ErrTooLarge, size, max)
	}
	return b, nil
}

// SecretFileSuffix names the variable a runner hands a secret's file by
// (qits-3510): with secretFiles it writes QITS_TOKEN to a 0400 file on a
// tmpfs and exports only QITS_TOKEN_FILE, so the value is in no process's
// environment.
const SecretFileSuffix = "_FILE"

// maxSecret bounds what a secret's file is read for.
const maxSecret = 64 << 10

// Secret is the step's secret key: the content of the file <key>_FILE
// names, else the variable itself (a runner older than qits-3510's). A
// file that cannot be read is no secret.
func Secret(getenv func(string) string, key string) string {
	file := getenv(key + SecretFileSuffix)
	if file == "" {
		return getenv(key)
	}
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSecret))
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(b), "\r\n")
}
