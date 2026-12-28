package tool

import "strings"

// MaxWord is the length from which a word, an unbroken run of InBearer
// characters, reads "<redacted>", whatever it is: a log is never cut inside a
// word, so without a bound a whole log could be one that is held (qits-5633).
// It is the most a page of a command's log holds.
const MaxWord = 256 << 10

const redacted = "<redacted>"

// noBearer ends a word for this package: no bearer holds it.
const noBearer = ".."

// Settled is where s may be cut, so that no bearer is cut in two whatever
// follows: before the word that s ends with, or behind the last ".." in it.
func Settled(s string) int {
	run := len(strings.TrimRightFunc(s, InBearer))
	if i := strings.LastIndex(s[run:], noBearer); i >= 0 {
		return run + i + len(noBearer)
	}
	return run
}

// Pages redacts a log that comes in pages, as Redact does the whole: Next takes
// each page, and End the end. It holds back the word a page ends with until it
// is whole, and none of MaxWord bytes or more, which is the most a page has: so
// at most two pages are in memory. The zero value starts a log.
type Pages struct {
	held string
	// inside says that what comes next starts inside a word that is left out;
	// dot, that a dot is before it.
	inside, dot bool
}

// PagesInside is the Pages of a log read from inside a word, right behind
// before: the rest of that word is left out.
func PagesInside(before string) Pages {
	return Pages{inside: true, dot: strings.HasSuffix(before, ".")}
}

// Next is what can be shown now that text, the log's next page, is there.
func (p *Pages) Next(text string) string {
	text = p.held + p.skip(text)
	p.held = ""
	shown := ""
	if wordStart(text) >= MaxWord {
		shown, p.inside = redacted, true
		text = p.skip(text)
	}
	at := Settled(text)
	// A copy: a part of text would keep all of it in memory.
	p.held = strings.Clone(text[at:])
	return shown + Redact(text[:at])
}

// Held is how many bytes of the pages so far are held back. They are ASCII, so
// they are as many in the log.
func (p *Pages) Held() int { return len(p.held) }

// End is what was held back, when nothing follows or nothing more is read.
func (p *Pages) End() string {
	held := p.held
	p.held = ""
	return RedactCut(held)
}

// skip is text without the rest of the word that is left out.
func (p *Pages) skip(text string) string {
	if !p.inside || text == "" {
		return text
	}
	if p.dot {
		text = "." + text
	}
	p.inside, p.dot = false, false
	word := len(text) - len(strings.TrimLeftFunc(text, InBearer))
	if i := strings.Index(text[:word], noBearer); i >= 0 {
		return text[i+len(noBearer):]
	}
	if word == len(text) {
		p.inside, p.dot = true, strings.HasSuffix(text, ".")
	}
	return text[word:]
}

// wordStart is how long the word is that s starts with, up to a noBearer.
func wordStart(s string) int {
	word := len(s) - len(strings.TrimLeftFunc(s, InBearer))
	if i := strings.Index(s[:word], noBearer); i >= 0 {
		return i
	}
	return word
}
