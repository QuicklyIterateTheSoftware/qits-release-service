package publish

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveEdges(t *testing.T) {
	for name, err := range map[string]error{
		"not gzip": func() error { _, err := readTarGz([]byte("x")); return err }(),
		"bad tar": func() error {
			var b bytes.Buffer
			gz := gzipOf(t, []byte("not a tar header at all, 512 bytes are needed"+strings.Repeat("x", 600)))
			b.Write(gz)
			_, err := readTarGz(b.Bytes())
			return err
		}(),
		"twice": func() error {
			_, err := readTarGz(tgzOf(t, reg("package/a", "1"), reg("package/a", "2")))
			return err
		}(),
		"absolute": func() error { _, err := readTarGz(tgzOf(t, reg("/etc/x", "1"))); return err }(),
		"not zip":  func() error { _, err := readZip([]byte("x")); return err }(),
		"zip twice": func() error {
			var b bytes.Buffer
			z := zip.NewWriter(&b)
			for range 2 {
				w, _ := z.Create("a")
				_, _ = w.Write([]byte("1"))
			}
			_ = z.Close()
			_, err := readZip(b.Bytes())
			return err
		}(),
		"zip backslash": func() error {
			var b bytes.Buffer
			z := zip.NewWriter(&b)
			w, _ := z.Create(`a\b`)
			_, _ = w.Write([]byte("1"))
			_ = z.Close()
			_, err := readZip(b.Bytes())
			return err
		}(),
	} {
		if err == nil {
			t.Errorf("%s was read", name)
		}
	}
	got, err := readTarGz(tgzOf(t, &tar.Header{Name: "package/", Typeflag: tar.TypeDir, Mode: 0o755}, reg("package/a", "1")))
	if err != nil || len(got) != 2 || !got[0].dir {
		t.Fatalf("%+v %v", got, err)
	}
	if safeName("a/./b") == nil || safeName("..") == nil || safeName("a\x00") == nil || safeName("a/b") != nil {
		t.Fatal("safeName")
	}
}

func gzipOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	_, _ = gz.Write(b)
	_ = gz.Close()
	return out.Bytes()
}

func TestHashEdges(t *testing.T) {
	var b strings.Builder
	quote("\"\\\b\f\n\r\t\x01é", &b)
	if b.String() != `"\"\\\b\f\n\r\t\u0001é"` {
		t.Fatal(b.String())
	}
	if _, err := decode([]byte(`{"a":1} x`)); err == nil {
		t.Fatal("trailing data was taken")
	}
	if _, err := decode([]byte(`{`)); err == nil {
		t.Fatal("broken JSON was taken")
	}
	if _, err := manifestWithoutVersion([]byte(`[1]`)); err == nil {
		t.Fatal("a package.json that is no object was taken")
	}
	for in, want := range map[string]string{
		`{"purl":"pkg:npm/%40a/b@1.0?x=1#y"}`: "pkg:npm/%40a/b?x=1#y",
		`{"purl":"pkg:npm/b#sub"}`:            "pkg:npm/b#sub",
		`{"group":"g","name":"n"}`:            "g/n",
		`{"name":"n"}`:                        "n",
	} {
		v, _ := decode([]byte(in))
		if got := identity(v.(map[string]any)); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	if mapped(map[string]string{"a": "b"}, "a") != "b" || mapped(nil, "c") != "c" {
		t.Fatal("mapped")
	}
	if _, err := withSbom(&hashManifest{kind: "go"}, []byte("{")); err == nil {
		t.Fatal("a broken SBOM was hashed")
	}
	if _, err := GoHash([]entry{{name: "a\tb", data: nil}}, nil); err == nil {
		t.Fatal("a tab in a name was hashed")
	}
	if _, err := NpmHash([]entry{{name: "package/package.json", data: []byte("[")}}, nil); err == nil {
		t.Fatal("a broken package.json was hashed")
	}
}

func TestReadRegularEdges(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := readRegular(root, "missing", 10); err == nil || !strings.Contains(err.Error(), "has no missing") {
		t.Fatal(err)
	}
	if _, err := readRegular(root, "../x", 10); err == nil {
		t.Fatal("a path out of the root was read")
	}
	_ = os.WriteFile(filepath.Join(dir, "f"), []byte("12"), 0o200)
	if os.Geteuid() != 0 {
		if _, err := readRegular(root, "f", 10); err == nil || !strings.Contains(err.Error(), "cannot be opened") {
			t.Fatal(err)
		}
	}
}

func TestCheckMainRefusals(t *testing.T) {
	f := newFixture(t)
	out := filepath.Join(t.TempDir(), "qits-publish-1")
	_ = os.Mkdir(out, 0o700)
	f.stage(t)
	_ = os.RemoveAll(filepath.Join(f.vol, "state"))
	env := map[string]string{EnvManifest: f.env[EnvManifest], EnvOut: out, EnvVolume: f.vol, EnvStaged: f.env[EnvStaged]}
	get := func(k string) string { return env[k] }
	var stdout, stderr bytes.Buffer
	if CheckMain(get, &stdout, &stderr) != 1 || !strings.Contains(stderr.String(), "is no directory") {
		t.Fatal(stderr.String())
	}
	env[EnvVolume] = filepath.Join(f.vol, "nowhere")
	if CheckMain(get, &stdout, &stderr) != 1 {
		t.Fatal("a missing volume was taken")
	}
	env[EnvVolume] = "relative"
	if CheckMain(get, &stdout, &stderr) != 2 {
		t.Fatal("a relative volume was taken")
	}
}

func TestPublishEdges(t *testing.T) {
	f := newFixture(t)
	f.stage(t)
	// The check answers no summary, or one that does not answer the
	// manifest: nothing is published.
	for _, answer := range []string{"", checkPrefix + "[]", checkPrefix + `[{"id":"a1"},{"id":"a2"},{"id":"a3"}]`} {
		oldRun, oldTmp := checkRun, tmpDir
		tmpDir = t.TempDir()
		checkRun = func(_ []string, stdout, _ io.Writer) (int, error) {
			_, _ = io.WriteString(stdout, answer+"\n")
			return 0, nil
		}
		var out, errs bytes.Buffer
		code := PublishMain(f.getenv, &out, &errs)
		checkRun, tmpDir = oldRun, oldTmp
		if code != 1 || !strings.Contains(errs.String(), "the check") {
			t.Fatalf("%q: %d %s", answer, code, errs.String())
		}
	}
	oldTmp := tmpDir
	tmpDir = filepath.Join(t.TempDir(), "missing")
	var out, errs bytes.Buffer
	if PublishMain(f.getenv, &out, &errs) != 1 {
		t.Fatal("a missing tmp was taken")
	}
	tmpDir = oldTmp
	if _, ok := ParseSummary("nothing"); ok {
		t.Fatal("no summary was read")
	}
	if redact("a eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlc2lnbmF0dXJl b") != "a <redacted> b" {
		t.Fatal("redact")
	}
	if len(excerpt([]byte(strings.Repeat("x", 400)))) != 300 {
		t.Fatal("excerpt")
	}
	l := &limited{w: &out, left: 2}
	if n, _ := l.Write([]byte("abc")); n != 3 || l.left != 0 {
		t.Fatal("limited")
	}
}

func TestRegistryAnswers(t *testing.T) {
	s, srv := newStore(t)
	r := registry{base: srv.URL, token: "t"}
	s.refuse = http.StatusTeapot
	if _, err := r.hashOf("go", "x", "v1"); err == nil {
		t.Fatal("an odd answer was taken")
	}
	s.refuse = 0
	s.hashes["go/x/-/v1"] = ""
	if got, err := r.hashOf("go", "x", "v1"); err != nil || got == nil {
		t.Fatalf("%+v %v", got, err)
	}
	if err := (registry{base: "http://127.0.0.1:1", token: "t"}).put("http://127.0.0.1:1/x", nil, "", nil); err == nil {
		t.Fatal("no store answered")
	}
	if err := r.upload(Artifact{Type: "docker"}, Manifest{}, nil, ""); err == nil {
		t.Fatal("a docker artifact was uploaded")
	}
	if err := r.upload(Artifact{ID: "a1", Type: TypeNpm, Name: "x"}, Manifest{Version: "1"}, map[string][]byte{"a1.tgz": []byte("x")}, ""); err == nil {
		t.Fatal("a broken tarball was uploaded")
	}
	if sameSbom([]byte("{"), []byte("{}")) {
		t.Fatal("a broken SBOM is the same")
	}
}

func TestStagedRecord(t *testing.T) {
	for _, raw := range []string{"", "{}", `{"files":{"x":"00"}}`, `{"files":{"a1.zip":"zz"}}`, `{"files":{"a1.zip":"` + strings.Repeat("a", 64) + `"},"x":1}`} {
		if _, err := stagedOf(raw); err == nil {
			t.Errorf("%q was taken", raw)
		}
	}
	if _, err := stagedOf(`{"files":{}}`); err != nil {
		t.Errorf("a release that stages no file (images only) was refused: %v", err)
	}
	if _, ok := ParseStaged("nothing"); ok {
		t.Fatal("no record was read")
	}
	if err := sameAsStaged([]Checked{{Files: map[string]string{"a1.zip": "1"}}}, Staged{Files: map[string]string{"a1.zip": "1", "a2.jar": "2"}}); err == nil {
		t.Fatal("a file the check did not see passed")
	}
	f := newFixture(t)
	f.stage(t)
	out := filepath.Join(t.TempDir(), "qits-publish-1")
	_ = os.Mkdir(out, 0o700)
	var stdout, stderr bytes.Buffer
	env := map[string]string{EnvManifest: f.env[EnvManifest], EnvOut: out, EnvVolume: f.vol}
	if CheckMain(func(k string) string { return env[k] }, &stdout, &stderr) != 2 {
		t.Fatal("a check without the record ran")
	}
}
