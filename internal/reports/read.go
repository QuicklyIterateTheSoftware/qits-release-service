package reports

import (
	"bufio"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
)

// The report files are written by the repository's code, so each reader
// here takes a file of any content (qits-4252): it reads it as a stream
// where the file may be large, and what it keeps is bounded by the limits
// of reports.go, not by what the file says.

// source is the tree's files with what may still be read of them.
type source struct {
	fsys fs.FS
	// left is how many bytes of report files may still be read (maxTotal).
	left int64
}

// open opens the report file p, when what is left of the total holds it.
// The reader it answers ends with an error past maxFile, and past the size
// the file had when it was opened: a file that still grows is no report.
func (s *source) open(p string) (io.ReadCloser, int64, error) {
	f, err := s.fsys.Open(p)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err == nil {
		switch size := info.Size(); {
		case !info.Mode().IsRegular():
			err = errors.New("it is not a file")
		case size > maxFile:
			err = fmt.Errorf("it is larger than %d MB", maxFile>>20)
		case size > s.left:
			err = fmt.Errorf("the reports are larger than %d MB together", maxTotal>>20)
		default:
			s.left -= size
			return &bounded{f: f, left: size}, size, nil
		}
	}
	_ = f.Close()
	return nil, 0, err
}

type bounded struct {
	f    fs.File
	left int64
}

func (b *bounded) Read(p []byte) (int, error) {
	if b.left == 0 {
		var one [1]byte
		if n, _ := b.f.Read(one[:]); n > 0 {
			return 0, errors.New("it grew while it was read")
		}
		return 0, io.EOF
	}
	n, err := b.f.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}

func (b *bounded) Close() error { return b.f.Close() }

// xmlBytes hands encoding/xml a file byte by byte, so it keeps no buffer
// of its own, and bounds one tag: the decoder keeps every attribute of the
// tag it reads, which takes far more memory than their text. It follows
// the markup as the decoder does, so a '>' in an attribute's value ends no
// tag, and a '<' in a comment, a CDATA section, a processing instruction or
// a directive, which each are one piece of text, begins none.
type xmlBytes struct {
	r  *bufio.Reader
	in xmlPart
	// last are the four bytes read last, the newest lowest, since the part
	// began.
	last uint32
	// tag counts a tag's bytes.
	tag int
	// quote is the quote a value of a tag or a directive is in, or 0.
	quote byte
	// depth counts a directive's '<' that no '>' closed.
	depth int
}

// xmlPart is where in the markup an xmlBytes is.
type xmlPart int

const (
	inText             xmlPart = iota
	inMarkup                   // after <
	inTag                      // a start or an end tag
	inInstruction              // <? to ?>
	inBang                     // after <!
	inDash                     // after <!-
	inComment                  // <!-- to -->
	inCDATA                    // <![ to ]]>
	inDirective                // <!DOCTYPE and the like, to its >
	inDirectiveOpen            // after a directive's own <, up to !--
	inDirectiveComment         // a comment in a directive
)

func (x *xmlBytes) enter(p xmlPart) { x.in, x.last, x.quote = p, 0, 0 }

func (x *xmlBytes) ReadByte() (byte, error) {
	b, err := x.r.ReadByte()
	if err != nil {
		return b, err
	}
	x.last = x.last<<8 | uint32(b)
	switch x.in {
	case inText:
		if b == '<' {
			x.enter(inMarkup)
		}
	case inMarkup:
		switch b {
		case '?':
			x.enter(inInstruction)
		case '!':
			x.enter(inBang)
		default:
			x.enter(inTag)
			x.tag = 1
		}
	case inTag:
		if x.tag++; x.tag > maxTag {
			return 0, fmt.Errorf("a tag is larger than %d MB", maxTag>>20)
		}
		if !x.quoted(b) && b == '>' {
			x.enter(inText)
		}
	case inInstruction:
		x.endsWith("?>", inText)
	case inBang:
		switch b {
		case '-':
			x.enter(inDash)
		case '[':
			x.enter(inCDATA)
		default:
			x.enter(inDirective)
			x.depth = 0
		}
	case inDash:
		x.enter(inComment)
	case inComment:
		x.endsWith("-->", inText)
	case inCDATA:
		x.endsWith("]]>", inText)
	case inDirective:
		if x.depth == 0 && x.quote == 0 && b == '>' {
			x.enter(inText)
		} else {
			x.directive(b)
		}
	case inDirectiveOpen:
		switch x.last {
		case '!', '!'<<8 | '-':
		case '!'<<16 | '-'<<8 | '-':
			x.enter(inDirectiveComment)
		default:
			// It was no comment, and so b is the directive's own.
			x.enter(inDirective)
			x.depth++
			x.directive(b)
		}
	case inDirectiveComment:
		x.endsWith("-->", inDirective)
	}
	return b, nil
}

// quoted follows the quotes of a tag or a directive, and says whether b is
// one or in them.
func (x *xmlBytes) quoted(b byte) bool {
	switch {
	case x.quote != 0:
		if b == x.quote {
			x.quote = 0
		}
		return true
	case b == '"' || b == '\'':
		x.quote = b
		return true
	}
	return false
}

// directive follows one byte of a directive that does not end it.
func (x *xmlBytes) directive(b byte) {
	switch {
	case x.quoted(b):
	case b == '>':
		x.depth--
	case b == '<':
		x.enter(inDirectiveOpen)
	}
}

// endsWith goes on in next once the part's last bytes are end.
func (x *xmlBytes) endsWith(end string, next xmlPart) {
	n := len(end)
	for i := range n {
		if byte(x.last>>(8*(n-1-i))) != end[i] {
			return
		}
	}
	x.enter(next)
}

func (x *xmlBytes) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b, err := x.ReadByte()
	if err != nil {
		return 0, err
	}
	p[0] = b
	return 1, nil
}

// readJUnit counts a JUnit file's test cases, as the CLI does: a case
// with a failure or an error failed, one marked skipped was skipped. The
// file is one <testsuite>, or <testsuites> holding them; a suite may hold
// more. It is read as a stream: only the counts and the first failing
// names are kept.
func readJUnit(src *source, p string) (Tests, error) {
	f, _, err := src.open(p)
	if err != nil {
		return Tests{}, err
	}
	defer f.Close()
	dec := xml.NewDecoder(&xmlBytes{r: bufio.NewReaderSize(f, 64<<10)})
	notJUnit := func(err error) (Tests, error) {
		return Tests{}, fmt.Errorf("it is not JUnit XML: %w", err)
	}
	var t Tests
	// open are the elements around the one read; of a test case what its
	// direct children said.
	var open []string
	var name, class string
	var failed, skipped bool
	for {
		token, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return notJUnit(err)
		}
		switch e := token.(type) {
		case xml.StartElement:
			in, local := "", e.Name.Local
			if len(open) > 0 {
				in = open[len(open)-1]
			}
			switch {
			case len(open) >= maxNesting:
				return notJUnit(fmt.Errorf("it nests more than %d elements", maxNesting))
			case len(open) == 0:
				if local != "testsuite" && local != "testsuites" {
					return Tests{}, fmt.Errorf("it is not JUnit XML: the root is <%s>", clip(local))
				}
				local = "suite"
			case in == "suite" && local == "testsuite":
				local = "suite"
			case in == "suite" && local == "testcase":
				local, name, class, failed, skipped = "case", "", "", false, false
				for _, a := range e.Attr {
					switch a.Name.Local {
					case "name":
						name = a.Value
					case "classname":
						class = a.Value
					}
				}
			case in == "case":
				failed = failed || local == "failure" || local == "error"
				skipped = skipped || local == "skipped"
				local = ""
			default:
				local = ""
			}
			open = append(open, local)
		case xml.EndElement:
			if open[len(open)-1] == "case" {
				t.Tests++
				if failed {
					t.Failed++
					if len(t.FailedTests) < maxNames {
						t.FailedTests = append(t.FailedTests, clip(strings.TrimPrefix(class+"."+name, ".")))
					}
				} else if skipped {
					t.Skipped++
				} else if len(t.Passed) < maxPassed {
					t.Passed = append(t.Passed, clip(strings.TrimPrefix(class+"."+name, ".")))
				}
			}
			if open = open[:len(open)-1]; len(open) == 0 {
				return t, nil
			}
		}
	}
}

// clip bounds a name a report gives, in the summary.
func clip(name string) string {
	if len(name) > maxName {
		return strings.ToValidUTF8(name[:maxName], "") + "…"
	}
	return name
}

// lineSet is every line the profiles name, by file, and whether one hit
// it. It bounds how many it keeps (maxLines) and how often it is asked
// (maxVisits): a short file can name each of many lines, again and again.
type lineSet struct {
	files  map[string]map[int32]bool
	lines  int
	visits int
	// base is what is kept already of the files read before this one.
	base *lineSet
}

// errLines is a profile that names more lines than are read.
var errLines = fmt.Errorf("the coverage files name more than %d lines together", maxLines)

// next is the set of one more file: what it names counts for l, and is
// kept only once it was read whole (merge).
func (l *lineSet) next() *lineSet { return &lineSet{base: l} }

func (l *lineSet) add(file string, from, to int, hit bool) error {
	if from > 1<<31-1 {
		return errors.New("it names a line past 2147483647")
	}
	to = min(to, from+maxBlock-1, 1<<31-1)
	if l.visits += to - from + 1; l.visits+l.base.visits > maxVisits {
		return fmt.Errorf("the coverage files name lines more than %d times", maxVisits)
	}
	if l.files == nil {
		l.files = map[string]map[int32]bool{}
	}
	in := l.files[file]
	known := l.base.files[file]
	if in == nil {
		if known == nil && len(l.files)+len(l.base.files) >= maxSources {
			return fmt.Errorf("the coverage files name more than %d source files together", maxSources)
		}
		in = map[int32]bool{}
		l.files[strings.Clone(file)] = in
	}
	for n := from; n <= to; n++ {
		if _, seen := in[int32(n)]; !seen {
			if _, seen := known[int32(n)]; !seen {
				if l.lines++; l.lines+l.base.lines > maxLines {
					return errLines
				}
			}
		}
		in[int32(n)] = in[int32(n)] || hit
	}
	return nil
}

// done counts what the file asked for, and keeps what it named when it was
// read whole.
func (l *lineSet) done(got *lineSet, whole bool) {
	l.visits += got.visits
	if !whole {
		return
	}
	l.lines += got.lines
	if l.files == nil {
		l.files = map[string]map[int32]bool{}
	}
	for file, lines := range got.files {
		in := l.files[file]
		if in == nil {
			l.files[file] = lines
			continue
		}
		for n, hit := range lines {
			in[n] = in[n] || hit
		}
	}
}

// readGoCover adds a Go cover profile's lines: "mode: x", then
// "file:l.c,l.c statements count".
func readGoCover(src *source, p string, lines *lineSet) (err error) {
	f, _, err := src.open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	got := lines.next()
	defer func() { lines.done(got, err == nil) }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "mode: ") {
		return errors.New("it is not a Go cover profile: it does not start with mode:")
	}
	for n := 2; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		file, from, to, count, ok := goBlock(l)
		if !ok {
			return fmt.Errorf("line %d is not a Go cover block", n)
		}
		if err := got.add(file, from, to, count > 0); err != nil {
			return err
		}
	}
	return sc.Err()
}

// goBlock reads "file:l.c,l.c statements count".
func goBlock(l string) (file string, from, to, count int, ok bool) {
	colon := strings.LastIndex(l, ":")
	if colon <= 0 {
		return
	}
	fields := strings.Fields(l[colon+1:])
	if len(fields) != 3 {
		return
	}
	span := strings.Split(fields[0], ",")
	if len(span) != 2 {
		return
	}
	var err1, err2, err3 error
	from, err1 = strconv.Atoi(strings.Split(span[0], ".")[0])
	to, err2 = strconv.Atoi(strings.Split(span[1], ".")[0])
	count, err3 = strconv.Atoi(fields[2])
	if err1 != nil || err2 != nil || err3 != nil || from < 1 || to < from || count < 0 {
		return
	}
	return l[:colon], from, to, count, true
}

// readIstanbul adds an istanbul coverage-final.json's lines: each file's
// statementMap and their hit counts in s. It is read as a stream, a source
// file at a time, and of each only the lines and counts of its statements.
// A statement counts for its start line, as in istanbul. Its end is not
// read: coverage-v8 maps Angular decorator code to an end above the start.
// A statement without a start line is left out; a file that has such
// statements and no others is no coverage.
func readIstanbul(src *source, p string, lines *lineSet) (err error) {
	f, _, err := src.open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	got := lines.next()
	defer func() { lines.done(got, err == nil) }()
	notIstanbul := func(err error) error {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("it is not istanbul coverage: %w", err)
	}
	dec := json.NewDecoder(f)
	limits := error(nil)             // a limit is not the file's syntax
	placed, unplaced := false, false // statements with and without a start line
	err = members(dec, func(key string) error {
		file, statements, hits := key, map[string]int{}, map[string]int{}
		if err := members(dec, func(field string) error {
			switch field {
			case "path":
				var path string
				if err := dec.Decode(&path); err != nil {
					return err
				}
				if path != "" {
					file = path
				}
				return nil
			case "statementMap":
				return members(dec, func(id string) error {
					var st struct {
						Start struct {
							Line int `json:"line"`
						} `json:"start"`
					}
					if err := dec.Decode(&st); err != nil {
						return err
					}
					statements[id] = st.Start.Line
					return tooMany(len(statements), file)
				})
			case "s":
				return members(dec, func(id string) error {
					var n int
					if err := dec.Decode(&n); err != nil {
						return err
					}
					hits[id] = n
					return tooMany(len(hits), file)
				})
			}
			return skip(dec)
		}); err != nil {
			return err
		}
		for id, line := range statements {
			if line < 1 {
				unplaced = true
				continue
			}
			placed = true
			if limits = got.add(file, line, line, hits[id] > 0); limits != nil {
				return limits
			}
		}
		return nil
	})
	if limits != nil {
		return limits
	}
	if err != nil {
		return notIstanbul(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return notIstanbul(errors.New("it holds more after its object"))
	}
	if unplaced && !placed {
		return notIstanbul(errors.New("none of its statements has a start line"))
	}
	return nil
}

// tooMany refuses a source file of more statements than are read.
func tooMany(n int, file string) error {
	if n > maxStatements {
		return fmt.Errorf("it names more than %d statements of %s", maxStatements, clip(file))
	}
	return nil
}

// members reads the JSON object dec stands before and calls each with
// every key, once dec stands before the key's value, which each reads. A
// null is an object with no member.
func members(dec *json.Decoder, each func(key string) error) error {
	t, err := dec.Token()
	if err != nil || t == nil {
		return err
	}
	if t != json.Delim('{') {
		return fmt.Errorf("it holds %T where an object belongs", t)
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		if err := each(key.(string)); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

// skip reads over the JSON value dec stands before and keeps none of it.
func skip(dec *json.Decoder) error {
	for depth := 0; ; {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			if depth++; depth > maxNesting {
				return fmt.Errorf("it nests more than %d values", maxNesting)
			}
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// readJSON says whether a file is JSON.
func readJSON(src *source, p string) error {
	f, size, err := src.open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, size)
	if _, err := io.ReadFull(f, b); err != nil {
		return err
	}
	if !json.Valid(b) {
		return errors.New("it is not JSON")
	}
	return nil
}

// readUncovered reads the golden-master coverage check's output, one
// "<name>\t<METHOD>\t<path>" line per uncovered operation; a line of
// another shape is skipped with a warning.
func readUncovered(src *source, p string, warn func(string)) (Uncovered, error) {
	f, _, err := src.open(p)
	if err != nil {
		return Uncovered{}, err
	}
	defer f.Close()
	var u Uncovered
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan(); n++ {
		l := sc.Text()
		if strings.TrimSpace(l) == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 3 || f[0] == "" || f[1] == "" || !strings.HasPrefix(f[2], "/") {
			warn(fmt.Sprintf("%s line %d is skipped: not <name>\\t<METHOD>\\t<path>", p, n))
			continue
		}
		u.Operations++
		if len(u.First) < maxNames {
			u.First = append(u.First, clip(f[0]))
		}
	}
	return u, sc.Err()
}
