package reports

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The files as vitest, gotestsum and surefire write them.
const (
	vitestReal = `<?xml version="1.0" encoding="UTF-8" ?>
<testsuites name="vitest tests" tests="3" failures="1" errors="0" time="0.117775432">
    <testsuite name="src/app/ledger.spec.ts" timestamp="2026-10-06T19:57:11.565Z" hostname="x" tests="3" failures="1" errors="0" skipped="1" time="0.117775432">
        <testcase classname="src/app/ledger.spec.ts" name="Ledger &gt; adds two entries" time="0.00196655">
            <system-out>
first line
second &lt;line&gt;
            </system-out>
            <system-err>
a warning
            </system-err>
        </testcase>
        <testcase classname="src/app/ledger.spec.ts" name="Ledger &gt; refuses" time="0.105293319">
            <failure message="expected &apos;accepted&apos; to be &apos;refused&apos;" type="AssertionError">
AssertionError: expected &apos;accepted&apos; to be &apos;refused&apos;

 ❯ src/app/ledger.spec.ts:10:26
            </failure>
        </testcase>
        <testcase classname="src/app/ledger.spec.ts" name="Ledger &gt; is not written yet" time="0">
            <skipped/>
        </testcase>
    </testsuite>
</testsuites>`
	gotestsumReal = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites tests="3" failures="2" errors="1" time="0.092668">
	<testsuite tests="0" failures="0" time="0.000000" name="example.test/x/broken" timestamp="2026-12-04T10:43:37+01:00">
		<properties>
			<property name="go.version" value="go1.27 linux/amd64"></property>
		</properties>
		<testcase classname="" name="TestMain" time="0.000000">
			<failure message="Failed" type="">FAIL&#x9;example.test/x/broken [build failed]&#xA;</failure>
		</testcase>
	</testsuite>
	<testsuite tests="2" failures="1" time="0.005000" name="example.test/x/clock" timestamp="2026-12-04T10:43:37+01:00">
		<testcase classname="example.test/x/clock" name="TestTick/late" time="1.250000">
			<failure message="Failed" type="">=== RUN   TestTick/late&#xA;    clock_test.go:19: too late&#xA;--- FAIL: TestTick/late (1.25s)&#xA;</failure>
		</testcase>
		<testcase classname="example.test/x/clock" name="TestTock" time="0.000000"></testcase>
	</testsuite>
</testsuites>`
	surefireReal = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" version="3.0.2" name="eu.wohlben.LedgerTest" time="1,234.5" tests="3" errors="1" skipped="1" failures="0">
  <properties><property name="java.version" value="25"/></properties>
  <testcase name="skipsForNow" classname="eu.wohlben.LedgerTest" time="0.0">
    <skipped message="not yet"/>
  </testcase>
  <testcase name="readsTheLedger" classname="eu.wohlben.LedgerTest" time="1,234.004" file="src/test/java/LedgerTest.java">
    <error message="Cannot invoke &quot;x&quot;" type="java.lang.NullPointerException"><![CDATA[java.lang.NullPointerException: Cannot invoke "x"
	at eu.wohlben.LedgerTest.readsTheLedger(LedgerTest.java:24)
]]></error>
    <system-out><![CDATA[before
after
]]></system-out>
  </testcase>
  <testcase name="addsTwoEntries" classname="eu.wohlben.LedgerTest" time="0.006"/>
  <system-out>the class's own</system-out>
</testsuite>`
)

// full is the report of files, as a step in /w uploads it.
func full(t *testing.T, files fstest.MapFS) (apigen.StepReport, Summary) {
	t.Helper()
	f := &Full{Worktree: "/w"}
	s := collect(files, f, func(string) {})
	r, err := f.finish(s)
	if err != nil {
		t.Fatal(err)
	}
	return r, s
}

func one(suite, name, file string, status apigen.StepReportTestStatus, ms int64, message, stack, output string) apigen.StepReportTest {
	return apigen.StepReportTest{Suite: suite, Name: name, File: file, Status: status, DurationMs: ms, Message: message, Stack: stack, Output: output}
}

func TestEveryTestIsCollected(t *testing.T) {
	passed, failed, broke, skipped := apigen.StepReportTestStatusPassed, apigen.StepReportTestStatusFailed, apigen.StepReportTestStatusError, apigen.StepReportTestStatusSkipped
	for path, c := range map[string]struct {
		content string
		want    []apigen.StepReportTest
	}{
		".qits-reports/vitest-unit.xml": {vitestReal, []apigen.StepReportTest{
			one("src/app/ledger.spec.ts", "Ledger > adds two entries", "", passed, 2, "", "", "first line\nsecond <line>\n            \n\na warning\n            "),
			one("src/app/ledger.spec.ts", "Ledger > refuses", "", failed, 105, "expected 'accepted' to be 'refused'",
				"AssertionError: expected 'accepted' to be 'refused'\n\n ❯ src/app/ledger.spec.ts:10:26\n            ", ""),
			one("src/app/ledger.spec.ts", "Ledger > is not written yet", "", skipped, 0, "", "", ""),
		}},
		".qits-reports/go-unit.xml": {gotestsumReal, []apigen.StepReportTest{
			one("example.test/x/broken", "TestMain", "", failed, 0, "Failed", "", "FAIL\texample.test/x/broken [build failed]"),
			one("example.test/x/clock", "TestTick/late", "", failed, 1250, "Failed", "",
				"=== RUN   TestTick/late\n    clock_test.go:19: too late\n--- FAIL: TestTick/late (1.25s)"),
			one("example.test/x/clock", "TestTock", "", passed, 0, "", "", ""),
		}},
		"target/surefire-reports/TEST-a.xml": {surefireReal, []apigen.StepReportTest{
			one("eu.wohlben.LedgerTest", "skipsForNow", "", skipped, 0, "not yet", "", ""),
			one("eu.wohlben.LedgerTest", "readsTheLedger", "src/test/java/LedgerTest.java", broke, 1234004, `Cannot invoke "x"`,
				"java.lang.NullPointerException: Cannot invoke \"x\"\n\tat eu.wohlben.LedgerTest.readsTheLedger(LedgerTest.java:24)", "before\nafter"),
			one("eu.wohlben.LedgerTest", "addsTwoEntries", "", passed, 6, "", "", ""),
		}},
	} {
		r, s := full(t, fstest.MapFS{path: file(c.content), ".qits-reports/go-broken.xml": file(`<testsuite><testcase name="half"><failure>x</failure></testcase><testcase`)})
		if !reflect.DeepEqual(r.Tests, c.want) {
			t.Errorf("%s:\n%#v\nwant\n%#v", path, r.Tests, c.want)
		}
		if s.TestResults.Tests != len(c.want) || r.Warnings != 1 {
			t.Errorf("%s: %+v %d", path, s.TestResults, r.Warnings)
		}
	}
}

func TestTheOtherKindsAreCollected(t *testing.T) {
	r, _ := full(t, fstest.MapFS{
		".qits-reports/go-unit.xml":                    file(gotestsum),
		"go.mod":                                       file("// a comment\nmodule qits/x\n\ngo 1.27\n"),
		"tools/go.mod":                                 file("module \"qits/x/tools\"\n"),
		".qits-reports/go-cover.out":                   file("mode: set\nqits/x/a/a.go:3.10,5.2 2 1\nqits/x/a/a.go:7.1,8.2 1 0\nqits/x/a/a.go:10.1,10.2 1 0\nqits/x/tools/b.go:1.1,1.9 1 4\nother/c.go:1.1,1.2 1 0\n"),
		"coverage/coverage-final.json":                 file(strings.ReplaceAll(istanbul, "/w/src/", "/w/src/app/")),
		"pacts/a.json":                                 file(`{"consumer":{"name":"qits-x"},"provider":{"name":"qits-y"},"interactions":[]}`),
		"pacts/b.json":                                 file(`[1]`),
		".qits-reports/pact-verification/v.json":       file(`{"provider":{"name":"qits-x"},"execution":[{"consumer":{"name":"c1"},"interactions":[1]},{"consumer":{"name":"c1"}},{"consumer":{"name":"c2"}}]}`),
		"golden-masters/index.json":                    file(`{}`),
		".qits-reports/uncovered-operations.tsv":       file("listRuns\tGET\t/runs\n"),
		"node_modules/x/target/surefire-reports/T.xml": file(surefire),
	})
	got, _ := json.Marshal(map[string]any{"coverage": r.Coverage, "contracts": r.Contracts, "uncovered": r.GoldenMasterCoverage})
	const want = `{"contracts":{"goldenMasters":true,"pacts":[{"file":"a.json","consumer":"qits-x","provider":"qits-y"},{"file":"b.json","consumer":"","provider":""}],` +
		`"verifications":[{"file":"v.json","provider":"qits-x","consumers":["c1","c2"]}]},` +
		`"coverage":{"unmeasured":[],"files":[{"path":"a/a.go","lines":6,"covered":3,"uncovered":[[7,8],[10,10]]},{"path":"other/c.go","lines":1,"covered":0,"uncovered":[[1,1]]},` +
		`{"path":"src/app/a.ts","lines":2,"covered":1,"uncovered":[[2,2]]},{"path":"tools/b.go","lines":1,"covered":1,"uncovered":[]}]},` +
		`"uncovered":{"operations":1,"first":["listRuns"]}}`
	if string(got) != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
}

// secret is shaped like a token, and put together here: none is in the source.
var (
	secret = "qits_" + "tok_" + strings.Repeat("s", 40)
	jwt    = "ey" + "J" + strings.Repeat("h", 20) + "." + strings.Repeat("p", 200) + "." + strings.Repeat("g", 80)
)

func TestTextsAreCutAndRedacted(t *testing.T) {
	long := "first é\n" + strings.Repeat("0123456789 é\n", 20_000) + "last é"
	got := cut(long, maxOutput)
	mark := "bytes cut here] …\n"
	if len(got) > maxOutput || len(got) < maxOutput-200 || !strings.HasPrefix(got, "first é\n") || !strings.HasSuffix(got, "last é") || strings.Count(got, mark) != 1 {
		t.Fatalf("%d bytes", len(got))
	}
	var n int
	if _, err := fmt.Sscanf(got[strings.Index(got, "… [qits"):], "… [qits-release: %d bytes", &n); err != nil || n != len(long)-(len(got)-len("\n"+cutLine(n)+"\n")) {
		t.Fatalf("%d of %d bytes said to be cut, %d left: %v", n, len(long), len(got), err)
	}
	if again := cut(got, maxOutput); again != got {
		t.Fatal("a text cut before changed")
	}
	if short := cut("a\xffb "+jwt+" "+secret, maxOutput); short != "a\uFFFDb <redacted> <redacted>" {
		t.Fatalf("%q", short)
	}
	// Wherever a cut falls in a bearer, and in whatever pieces the text
	// comes, no part of one stays.
	for _, bearer := range []string{secret, jwt} {
		for at := range len(bearer) + 2 {
			half := (maxText - markRoom) / 2
			text := strings.Repeat(". ", half/2) + " "
			text = text[:half-at%half] + bearer + strings.Repeat(" .", maxText) + bearer + strings.Repeat(" .", half)[:half-at]
			c := capped{max: maxText}
			for i := 0; i < len(text); i += 1000 {
				c.write([]byte(text[i:min(len(text), i+1000)]))
			}
			got := c.text()
			for _, part := range []string{"sss", "hhh", "ppp", "ggg", "qits_tok"} {
				if strings.Contains(got, part) {
					t.Fatalf("a cut %d bytes into the bearer keeps %q", at, part)
				}
			}
		}
	}
}

// Past the whole's limit the output of passed tests goes first, then that of
// failed ones, then stack traces; every test stays and says what was cut.
func TestAReportPastItsLimitKeepsEveryTest(t *testing.T) {
	text := func(c string, n int) string { return strings.Repeat(strings.Repeat(c, 99)+" ", n/100) }
	build := func(passed, failed int) (apigen.StepReport, int) {
		f := &Full{}
		for i := range passed {
			f.add(one("p", fmt.Sprint(i), "", apigen.StepReportTestStatusPassed, 1, "", "", text("p", maxOutput)))
		}
		for i := range failed {
			f.add(one("f", fmt.Sprint(i), "", apigen.StepReportTestStatusFailed, 1, "why", text("s", maxText), text("o", maxOutput)))
		}
		r, err := f.finish(Summary{})
		if err != nil {
			t.Fatal(err)
		}
		return r, sizeOf(r)
	}
	count := func(r apigen.StepReport, status apigen.StepReportTestStatus) (whole, cut int) {
		for _, x := range r.Tests {
			if x.Status == status {
				if strings.HasPrefix(x.Output, "… [qits-release: ") {
					cut++
				} else {
					whole++
				}
			}
		}
		return
	}
	r, size := build(300, 100)
	pw, pc := count(r, apigen.StepReportTestStatusPassed)
	fw, fc := count(r, apigen.StepReportTestStatusFailed)
	if size > fitReport || pw+pc != 300 || pw == 0 || pc == 0 || fw != 100 || fc != 0 {
		t.Fatalf("%d bytes; passed %d whole %d cut; failed %d whole %d cut", size, pw, pc, fw, fc)
	}
	r, size = build(10, 300)
	pw, pc = count(r, apigen.StepReportTestStatusPassed)
	fw, fc = count(r, apigen.StepReportTestStatusFailed)
	if size > fitReport || pw != 0 || pc != 10 || fw+fc != 300 || fw == 0 || fc == 0 {
		t.Fatalf("%d bytes; passed %d whole %d cut; failed %d whole %d cut", size, pw, pc, fw, fc)
	}
	if r, size = build(0, 5000); size > fitReport || len(r.Tests) != 5000 || r.Tests[4999].Message != "why" || !strings.Contains(r.Tests[4999].Stack, "cut here") {
		t.Fatalf("%d bytes, %d tests", size, len(r.Tests))
	}
	many := &Full{}
	for range MaxTests + 1 {
		many.add(one("", "t", "", apigen.StepReportTestStatusPassed, 0, "", "", ""))
	}
	if _, err := many.finish(Summary{}); err == nil || !strings.Contains(err.Error(), "more than 50000 tests") {
		t.Fatal(err)
	}
}

// step runs the command as the report step does, against address.
func step(t *testing.T, address, nonce string) (int, string) {
	t.Helper()
	fold := filepath.Join(t.TempDir(), "fold")
	if err := errors.Join(os.MkdirAll(fold+"/target/surefire-reports", 0o755), os.WriteFile(fold+"/target/surefire-reports/TEST-a.xml", []byte(surefireReal), 0o644)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_SHA": strings.Repeat("a", 40), EnvUpload: address, tool.EnvNonce: nonce}
	return Main(func(k string) string { return vars[k] }, &out, &out), out.String()
}

// Whatever becomes of the upload, the step exits 0 with its summary and says
// why no report was stored.
func TestTheUploadIsNeverTheVerdict(t *testing.T) {
	pause := uploadPause
	uploadPause = time.Millisecond
	t.Cleanup(func() { uploadPause = pause })
	nonce := strings.Repeat("0a", 16)
	for name, c := range map[string]struct {
		answers []int
		nonce   string
		said    string
	}{
		"taken":            {[]int{204}, nonce, Uploaded},
		"refused":          {[]int{403}, nonce, "not uploaded: the service answered 403: because"},
		"an older service": {[]int{404}, nonce, "not uploaded: the service answered 404: because"},
		"taken at last":    {[]int{503, 204}, nonce, Uploaded},
		"failed twice":     {[]int{503, 500}, nonce, "not uploaded: the service answered 500: because"},
		"no nonce":         {nil, "", "not uploaded: the step was given no nonce"},
	} {
		t.Run(name, func(t *testing.T) {
			var got []apigen.StepReport
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.Header.Get(NonceHeader) != nonce || r.Header.Get("Content-Encoding") != "gzip" {
					t.Errorf("%s %v", r.Method, r.Header.Get("Content-Encoding"))
				}
				report, err := Read(r.Body, true)
				if err != nil {
					t.Error(err)
				}
				got = append(got, report)
				w.WriteHeader(c.answers[len(got)-1])
				if c.answers[len(got)-1] != 204 {
					fmt.Fprint(w, `{"message":"because"}`)
				}
			}))
			defer srv.Close()
			code, out := step(t, srv.URL+Path, c.nonce)
			own := tool.BoundLines(out, nonce)
			if c.nonce == "" {
				own = out
			}
			if s, ok := Parse(own); code != 0 || !ok || s.TestResults.Tests != 3 {
				t.Fatalf("%d %s", code, out)
			}
			if said := ParseUpload(own); said != c.said {
				t.Fatalf("%q", said)
			}
			if len(got) != len(c.answers) {
				t.Fatalf("%d uploads", len(got))
			}
			for _, r := range got {
				if len(r.Tests) != 3 || r.Tests[1].Output != "before\nafter" {
					t.Fatalf("%+v", r)
				}
			}
		})
	}
	srv := httptest.NewServer(nil)
	srv.Close()
	if code, out := step(t, srv.URL, nonce); code != 0 || !strings.HasPrefix(ParseUpload(tool.BoundLines(out, nonce)), "not uploaded: Put ") {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := step(t, "", nonce); code != 0 || ParseUpload(tool.BoundLines(out, nonce)) != "not uploaded: the step was given no address for it" {
		t.Fatalf("%d %s", code, out)
	}
}

func zipped(t *testing.T, parts ...io.Reader) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if _, err := io.Copy(z, io.MultiReader(parts...)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

type spaces struct{}

func (spaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestOnlyAReportIsRead(t *testing.T) {
	const test = `{"suite":"","name":"t","file":"","status":"passed","durationMs":1,"message":"","stack":"","output":""}`
	for name, c := range map[string]struct{ body, why string }{
		"nothing":            {"", "EOF"},
		"null":               {"null", "no tests"},
		"a list":             {"[]", "object belongs"},
		"no tests":           {`{"warnings":0}`, "no tests"},
		"no warnings":        {`{"tests":[]}`, "no warnings"},
		"an unknown member":  {`{"tests":[],"warnings":0,"sha":"x"}`, `unknown member "sha"`},
		"one in a test":      {`{"tests":[{"requestId":"r"}],"warnings":0}`, `unknown field "requestId"`},
		"one in coverage":    {`{"tests":[],"warnings":0,"coverage":{"x":1}}`, `unknown field "x"`},
		"tests twice":        {`{"tests":[],"tests":[],"warnings":0}`, "twice"},
		"tests of no kind":   {`{"tests":{},"warnings":0}`, "tests is no list"},
		"a test of no state": {`{"tests":[{"name":"t"}],"warnings":0}`, "no status"},
		"a status unheard":   {`{"tests":[{"status":"fine"}],"warnings":0}`, "fine"},
		"a negative time":    {`{"tests":[` + strings.Replace(test, `s":1`, `s":-1`, 1) + `],"warnings":0}`, "out of range"},
		"a covered surplus":  {`{"tests":[],"warnings":0,"coverage":{"unmeasured":[],"files":[{"path":"a","lines":1,"covered":2,"uncovered":[]}]}}`, "2 of 1 lines"},
		"cut off":            {`{"tests":[` + test, "unexpected end"},
		"more after it":      {`{"tests":[],"warnings":0} {}`, "more after its object"},
	} {
		for _, compressed := range []bool{false, true} {
			var body io.Reader = strings.NewReader(c.body)
			if compressed {
				body = zipped(t, body)
			}
			if _, err := Read(body, compressed); err == nil || errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), c.why) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	if _, err := Read(strings.NewReader("no gzip at all"), true); err == nil {
		t.Error("read what is not compressed")
	}

	open, end := strings.NewReader(`{"warnings":0,`), `"tests":[]}`
	bomb := zipped(t, open, io.LimitReader(spaces{}, 64<<20), strings.NewReader(end))
	if bomb.Len() > MaxReport/10 {
		t.Fatal("no bomb")
	}
	for name, body := range map[string]struct {
		r          io.Reader
		compressed bool
	}{
		"plain":      {io.MultiReader(strings.NewReader(`{"warnings":0,`), io.LimitReader(spaces{}, MaxReport), strings.NewReader(end)), false},
		"a bomb":     {bomb, true},
		"compressed": {io.MultiReader(zipped(t, strings.NewReader("{")), io.LimitReader(repeated{zipped(t).Bytes()}, MaxReport)), true},
		"tests":      {strings.NewReader(`{"warnings":0,"tests":[` + strings.Repeat(test+",", MaxTests) + test + `]}`), false},
		"coverage":   {strings.NewReader(`{"warnings":0,"tests":[],"coverage":{"unmeasured":[` + strings.Repeat(`"",`, maxOther/3) + `""],"files":[]}}`), false},
	} {
		if _, err := Read(body.r, body.compressed); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// What an uploader did not cut or redact is cut and redacted here.
	b, _ := json.Marshal(one(secret, "n "+secret, "", apigen.StepReportTestStatusFailed, 1, strings.Repeat("m ", maxText), jwt, strings.Repeat("o ", maxOutput)+"\x00\xff"+secret))
	r, err := Read(strings.NewReader(`{"warnings":0,"tests":[`+string(b)+`]}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if x := r.Tests[0]; x.Suite != "<redacted>" || x.Name != "n <redacted>" || x.Stack != "<redacted>" || len(x.Message) > maxText || len(x.Output) > maxOutput ||
		!strings.Contains(x.Output, "cut here") || strings.Contains(x.Output, "sss") {
		t.Fatalf("%.200q %.200q %.200q", x.Name, x.Stack, x.Output)
	}
}

// repeated is an endless stream of one gzip member after another, each empty.
type repeated struct{ member []byte }

func (r repeated) Read(p []byte) (n int, err error) {
	for n+len(r.member) <= len(p) {
		n += copy(p[n:], r.member)
	}
	if n == 0 {
		n = copy(p, r.member)
	}
	return n, nil
}

// 7000 tests with output, about qits-landing-app's number: the figures of
// docs/release-dsl.md. Run it with -v.
func TestAReportOfALargeRepository(t *testing.T) {
	var b strings.Builder
	b.WriteString("<testsuites>")
	for i := range 7000 {
		if i%20 == 0 {
			if i > 0 {
				b.WriteString("</testsuite>")
			}
			fmt.Fprintf(&b, `<testsuite name="src/app/part-%d.spec.ts">`, i/20)
		}
		fmt.Fprintf(&b, `<testcase classname="src/app/part-%d.spec.ts" name="Part %[1]d &gt; does the thing number %d" time="0.0%[2]d"><system-out>`, i/20, i)
		for l := range 10 + i%30 {
			fmt.Fprintf(&b, "stdout | %d: rendered the row %x of %d in %d ms\n", i, i*7919+l*104729, l*i, (i*l)%97)
		}
		b.WriteString("</system-out>")
		if i%100 == 0 {
			fmt.Fprintf(&b, `<failure message="expected %d">AssertionError%s</failure>`, i, strings.Repeat("\n at src/app/part.spec.ts:10:26", 20))
		}
		b.WriteString("</testcase>")
	}
	b.WriteString("</testsuite></testsuites>")
	start := time.Now()
	f := &Full{Worktree: "/w"}
	s := collect(fstest.MapFS{".qits-reports/vitest-unit.xml": file(b.String())}, f, func(string) {})
	r, err := f.finish(s)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	if err := errors.Join(encoder(z).Encode(r), z.Close()); err != nil {
		t.Fatal(err)
	}
	collected, sent := time.Since(start), body.Len()
	start = time.Now()
	got, err := Read(&body, true)
	if err != nil || len(got.Tests) != 7000 {
		t.Fatalf("%d %v", len(got.Tests), err)
	}
	cuts := 0
	for _, x := range got.Tests {
		if strings.Contains(x.Output, "cut here") {
			cuts++
		}
	}
	t.Logf("%d bytes of XML, %d of JSON, %d sent, %d outputs cut; collected in %s, read in %s", b.Len(), sizeOf(r), sent, cuts, collected, time.Since(start))
	if cuts != 0 {
		t.Errorf("%d outputs were cut", cuts)
	}
}
