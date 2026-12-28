package checkout

import (
	"fmt"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// What a failed step keeps of its log (qits-3944). A tail alone loses what
// matters: a Maven build prints its failure summary, then hundreds of
// lines of warnings after it. A failed step keeps its whole log up to
// maxFailedLog; past that its first failedLogHead bytes, its last
// failedLogTail bytes and, between them, every line an error marker
// matches (at most failedLogMarks bytes of them). A marker line
// (cutLine) stands where lines were left out, and the stored log reads as
// truncated whenever one is there.
const (
	maxFailedLog   = 512 << 10
	failedLogHead  = 64 << 10
	failedLogTail  = maxFailedLog - failedLogHead
	failedLogMarks = 128 << 10
)

// What every step that ended with an exit code keeps of its log
// (qits-4008), whatever its verdict: whole up to maxWholeLog; past that its
// first wholeLogHead bytes, its error lines and its last wholeLogTail bytes,
// as a failed step's is kept. The service reads at most maxLogPages pages
// from the start, so a longer log's middle is never read: its end is read
// by seeking to it (wholeLogTail of it).
const (
	maxWholeLog   = 8 << 20
	wholeLogTail  = 2 << 20
	wholeLogHead  = maxWholeLog - wholeLogTail
	wholeLogMarks = 512 << 10
)

// keepBounds are what a logKeeper keeps: the head's, the tail's and the
// error lines' bytes. The zero value is a failed step's (failedLog*).
type keepBounds struct{ head, tail, marks int }

var wholeBounds = keepBounds{head: wholeLogHead, tail: wholeLogTail, marks: wholeLogMarks}

func (b keepBounds) or() keepBounds {
	if b == (keepBounds{}) {
		return keepBounds{head: failedLogHead, tail: failedLogTail, marks: failedLogMarks}
	}
	return b
}

// errorMarks are the lines of a failed log kept wherever they sit: Maven's
// errors and its surefire summary, go test's failures, a panic, and an
// out-of-memory kill, told while the step still ran (qits-5462).
var errorMarks = regexp.MustCompile(`\[ERROR\]|Tests run:.*Failures|BUILD FAILURE|--- FAIL|FAIL\t|panic:|` + regexp.QuoteMeta(OOMKillMarker))

// cutLine is the line that stands where what is named was left out of a
// stored log.
func cutLine(what string) string { return "… [qits-release: " + what + " cut here] …" }

// cutMark matches every cutLine.
var cutMark = regexp.MustCompile(`(?m)^… \[qits-release: [^\]\n]* cut here\] …$`)

// logCut says whether a stored log had lines left out of it.
func logCut(stored string) bool { return cutMark.MatchString(stored) }

func linesCut(n int) string {
	if n == 1 {
		return cutLine("1 line")
	}
	return cutLine(fmt.Sprintf("%d lines", n))
}

// logKeeper takes a log as it is read, page by page, and keeps what a
// failed step stores of it; it holds no more than that at any time.
type logKeeper struct {
	// bounds are what it keeps; zero: a failed step's.
	bounds    keepBounds
	partial   string
	head      []string
	headBytes int
	headFull  bool
	// middle is the kept error lines and the cut lines between them, in
	// order; cutRun is the lines left out since the last of them.
	middle     []string
	marksBytes int
	cutRun     int
	tail       []string
	tailStart  int
	tailBytes  int
	// unread says the log goes on past what was read.
	unread bool
}

// write takes the next text of the log.
func (k *logKeeper) write(text string) {
	text = k.partial + text
	k.partial = ""
	for {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			break
		}
		k.add(text[:i])
		text = text[i+1:]
	}
	// A line longer than the tail is kept in pieces, so nothing held grows
	// past its bound; a piece ends where no bearer is cut in two, as text
	// redacts it (qits-5561).
	for tail := k.bounds.or().tail; len(text) > tail; {
		piece := strings.TrimRightFunc(text[:tail], tool.InBearer)
		if piece == "" {
			piece = text[:tail]
		}
		k.add(piece)
		text = text[len(piece):]
	}
	k.partial = text
}

func (k *logKeeper) add(line string) {
	if !k.headFull {
		if k.headBytes+len(line)+1 <= k.bounds.or().head {
			k.head = append(k.head, line)
			k.headBytes += len(line) + 1
			return
		}
		k.headFull = true
	}
	k.tail = append(k.tail, line)
	k.tailBytes += len(line) + 1
	for k.tailBytes > k.bounds.or().tail && len(k.tail)-k.tailStart > 1 {
		old := k.tail[k.tailStart]
		k.tail[k.tailStart] = ""
		k.tailStart++
		k.tailBytes -= len(old) + 1
		k.drop(old)
	}
	if k.tailStart > 1024 && k.tailStart > len(k.tail)/2 {
		k.tail = append([]string(nil), k.tail[k.tailStart:]...)
		k.tailStart = 0
	}
}

// drop takes a line that falls out between the head and the tail.
func (k *logKeeper) drop(line string) {
	if errorMarks.MatchString(line) && k.marksBytes+len(line)+1 <= k.bounds.or().marks {
		k.flushCut()
		k.middle = append(k.middle, line)
		k.marksBytes += len(line) + 1
		return
	}
	k.cutRun++
}

func (k *logKeeper) flushCut() {
	if k.cutRun > 0 {
		k.middle = append(k.middle, linesCut(k.cutRun))
		k.cutRun = 0
	}
}

// gap says the log goes on past what was read, at a later place: what
// the keeper holds as its tail moves into the middle (its error lines are
// kept), and line stands where the rest was left out.
func (k *logKeeper) gap(line string) {
	k.partial = ""
	for _, l := range k.tail[k.tailStart:] {
		k.drop(l)
	}
	k.tail, k.tailStart, k.tailBytes = nil, 0, 0
	k.flushCut()
	k.middle = append(k.middle, line)
	k.headFull = true
}

// text is what a failed step stores of its log, redacted and as store.Text.
func (k *logKeeper) text() string {
	k.flushCut()
	var b strings.Builder
	for _, part := range [][]string{k.head, k.middle, k.tail[k.tailStart:]} {
		for _, l := range part {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	// The read may have stopped inside this line.
	b.WriteString(tool.RedactCut(k.partial))
	if k.unread {
		if k.partial != "" {
			b.WriteByte('\n')
		}
		b.WriteString(cutLine("the rest of the log, unread,"))
		b.WriteByte('\n')
	}
	return store.Text(redact(b.String()))
}

// stepLog is a step's log as this service reads it.
type stepLog struct {
	// Tail is the newest whole lines, at most maxLogTail bytes, redacted:
	// what a summary is read from and what a detail quotes.
	Tail string
	// Cut says Tail is not the whole log.
	Cut bool
	// Kept is what a failed step stores of the log (logKeeper).
	Kept string
	// Whole is what every step that ended stores of it (qits-4008): whole
	// up to maxWholeLog (logKeeper with wholeBounds).
	Whole string
	// Tests are the tests Whole counts, before the lines that only count them
	// were left out of it, of Tail and of Kept (qits-5228).
	Tests testcount.Tally
	// GoErrors are the failed assertions that go test marked in Whole, before
	// the lines that only say so were left out as well (qits-5594).
	GoErrors failures.GoErrors
}
