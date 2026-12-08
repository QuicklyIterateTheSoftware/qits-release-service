package reports

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// junit is a JUnit XML file: one <testsuite>, or <testsuites> holding them.
type junit struct {
	XMLName xml.Name
	Suites  []junit `xml:"testsuite"`
	Cases   []struct {
		Name    string    `xml:"name,attr"`
		Class   string    `xml:"classname,attr"`
		Failure *struct{} `xml:"failure"`
		Error   *struct{} `xml:"error"`
		Skipped *struct{} `xml:"skipped"`
	} `xml:"testcase"`
}

// readJUnit counts a JUnit file's test cases, as the CLI does: a case
// with a failure or an error failed, one marked skipped was skipped.
func readJUnit(fsys fs.FS, p string) (Tests, error) {
	b, err := read(fsys, p)
	if err != nil {
		return Tests{}, err
	}
	var doc junit
	if err := xml.Unmarshal(b, &doc); err != nil {
		return Tests{}, fmt.Errorf("it is not JUnit XML: %w", err)
	}
	if doc.XMLName.Local != "testsuite" && doc.XMLName.Local != "testsuites" {
		return Tests{}, fmt.Errorf("it is not JUnit XML: the root is <%s>", doc.XMLName.Local)
	}
	var t Tests
	var walk func(junit)
	walk = func(j junit) {
		for _, c := range j.Cases {
			t.Tests++
			switch {
			case c.Failure != nil || c.Error != nil:
				t.Failed++
				if len(t.FailedTests) < maxNames {
					t.FailedTests = append(t.FailedTests, strings.TrimPrefix(c.Class+"."+c.Name, "."))
				}
			case c.Skipped != nil:
				t.Skipped++
			}
		}
		for _, s := range j.Suites {
			walk(s)
		}
	}
	walk(doc)
	return t, nil
}

// readGoCover adds a Go cover profile's lines: "mode: x", then
// "file:l.c,l.c statements count".
func readGoCover(fsys fs.FS, p string, lines lineSet) error {
	b, err := read(fsys, p)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "mode: ") {
		return errors.New("it is not a Go cover profile: it does not start with mode:")
	}
	got := lineSet{}
	for n := 2; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		file, from, to, count, ok := goBlock(l)
		if !ok {
			return fmt.Errorf("line %d is not a Go cover block", n)
		}
		got.add(file, from, to, count > 0)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	for k, v := range got {
		lines[k] = lines[k] || v
	}
	return nil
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
// statementMap and their hit counts in s.
func readIstanbul(fsys fs.FS, p string, lines lineSet) error {
	b, err := read(fsys, p)
	if err != nil {
		return err
	}
	var doc map[string]struct {
		Path         string `json:"path"`
		StatementMap map[string]struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
			End struct {
				Line int `json:"line"`
			} `json:"end"`
		} `json:"statementMap"`
		S map[string]int `json:"s"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("it is not istanbul coverage: %w", err)
	}
	got := lineSet{}
	for key, f := range doc {
		file := f.Path
		if file == "" {
			file = key
		}
		for id, st := range f.StatementMap {
			if st.Start.Line < 1 || st.End.Line < st.Start.Line {
				return fmt.Errorf("it is not istanbul coverage: statement %s of %s has no lines", id, file)
			}
			got.add(file, st.Start.Line, st.Start.Line, f.S[id] > 0)
		}
	}
	for k, v := range got {
		lines[k] = lines[k] || v
	}
	return nil
}

// readUncovered reads the golden-master coverage check's output, one
// "<name>\t<METHOD>\t<path>" line per uncovered operation; a line of
// another shape is skipped with a warning.
func readUncovered(fsys fs.FS, p string, warn func(string)) (Uncovered, error) {
	b, err := read(fsys, p)
	if err != nil {
		return Uncovered{}, err
	}
	var u Uncovered
	for n, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 3 || f[0] == "" || f[1] == "" || !strings.HasPrefix(f[2], "/") {
			warn(fmt.Sprintf("%s line %d is skipped: not <name>\\t<METHOD>\\t<path>", p, n+1))
			continue
		}
		u.Operations++
		if len(u.First) < maxNames {
			u.First = append(u.First, f[0])
		}
	}
	return u, nil
}
