package checkout

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// livePage reads the page after after of the log of the command or lease ref
// where it runs, redacted. ended says that ref has ended, so its log grows no
// more.
//
// A command's log is cut at any byte and may still grow, and the reader puts
// its pages together. So a page never ends inside a word (tool.Settled,
// qits-5606): it stops before it and its Next is there. At the end of a log
// that still grows, the last word is held back until something follows it or
// ref ends. Where a page holds nothing else, the ones behind it are read with
// it, until the word ends or has tool.MaxWord bytes: a page or two. The pages
// together are what is stored of the log (readLog), as tool.Pages redacts both.
// Next is the end of what was answered, also at the log's end, where the step
// daemon names no next page: a reader that follows the log asks from there
// (qits-4008).
//
// So a cursor inside a word is one made by hand, or inside a word of
// tool.MaxWord bytes: the page starts behind that word, as it may be a bearer
// (qits-5633).
//
// A lease's own log has whole lines for pages, and an instant for a cursor.
func (s *Service) livePage(ctx context.Context, ref, after string, ended bool) (system.LogPage, error) {
	from, ok := byteCursor(after)
	if !s.seekable(ref) || after != "" && !ok {
		p, err := s.System.LogPage(ctx, ref, after)
		if err != nil {
			return p, err
		}
		p.Text = tool.RedactCut(p.Text)
		return p, nil
	}
	p, pages, err := s.pageBehind(ctx, ref, from)
	if err != nil {
		return p, err
	}
	end := endOf(p, from)
	text := pages.Next(p.Text)
	for p.Truncated && text == "" && pages.Held() > 0 {
		at := end
		if p, err = s.pageAt(ctx, ref, at); err != nil {
			return p, err
		}
		if end = endOf(p, at); end == at {
			break
		}
		text = pages.Next(p.Text)
	}
	if !p.Truncated && ended {
		text += pages.End()
	}
	p.Text, p.Next = text, strconv.FormatInt(end-int64(pages.Held()), 10)
	return p, nil
}

// pageAt is the page of a command's log at the offset from.
func (s *Service) pageAt(ctx context.Context, ref string, from int64) (system.LogPage, error) {
	if from == 0 {
		return s.System.LogPage(ctx, ref, "")
	}
	return s.System.LogPage(ctx, ref, strconv.FormatInt(from, 10))
}

// pageBehind is the page of a command's log at the offset from, and the
// tool.Pages that redacts it and what follows. It is read from the byte before,
// which tells whether from is inside a word. One more read is needed only
// behind a character that is not ASCII or a masked secret, as their length in
// the log is not known, between a dot and a word, and where the page holds that
// byte alone.
func (s *Service) pageBehind(ctx context.Context, ref string, from int64) (system.LogPage, tool.Pages, error) {
	if from == 0 {
		p, err := s.pageAt(ctx, ref, 0)
		return p, tool.Pages{}, err
	}
	p, err := s.pageAt(ctx, ref, from-1)
	if err != nil {
		return p, tool.Pages{}, err
	}
	if p.Text == "" || p.Text[0] >= utf8.RuneSelf || p.Text[0] == daemonproto.Redacted[0] {
		// Neither is in a bearer.
		p, err = s.pageAt(ctx, ref, from)
		return p, tool.Pages{}, err
	}
	before := p.Text[:1]
	p.Text = p.Text[1:]
	if p.Text == "" && p.Truncated {
		// The page ends at from. Asked there, a log that still grows says when
		// what is behind is not whole yet, and one that ended answers its rest.
		if p, err = s.pageAt(ctx, ref, from); err != nil {
			return p, tool.Pages{}, err
		}
	}
	if p.Text == "" {
		return p, tool.Pages{}, nil
	}
	if !tool.InBearer(rune(before[0])) || !tool.InBearer(rune(p.Text[0])) {
		return p, tool.Pages{}, nil
	}
	if before == "." && from > 1 {
		dots, err := s.pageAt(ctx, ref, from-2)
		if err != nil {
			return dots, tool.Pages{}, err
		}
		if strings.HasPrefix(dots.Text, "..") {
			return p, tool.Pages{}, nil // behind what no bearer holds
		}
	}
	return p, tool.PagesInside(before), nil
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
