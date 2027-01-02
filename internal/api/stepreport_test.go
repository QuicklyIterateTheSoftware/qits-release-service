package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// reporting is a request whose report step runs, with its nonce.
func reporting(t *testing.T) (env *testkit.Env, run int64, nonce string) {
	t.Helper()
	env = testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	code, body := client{t, env, env.Idp.Mint(t, "qits:system")}.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	nonce = strings.Repeat("0a", 16)
	run = stepRun(t, env, requestID(t, env, body), "RUNNING", "lease-1")
	exec(t, env, `update release_worktree set generation = 1`)
	exec(t, env, `update release_step_run set step = 'submit reports', owner = 'platform', nonce = $1`, nonce)
	return env, run, nonce
}

func value(t *testing.T, env *testkit.Env, q string) (v string) {
	t.Helper()
	if err := env.Deps.DB.QueryRow(context.Background(), q).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// The step's own command, with no token, uploads to the door; the store has
// every test, redacted and readable.
func TestAReportGoesFromTheStepToTheStore(t *testing.T) {
	if apigen.OpPutStepReport.Pattern != "PUT "+reports.Path {
		t.Fatal(apigen.OpPutStepReport.Pattern)
	}
	env, _, nonce := reporting(t)
	fold := filepath.Join(t.TempDir(), "fold")
	dir := filepath.Join(fold, ".qits-reports")
	secret := "qits_" + "tok_" + strings.Repeat("s", 40)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vitest-unit.xml"), []byte(`<testsuites><testsuite name="a.spec.ts">
		<testcase classname="a.spec.ts" name="adds" time="0.5"><system-out>line one
line two `+secret+`</system-out></testcase>
		<testcase classname="a.spec.ts" name="fails" time="0.25"><failure message="no">at a.spec.ts:1</failure></testcase></testsuite></testsuites>`), 0o644); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_SHA": strings.Repeat("a", 40), reports.EnvUpload: env.URL + reports.Path, tool.EnvNonce: nonce}
	var out bytes.Buffer
	if code := reports.Main(func(k string) string { return vars[k] }, &out, &out); code != 0 || reports.ParseUpload(tool.BoundLines(out.String(), nonce)) != reports.Uploaded {
		t.Fatalf("%d %s", code, out.String())
	}
	if got := value(t, env, `select concat_ws('|', r.sha, r.tests, r.failed, r.duration_ms, t.suite, t.name, t.output) from release_report r join release_report_test t using (request_id) where t.position = 0`); got != "abc|2|1|750|a.spec.ts|adds|line one\nline two <redacted>" {
		t.Fatalf("%q", got)
	}
}

// Every caller but the running report step gets one answer; what is no
// report, or too much of one, is refused and stores nothing.
func TestTheStepReportsDoor(t *testing.T) {
	env, run, nonce := reporting(t)
	put := func(nonce, encoding string, body io.Reader) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, env.URL+reports.Path, body)
		req.Header.Set("Content-Type", "application/json")
		if nonce != "" {
			req.Header.Set(reports.NonceHeader, nonce)
		}
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	const empty = `{"tests":[],"warnings":0}`
	var one string
	refused := func(why, nonce string) {
		t.Helper()
		// Not even a body that is no report gets another answer.
		for _, body := range []string{empty, "no report"} {
			code, answer := put(nonce, "", strings.NewReader(body))
			if one == "" {
				one = answer
			}
			if code != http.StatusForbidden || answer != one {
				t.Fatalf("%s: %d %s", why, code, answer)
			}
		}
	}
	refused("no nonce", "")
	refused("no nonce's shape", "x")
	refused("an unknown nonce", strings.Repeat("0", 32))
	exec(t, env, `update release_step_run set state = 'SUCCEEDED' where id = $1`, run)
	refused("an ended step", nonce)
	exec(t, env, `update release_step_run set state = 'RUNNING', step = 'build' where id = $1`, run)
	refused("another step", nonce)
	exec(t, env, `update release_step_run set step = 'submit reports' where id = $1`, run)
	exec(t, env, `update release_worktree set generation = 2`)
	refused("a superseded move", nonce)
	exec(t, env, `update release_worktree set generation = 1`)

	zip := func(r io.Reader) io.Reader {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = io.Copy(z, r)
		_ = z.Close()
		return &b
	}
	big := `{"warnings":0,"tests":[]` + strings.Repeat(" ", reports.MaxReport) + "}"
	for name, c := range map[string]struct {
		encoding string
		body     io.Reader
		code     int
	}{
		"not JSON":            {"", strings.NewReader("x"), 400},
		"an unknown member":   {"", strings.NewReader(`{"tests":[],"warnings":0,"requestId":"r"}`), 400},
		"no gzip":             {"gzip", strings.NewReader(empty), 400},
		"another compression": {"br", strings.NewReader(empty), 400},
		"too large":           {"", strings.NewReader(big), 413},
		"a bomb":              {"gzip", zip(strings.NewReader(big)), 413},
	} {
		if code, answer := put(nonce, c.encoding, c.body); code != c.code {
			t.Errorf("%s: %d %s", name, code, answer)
		}
	}
	if n := value(t, env, `select count(*)::text from release_report`); n != "0" {
		t.Fatalf("%s reports stored", n)
	}
	const odd = `{"tests":[{"suite":"s","name":"t","file":"","status":"passed","durationMs":1,"message":"","stack":"","output":"a\u0000b\ud800"}],"warnings":0}`
	for _, encoding := range []string{"", "gzip"} {
		var body io.Reader = strings.NewReader(odd)
		if encoding != "" {
			body = zip(body)
		}
		if code, answer := put(nonce, encoding, body); code != http.StatusNoContent || answer != "" {
			t.Fatalf("%d %s", code, answer)
		}
	}
	if got := value(t, env, `select string_agg(output, '|') from release_report_test`); got != "ab\uFFFD" {
		t.Fatalf("%q", got)
	}
}

// GET /release/api/release-commit-files authenticates strictly by Qits-Step-Nonce
// against a running checkout/release commit step on a RELEASE_COMMIT worktree,
// returns the generated files (with optional gzip), and answers the same 403
// for every other caller (qits-6230).
func TestTheReleaseCommitFilesDoor(t *testing.T) {
	if apigen.OpGetReleaseCommitFiles.Pattern != "GET "+release.CommitFilesPath {
		t.Fatal(apigen.OpGetReleaseCommitFiles.Pattern)
	}
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	code, body := client{t, env, env.Idp.Mint(t, "qits:system")}.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	reqID := requestID(t, env, body)
	const version = "2027.102.120000"
	const genFiles = `{"docs/release-notes/2027.102.120000/CHANGELOG.md":"# qits-ci-service 2027.102.120000\n\nassociated tickets:\n","docs/release-notes/2027.102.120000/meta.json":"{\"schemaVersion\":1}\n"}`
	nonce := strings.Repeat("0b", 16)
	run := stepRun(t, env, reqID, "RUNNING", "lease-2")
	exec(t, env, `update release_worktree set kind = 'RELEASE_COMMIT', name = $1, generation = 1`, version)
	exec(t, env, `update release_step_run set phase = 'checkout', step = 'release commit', owner = 'platform', nonce = $1 where id = $2`, nonce, run)
	exec(t, env, `insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, generated_files, created_at, updated_at)
		values ($1, 'abc', 'REAL', 'CUTTING', $2, $2, '{}', 1, $3, now(), now())`, reqID, version, genFiles)

	getFiles := func(n, acceptEncoding string) (int, string, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, env.URL+release.CommitFilesPath, nil)
		if n != "" {
			req.Header.Set(reports.NonceHeader, n)
		}
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}
		// Disable default Transport transparent gzip decompression so we observe Content-Encoding directly.
		tr := &http.Transport{DisableCompression: true}
		res, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var r io.Reader = res.Body
		if res.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			r = gz
		}
		b, _ := io.ReadAll(r)
		return res.StatusCode, res.Header.Get("Content-Encoding"), string(b)
	}

	var one string
	refused := func(why, n string) {
		t.Helper()
		st, _, ans := getFiles(n, "")
		if one == "" {
			one = ans
		}
		if st != http.StatusForbidden || ans != one {
			t.Fatalf("%s: %d %s", why, st, ans)
		}
	}
	refused("no nonce", "")
	refused("bad shape", "x")
	refused("unknown nonce", strings.Repeat("0", 32))

	exec(t, env, `update release_step_run set state = 'SUCCEEDED' where id = $1`, run)
	refused("ended step", nonce)
	exec(t, env, `update release_step_run set state = 'RUNNING', step = 'submit reports' where id = $1`, run)
	refused("wrong step", nonce)
	exec(t, env, `update release_step_run set step = 'release commit' where id = $1`, run)
	exec(t, env, `update release_worktree set generation = 2`)
	refused("superseded move", nonce)
	exec(t, env, `update release_worktree set generation = 1`)

	// Plain JSON and gzip responses both return exact generated files.
	for _, ae := range []string{"", "gzip"} {
		st, ce, raw := getFiles(nonce, ae)
		if st != http.StatusOK || ce != ae {
			t.Fatalf("ae=%q: status=%d ce=%q body=%s", ae, st, ce, raw)
		}
		var dto apigen.ReleaseCommitFilesDto
		if err := json.Unmarshal([]byte(raw), &dto); err != nil {
			t.Fatalf("ae=%q decode: %v", ae, err)
		}
		if dto.Version != version || len(dto.Files) != 2 || dto.Files["docs/release-notes/"+version+"/CHANGELOG.md"] == "" {
			t.Fatalf("ae=%q dto=%+v", ae, dto)
		}
	}
}
