package stepdaemon

import (
	"bytes"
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
// cut. While the step runs, a secret that is only half written at the log's
// end is held back.
func (d *Daemon) readLog(r *daemonproto.ReadLog) daemonproto.LogPage {
	page := daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: r.RequestID, Key: r.Key, Offset: r.Offset, Next: r.Offset}
	d.mu.Lock()
	s, ok := d.steps[r.Key]
	var secrets [][]byte
	var withheld, grows bool
	var dir string
	if ok {
		secrets, withheld, dir = s.secrets, s.withheld, s.dir
		// Asked before the size: a step's state changes once its output is all
		// in the file, so the end of a log that grows no more is its end.
		grows = s.state == daemonproto.StateRunning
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
	size, err := d.logSize(f)
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	page.Size = size
	if withheld {
		page.Error = Withheld
		return page
	}
	if r.Offset < 0 {
		page.Error = "a negative offset"
		return page
	}
	text, next, err := Page(f, r.Offset, r.Max, page.Size, secrets, grows)
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	page.Text, page.Next = text, next
	return page
}

func (d *Daemon) logSize(f *os.File) (int64, error) {
	if d.statLog != nil {
		return d.statLog(f)
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// Page is the redacted text of the bytes [offset, next) of log, and next:
// at most n = limit or PageBytes, whichever is smaller (PageBytes when limit
// ≤ 0), cut after the last whole UTF-8 character that fits, as the runner's
// Cut cuts. A page that could not advance so (an invalid byte, or a
// character cut off by the log's end) takes one byte, read as U+FFFD. An
// offset at or past size is an empty page with next = offset.
//
// grows says that more may be written to log. Its end may then be the first
// part of a secret (qits-5628), so the page ends before the longest end of the
// log that starts one, and before a character that is not whole yet. A page
// with nothing before that is empty with next = offset. The end of a log that
// grows no more is answered, read as Redacted where it is the first MinSecret
// characters or more of a secret.
func Page(log io.ReaderAt, offset int64, limit int, size int64, secrets [][]byte, grows bool) (string, int64, error) {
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
	masked := mask(window, secrets)
	if to == size {
		// A part of a secret that starts on this page is in window whole: it is
		// no longer than margin.
		part := unfinished(window, secrets)
		switch {
		case grows:
			for part < len(window) && masked[part] {
				part++ // Of another secret, which is there whole.
			}
			if part <= start || !utf8.FullRune(window[start:]) {
				return "", offset, nil
			}
			cut = min(cut, part)
		case utf8.RuneCount(window[part:]) >= MinSecret:
			for i := part; i < len(window); i++ {
				masked[i] = true
			}
		}
	}
	return redacted(window, start, cut, masked), from + int64(cut), nil
}

// unfinished is where the longest end of window begins that is the start of a
// secret, but not all of it; len(window) when there is none.
func unfinished(window []byte, secrets [][]byte) int {
	at := len(window)
	for _, s := range secrets {
		if len(s) == 0 {
			continue
		}
		for i := max(0, len(window)-len(s)+1); i < at; i++ {
			next := bytes.IndexByte(window[i:at], s[0])
			if next < 0 {
				break
			}
			if i += next; bytes.HasPrefix(s, window[i:]) {
				at = i
			}
		}
	}
	return at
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

// mask says of each byte of window whether it belongs to a secret found
// anywhere in window.
func mask(window []byte, secrets [][]byte) []bool {
	masked := make([]bool, len(window))
	for _, s := range secrets {
		if len(s) == 0 {
			continue
		}
		done := 0 // Masked for s up to here.
		for i := 0; ; i++ {
			next := bytes.Index(window[i:], s)
			if next < 0 {
				break
			}
			i += next
			for done = max(done, i); done < i+len(s); done++ {
				masked[done] = true
			}
		}
	}
	return masked
}

// redacted is window[start:end], each run of masked bytes read as Redacted, and
// every run of invalid UTF-8 as one U+FFFD (strings.ToValidUTF8, as the runner).
func redacted(window []byte, start, end int, masked []bool) string {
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
