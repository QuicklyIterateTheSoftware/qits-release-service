package checkout

import (
	"context"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// livePage reads the page after after of the log of the command or lease ref
// where it runs, redacted. ended says that ref has ended, so its log grows no
// more.
//
// A command's log is cut at any byte and may still grow, and the reader puts
// its pages together. So a page never ends inside what may be a bearer
// (tool.Unfinished, qits-5606): it stops before it and its Next is there. At
// the end of a log that still grows, that is held back until more is written
// or ref ends. Where a page holds nothing else, the pages behind it are read
// with it, at most maxLogPages, as far as the stored log is read from its
// start. Next is the end of what was answered, also at the log's end, where
// the step daemon names no next page: a reader that follows the log asks from
// there (qits-4008).
//
// A lease's own log has whole lines for pages, and an instant for a cursor.
func (s *Service) livePage(ctx context.Context, ref, after string, ended bool) (system.LogPage, error) {
	p, err := s.System.LogPage(ctx, ref, after)
	if err != nil {
		return p, err
	}
	from, ok := byteCursor(after)
	if !s.seekable(ref) || after != "" && !ok {
		p.Text = tool.RedactCut(p.Text)
		return p, nil
	}
	end := endOf(p, from)
	keep := tool.Unfinished(p.Text)
	if p.Truncated && keep == 0 {
		var b strings.Builder
		b.WriteString(p.Text)
		for pages := 1; p.Truncated && keep == 0 && pages < maxLogPages; pages++ {
			at := end
			if p, err = s.System.LogPage(ctx, ref, strconv.FormatInt(at, 10)); err != nil {
				return p, err
			}
			end = endOf(p, at)
			b.WriteString(p.Text)
			keep = tool.Unfinished(b.String())
			if end == at {
				break
			}
		}
		p.Text = b.String()
	}
	switch {
	case !p.Truncated && ended, p.Truncated && keep == 0:
		// Nothing follows, or no bearer is that long.
		p.Text = tool.RedactCut(p.Text)
	default:
		// What is held back is ASCII, so it is as long in the log.
		end -= int64(len(p.Text) - keep)
		p.Text = tool.Redact(p.Text[:keep])
	}
	p.Next = strconv.FormatInt(end, 10)
	return p, nil
}

// endOf is the offset at which p, a page of a command's log from the offset
// from, ends: p's own word, as a secret or an invalid byte is not as long in
// the text as in the log.
func endOf(p system.LogPage, from int64) int64 {
	for _, cursor := range []string{p.Next, p.End} {
		if end, ok := byteCursor(cursor); ok {
			return end
		}
	}
	return from + int64(len(p.Text))
}
