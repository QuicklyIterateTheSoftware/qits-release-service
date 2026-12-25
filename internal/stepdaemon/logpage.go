package stepdaemon

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// readLog answers a ReadLog: a page that ends on a whole UTF-8 character
// (Page), and Next, where the next page starts. Every secret of the step is
// redacted, also one that crosses the page's edge: the log is read with a
// margin of the longest secret's length less one on each side, masked, and
// cut.
func (d *Daemon) readLog(r *daemonproto.ReadLog) daemonproto.LogPage {
	page := daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: r.RequestID, Key: r.Key, Offset: r.Offset, Next: r.Offset}
	d.mu.Lock()
	s, ok := d.steps[r.Key]
	var secrets [][]byte
	var withheld bool
	var dir string
	if ok {
		secrets, withheld, dir = s.secrets, s.withheld, s.dir
		ok = !s.forgotten
	}
	d.mu.Unlock()
	if !ok {
		page.Missing = true
		return page
	}
	f, err := os.Open(filepath.Join(dir, fileLog))
	if errors.Is(err, fs.ErrNotExist) {
		page.Missing = true
		return page
	}
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	page.Size = fi.Size()
	if withheld {
		page.Error = Withheld
		return page
	}
	if r.Offset < 0 {
		page.Error = "a negative offset"
		return page
	}
	text, next, err := Page(f, r.Offset, r.Max, page.Size, secrets)
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	page.Text, page.Next = text, next
	return page
}

// Page is the redacted text of the bytes [offset, next) of log, and next:
// at most n = limit or PageBytes, whichever is smaller (PageBytes when limit
// ≤ 0), cut after the last whole UTF-8 character that fits, as the runner's
// Cut cuts. A page that could not advance so (an invalid byte, or a
// character cut off by the log's end) takes one byte, read as U+FFFD. An
// offset at or past size is an empty page with next = offset.
func Page(log io.ReaderAt, offset int64, limit int, size int64, secrets [][]byte) (string, int64, error) {
	n := int64(daemonproto.PageBytes)
	if limit > 0 && int64(limit) < n {
		n = int64(limit)
	}
	if offset >= size {
		return "", offset, nil
	}
	end := min(offset+n, size)
	margin := int64(utf8.UTFMax - 1)
	for _, s := range secrets {
		margin = max(margin, int64(len(s))-1)
	}
	from, to := max(0, offset-margin), min(size, end+margin)
	window := make([]byte, to-from)
	if _, err := log.ReadAt(window, from); err != nil && !errors.Is(err, io.EOF) {
		return "", offset, err
	}
	start := int(offset - from)
	cut := Cut(window, start, int(end-from))
	return Redact(window, start, cut, secrets), from + int64(cut), nil
}

// Cut is where a page of window from start, at most to end, ends: after the
// last whole UTF-8 character that fits (an invalid byte is a character of
// its own, read as U+FFFD). A character that window holds only the start of
// does not fit. A page that would be empty takes one byte.
func Cut(window []byte, start, end int) int {
	i := start
	for i < end {
		if !utf8.FullRune(window[i:]) {
			break
		}
		_, sz := utf8.DecodeRune(window[i:])
		if i+sz > end {
			break
		}
		i += sz
	}
	if i == start && start < end {
		i = start + 1
	}
	return i
}

// Redact is window[start:end] with every byte that belongs to a secret found
// anywhere in window masked, each masked run read as Redacted, and every run
// of invalid UTF-8 read as one U+FFFD (strings.ToValidUTF8, as the runner).
func Redact(window []byte, start, end int, secrets [][]byte) string {
	masked := make([]bool, len(window))
	for _, s := range secrets {
		if len(s) == 0 {
			continue
		}
		for i := 0; i+len(s) <= len(window); i++ {
			if string(window[i:i+len(s)]) == string(s) {
				for j := i; j < i+len(s); j++ {
					masked[j] = true
				}
			}
		}
	}
	var b strings.Builder
	plain := start
	flush := func(to int) { b.WriteString(strings.ToValidUTF8(string(window[plain:to]), "\uFFFD")) }
	for i := start; i < end; i++ {
		if !masked[i] {
			continue
		}
		flush(i)
		if i == start || !masked[i-1] {
			b.WriteString(Redacted)
		}
		plain = i + 1
	}
	flush(end)
	return b.String()
}
