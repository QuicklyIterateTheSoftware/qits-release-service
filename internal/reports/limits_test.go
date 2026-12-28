package reports

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/memtmp"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// collected runs Collect on files and answers its summary and warnings.
func collected(files fstest.MapFS) (Summary, string) {
	var warned []string
	s := Collect(files, func(w string) { warned = append(warned, w) })
	return s, strings.Join(warned, "\n")
}

// Every report past a limit is left out with a warning that says so, the
// others still count, and it ends quickly (qits-4252): a report never fails
// a fold, whatever the build wrote.
func TestALimitIsAWarning(t *testing.T) {
	const ok = "mode: set\nok.go:1.1,2.1 1 1\n"
	many := func(n int, line func(i int) string) string {
		var b strings.Builder
		b.WriteString("mode: set\n")
		for i := range n {
			b.WriteString(line(i))
		}
		return b.String()
	}
	for name, c := range map[string]struct{ path, content, want string }{
		"coverage lines": {".qits-reports/go-cover-a.out", many(30, func(i int) string { return fmt.Sprintf("a%d.go:1.1,2000000000.1 1 1\n", i) }),
			"name more than 2000000 lines together"},
		"a line no file has": {".qits-reports/go-cover-a.out", "mode: set\na.go:9000000000.1,9000000001.1 1 1\n", "past 2147483647"},
		"source files": {".qits-reports/go-cover-a.out", many(maxSources+1, func(i int) string { return fmt.Sprintf("a%d.go:1.1,1.1 1 1\n", i) }),
			"name more than 100000 source files"},
		"statements":                 {"coverage/coverage-final.json", `{"a":{"s":{` + strings.Repeat(`"1":1,`, 3) + numbered(maxStatements+1) + `}}}`, "names more than 200000 statements of a"},
		"statements left out":        {"coverage/coverage-final.json", `{"a":{"statementMap":{` + strings.ReplaceAll(numbered(maxStatements+1), ":1", ":{}") + `}}}`, "names more than 200000 statements of a"},
		"XML nesting":                {".qits-reports/go-a.xml", "<testsuite>" + strings.Repeat("<a>", 5_000_000), "nests more than 1000 elements"},
		"one XML tag":                {".qits-reports/go-a.xml", "<testsuite " + strings.Repeat(`a="" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"a > in a value":             {".qits-reports/go-a.xml", "<testsuite b='>' " + strings.Repeat(`a=">" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"a > in a quoted \"":         {".qits-reports/go-a.xml", `<testsuite b='">' ` + strings.Repeat(`a="" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"a tag after a comment":      {".qits-reports/go-a.xml", "<!--->'<![CDATA[--><testsuite " + strings.Repeat(`a="" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"a tag after a directive":    {".qits-reports/go-a.xml", `<!DOCTYPE a [<!ENTITY b ">"> <!-- " --> <!x>]><testsuite ` + strings.Repeat(`a="" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"a tag after an instruction": {".qits-reports/go-a.xml", `<?a "?><testsuite ` + strings.Repeat(`a="" `, 2_000_000) + "/>", "a tag is larger than 4 MB"},
		"JSON nesting":               {"coverage/coverage-final.json", `{"a":{"b":` + strings.Repeat("[", 5_000_000), "nests more than 1000 values"},
		"a cut XML file":             {".qits-reports/go-a.xml", "<testsuite><testcase>", "unexpected EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			s, warned := collected(fstest.MapFS{c.path: file(c.content), ".qits-reports/go-cover-ok.out": file(ok), ".qits-reports/go-ok.xml": file(gotestsum)})
			if s.Warnings != 1 || !strings.HasPrefix(warned, c.path+" is skipped: ") || !strings.Contains(warned, c.want) {
				t.Errorf("%d warnings, want %q: %.300s", s.Warnings, c.want, warned)
			}
			if s.Coverage == nil || s.Coverage.Lines != 2 || s.TestResults == nil || s.TestResults.Tests != 2 {
				t.Errorf("the other reports do not count: %+v %+v", s.Coverage, s.TestResults)
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Errorf("it took %s", d)
			}
		})
	}
}

// What a profile asked for counts although it is left out: it was work. So
// one that names its lines again and again ends the coverage, not the rest.
func TestTheWorkOnCoverageIsBounded(t *testing.T) {
	again := "mode: set\n" + strings.Repeat("a.go:1.1,100000.1 1 1\n", 5000)
	s, warned := collected(fstest.MapFS{".qits-reports/go-cover-a.out": file(again), ".qits-reports/go-cover-b.out": file(again), ".qits-reports/go-ok.xml": file(gotestsum)})
	if s.Warnings != 2 || strings.Count(warned, "name lines more than 50000000 times") != 2 || s.Coverage != nil || s.TestResults.Tests != 2 {
		t.Errorf("%+v %s", s, warned)
	}
}

func numbered(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%d":1`, i)
	}
	return b.String()
}

// Too many report files are cut, not read; too many bytes leave out the
// file that does not fit any more.
func TestTheTotalsAreBounded(t *testing.T) {
	files := fstest.MapFS{}
	for i := range maxFiles + 5 {
		files[fmt.Sprintf(".qits-reports/go-%05d.xml", i)] = file("<testsuite><testcase/></testsuite>")
	}
	s, warned := collected(files)
	if s.TestResults.Tests != maxFiles || s.Warnings != 1 || !strings.Contains(warned, "10000 report files or more") {
		t.Errorf("%+v %d %q", s.TestResults, s.Warnings, warned)
	}
	files = fstest.MapFS{"target/surefire-reports/TEST-a.xml": file("<testsuite><testcase/></testsuite>")}
	big := &fstest.MapFile{Data: append(bytes.Repeat([]byte(" "), 60<<20), "{}"...)}
	for i := range 5 {
		files[fmt.Sprintf("pacts/p%d.json", i)] = big
	}
	if s, warned = collected(files); s.Contracts.Pacts != 4 || s.Warnings != 1 || !strings.Contains(warned, "pacts/p4.json is skipped: the reports are larger than 256 MB together") {
		t.Errorf("%+v %d %q", s.Contracts, s.Warnings, warned)
	}
}

// What a stream of JUnit XML counts is what the document says: nested
// suites, a failure that is not a case's own child, text that holds tags,
// and a tag's limit that text does not reach.
func TestJUnitIsReadAsAStream(t *testing.T) {
	src := &source{fsys: fstest.MapFS{"x": file(`<?xml version="1.0"?><!-- a comment --><testsuites><testcase name="top"/>
<testsuite><properties><property name="failure"/></properties>
<testsuite><testcase classname="c" name="deep"><error/><skipped/></testcase></testsuite>
<testcase name="inner"><system-out><![CDATA[<failure/>` + strings.Repeat("<x ", 3<<20) + `]]></system-out><rerun><failure/></rerun></testcase>
<testcase name="skipped"><skipped/></testcase></testsuite></testsuites>trailing`)}, left: maxTotal}
	got, err := readJUnit(src, "x", nil)
	if err != nil || got.Tests != 4 || got.Failed != 1 || got.Skipped != 1 || strings.Join(got.FailedTests, ",") != "c.deep" {
		t.Fatalf("%+v %v", got, err)
	}
}

// Text of more than a tag's limit that holds a '<' and no '>', or quotes
// nobody closes, is no tag: the file counts.
func TestATagsLimitIsNotTextsLimit(t *testing.T) {
	long := strings.Repeat("x", maxTag+1<<20)
	for name, content := range map[string]string{
		"CDATA":          "<testsuite><testcase><system-out><![CDATA[ 1 < 2 ]] ]> \"' < " + long + "]]]></system-out></testcase></testsuite>",
		"a comment":      "<testsuite><!--> don't - > < " + long + "--><testcase/></testsuite>",
		"an instruction": "<?note don't > ? < " + long + "??><testsuite><testcase/></testsuite>",
		"a directive":    "<!DOCTYPE testsuite [ <!-- don't > --> <!ENTITY a '<'> <" + long + "> ]><testsuite><testcase/></testsuite>",
		"text":           "<testsuite><testcase><system-out a='>'>don't \" > " + long + "</system-out></testcase></testsuite>",
	} {
		s, warned := collected(fstest.MapFS{".qits-reports/go-a.xml": file(content)})
		if s.Warnings != 0 || s.TestResults == nil || s.TestResults.Tests != 1 {
			t.Errorf("%s: %+v %.300s", name, s.TestResults, warned)
		}
	}
}

// xmlBytes is where the decoder is after each token, whatever the pieces
// before it: were it elsewhere, a tag would escape its limit or text would
// meet it.
func TestTheMarkupIsFollowedAsTheDecoderReadsIt(t *testing.T) {
	pieces := []string{"<", ">", "<a", "</a>", "<a>", "/>", " b=", "'", `"`, "-", "--", "<!--", "-->", "<![CDATA[", "]", "]]>", "<?a ", "?", "?>",
		"<!", "<!D", "[", "!", "x", " ", "=", `<a b=">">`, "<a b='\"'/>", "<!-- > -->", "<!D '>' <!-- ' --> <x> >", "\x00", "&lt;"}
	random := rand.New(rand.NewPCG(4252, 1))
	tokens := 0
	for range 300_000 {
		var b strings.Builder
		for range 1 + random.IntN(10) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}
		x := &xmlBytes{r: bufio.NewReader(strings.NewReader(b.String()))}
		dec := xml.NewDecoder(x)
		for {
			token, err := dec.RawToken()
			if err != nil {
				break
			}
			tokens++
			want := inText
			// Text ends at the next '<', which the decoder has read then.
			if _, text := token.(xml.CharData); text && x.in == inMarkup && b.String()[dec.InputOffset()] == '<' {
				want = inMarkup
			}
			if x.in != want {
				t.Fatalf("%q: after %T at %d it is in part %d", b.String(), token, dec.InputOffset(), x.in)
			}
		}
	}
	if tokens < 100_000 {
		t.Fatalf("only %d tokens were read", tokens)
	}
}

// A named pipe, a link out of the worktree or a directory in a report's
// place holds nothing up: opening the pipe would wait for a writer.
func TestNoReportFileBlocks(t *testing.T) {
	fold := filepath.Join(t.TempDir(), "fold")
	if err := os.MkdirAll(fold+"/.qits-reports/go-cover-dir.out", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fold+"/.qits-reports/go-pipe.xml", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", fold+"/.qits-reports/go-link.xml"); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(fold)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan string, 1)
	go func() {
		s := Collect(tool.FS(root), func(string) {})
		// As when the pipe took a file's place after the walk saw it.
		src := &source{fsys: tool.FS(root), left: maxTotal}
		_, pipe := readJUnit(src, ".qits-reports/go-pipe.xml", nil)
		_, link := readJUnit(src, ".qits-reports/go-link.xml", nil)
		done <- fmt.Sprintf("%s|%v|%v", s.Text(), pipe, link != nil)
	}()
	select {
	case got := <-done:
		if got != "no reports|.qits-reports/go-pipe.xml is not a file|true" {
			t.Error(got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the collection waits for the pipe")
	}
}

// memoryDir makes the test binary collect the reports of a directory and
// nothing else, so its peak is the collection's.
const memoryDir = "REPORTS_MEMORY_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(memoryDir); dir != "" {
		os.Exit(Main(func(k string) string {
			return map[string]string{"QITS_WORKTREE": dir, "QITS_CI_SHA": strings.Repeat("a", 40),
				tool.EnvNonce: strings.Repeat("0", 32), EnvUpload: os.Getenv(EnvUpload)}[k]
		}, os.Stdout, os.Stderr))
	}
	remove := memtmp.Use()
	code := m.Run()
	remove()
	os.Exit(code)
}

// endless writes the events of tests that run beside each other and never
// end, each with lines of size bytes.
func endless(w io.Writer, fill func(io.Writer, string, string, int, func(int) string), tests, size int) {
	line := strings.Repeat("o", size)
	fill(w, "", "", maxFile, func(i int) string {
		if i < tests {
			return fmt.Sprintf(`{"Action":"run","Package":"p","Test":"T%d"}`+"\n", i)
		}
		return fmt.Sprintf(`{"Action":"output","Package":"p","Test":"T%d","Output":"%s\n"}`+"\n", i%tests, line)
	})
}

// The largest input the limits let through, in the shape that costs each
// reader the most, is collected under 512 MB, half of what a step without a
// memory: may use.
func TestTheLargestInputFitsTheStep(t *testing.T) {
	fill := func(w io.Writer, head, tail string, size int, piece func(i int) string) {
		fmt.Fprint(w, head)
		for i, n := 0, len(head)+len(tail); ; i++ {
			p := piece(i)
			if n += len(p); n > size {
				break
			}
			fmt.Fprint(w, p)
		}
		fmt.Fprint(w, tail)
	}
	taken := make(chan int64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		taken <- n
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	attrs := "<testcase " + strings.Repeat(`a="" `, (maxTag-100)/5) + "/>"
	for name, files := range map[string]map[string]func(w io.Writer){
		"lines": {".qits-reports/go-cover.out": func(w io.Writer) {
			fill(w, "mode: set\n", "", 40<<20, func(i int) string {
				return fmt.Sprintf("a%d.go:%d.1,%d.1 1 1\n", i%(maxSources-1), 1+i/maxSources*2, 1+i/maxSources*2)
			})
		}},
		"statements": {"coverage/coverage-final.json": func(w io.Writer) {
			fill(w, "{", `"z":{}}`, maxFile, func(i int) string {
				return fmt.Sprintf(`"%d":{"statementMap":{"1":{"start":{"line":1},"end":{"line":1}}},"s":{"1":1},"b":{"0":[1,2]}},`, i%(maxSources-1))
			})
		}},
		"text and attributes": {
			".qits-reports/go-a.xml": func(w io.Writer) {
				fill(w, "<testsuite><system-out><![CDATA[", "]]></system-out></testsuite>", maxFile, func(int) string { return strings.Repeat("x", 1023) + "\n" })
			},
			".qits-reports/go-b.xml": func(w io.Writer) {
				fill(w, "<testsuite>", "</testsuite>", maxFile, func(int) string { return attrs })
			},
		},
		// Far more output than a report holds, of a failed and a passed test
		// each, beside one test's 60 MB.
		"tests with output": {
			".qits-reports/vitest-a.xml": func(w io.Writer) {
				out := strings.Repeat("a line of output\n", 1000)
				fill(w, "<testsuite>", "</testsuite>", maxFile, func(i int) string {
					return fmt.Sprintf(`<testcase name="t%d"><failure>%s</failure><system-out>%[2]s</system-out></testcase><testcase name="p%[1]d"><system-out>%[2]s</system-out></testcase>`, i, out)
				})
			},
			".qits-reports/vitest-b.xml": func(w io.Writer) {
				fill(w, "<testsuite><testcase><system-out>", "</system-out></testcase></testsuite>", maxFile, func(int) string { return "a line of output\n" })
			},
		},
		// The output of tests that never end is held to the end of the file.
		"events of tests that do not end": {
			".qits-reports/go-a.json": func(w io.Writer) { endless(w, fill, 45_000, 16) },
			".qits-reports/go-b.json": func(w io.Writer) { endless(w, fill, 400, 1000) },
		},
		// Joined to a report that is full already.
		"events of passed tests": {
			".qits-reports/vitest-a.xml": func(w io.Writer) {
				fill(w, "<testsuite>", "</testsuite>", 20<<20, func(i int) string {
					return fmt.Sprintf(`<testcase name="t%d"><failure>%s</failure></testcase>`, i, strings.Repeat("a line of output\n", 900))
				})
			},
			".qits-reports/go-a.xml": func(w io.Writer) {
				fill(w, `<testsuite name="p">`, "</testsuite>", 40_000*45, func(i int) string { return fmt.Sprintf(`<testcase classname="p" name="T%d"/>`, i) })
			},
			".qits-reports/go-a.json": func(w io.Writer) {
				out := strings.Repeat("0123456789 ", 130)
				fill(w, "", `{"Action":"pass","Package":"p"}`, maxFile, func(i int) string {
					return fmt.Sprintf(`{"Action":"run","Package":"p","Test":"T%d"}`+"\n"+`{"Action":"output","Package":"p","Test":"T%[1]d","Output":"%s\n"}`+"\n"+`{"Action":"pass","Package":"p","Test":"T%[1]d"}`+"\n", i, out)
				})
			},
		},
		"json": {
			"target/surefire-reports/TEST-a.xml": func(w io.Writer) { fmt.Fprint(w, "<testsuite/>") },
			"pacts/a.json":                       func(w io.Writer) { fill(w, "[", "0]", maxFile, func(int) string { return "0," }) },
			"pacts/b.json":                       func(w io.Writer) { fill(w, "[", "0]", maxFile, func(int) string { return "0," }) },
			"pacts/c.json":                       func(w io.Writer) { fill(w, "[", "0]", maxFile, func(int) string { return "0," }) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			fold := filepath.Join(t.TempDir(), "fold")
			for p, write := range files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(fold, p)), 0o755); err != nil {
					t.Fatal(err)
				}
				// Not made in memory: the peak below counts this process's too.
				f, err := os.Create(filepath.Join(fold, p))
				if err != nil {
					t.Fatal(err)
				}
				b := bufio.NewWriter(f)
				write(b)
				if err := errors.Join(b.Flush(), f.Close()); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), memoryDir+"="+fold, EnvUpload+"="+srv.URL)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), "warning:") {
				t.Fatalf("%v\n%.2000s", err, out)
			}
			// Linux counts it in KB.
			peak := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss >> 10
			_, said, _ := strings.Cut(string(out), UploadPrefix)
			said, _, _ = strings.Cut(said, "\n")
			sent := int64(0)
			if said == Uploaded {
				sent = <-taken
			}
			t.Logf("peak %d MB in %s; report: %s, %d bytes", peak, cmd.ProcessState.UserTime(), said, sent)
			if peak >= 512 {
				t.Errorf("the collection took %d MB", peak)
			}
		})
	}
}
