package stepdaemon

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// readLog answers a ReadLog. The page is exactly the log's bytes
// [Offset, min(Offset+n, Size)), n = Max or PageBytes, whichever is smaller,
// so the next page starts there; every secret of the step is redacted, also
// one that crosses the page's edge: the log is read with a margin of the
// longest secret's length less one on each side, masked, and cut.
func (d *Daemon) readLog(r *daemonproto.ReadLog) daemonproto.LogPage {
	page := daemonproto.LogPage{Type: daemonproto.TypeLogPage, RequestID: r.RequestID, Key: r.Key, Offset: r.Offset}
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
	text, err := Page(f, r.Offset, r.Max, page.Size, secrets)
	if err != nil {
		page.Error = "the log cannot be read: " + err.Error()
		return page
	}
	page.Text = text
	return page
}

// Page is the redacted text of the bytes [offset, min(offset+n, size)) of
// log, n = limit or PageBytes, whichever is smaller (PageBytes when limit ≤ 0).
func Page(log io.ReaderAt, offset int64, limit int, size int64, secrets [][]byte) (string, error) {
	n := int64(daemonproto.PageBytes)
	if limit > 0 && int64(limit) < n {
		n = int64(limit)
	}
	if offset >= size {
		return "", nil
	}
	end := min(offset+n, size)
	margin := int64(0)
	for _, s := range secrets {
		margin = max(margin, int64(len(s))-1)
	}
	from, to := max(0, offset-margin), min(size, end+margin)
	window := make([]byte, to-from)
	if _, err := log.ReadAt(window, from); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return Redact(window, int(offset-from), int(end-from), secrets), nil
}

// Redact is window[start:end] with every byte that belongs to a secret found
// anywhere in window masked, each masked run read as Redacted.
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
	in := false
	for i := start; i < end; i++ {
		if masked[i] {
			if !in {
				b.WriteString(Redacted)
				in = true
			}
			continue
		}
		in = false
		b.WriteByte(window[i])
	}
	return b.String()
}
