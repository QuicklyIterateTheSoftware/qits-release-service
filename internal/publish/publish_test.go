package publish

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	version   = "2026.1208.150000"
	goVersion = "v0.20261208.150000"
	domain    = "example.test"
	module    = "qits.example.test/qits-x-golib"
	// modulePrefix is the platform's, with no prefix set.
	modulePrefix = "qits." + domain
)

const pom = `<project><groupId>eu.wohlben.qits</groupId><artifactId>lib</artifactId><version>` + version + `</version></project>`

const sbomDoc = `{"bomFormat":"CycloneDX","serialNumber":"urn:1","metadata":{"timestamp":"t1","component":{"bom-ref":"root"}},` +
	`"components":[{"bom-ref":"c1","purl":"pkg:golang/x@v1","version":"v1","hashes":[{"alg":"SHA-256","content":"AB"}]}],` +
	`"dependencies":[{"ref":"root","dependsOn":["c1"]}]}`

// fixture is a volume with a release worktree holding a Go module, a
// Maven module's build output and an npm package's tarball, and the
// manifest of their release.
type fixture struct {
	vol, wt string
	m       Manifest
	env     map[string]string
}

func jarOf(t *testing.T, props string, extra map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	files := map[string]string{"META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n", "eu/A.class": "class"}
	if props != "" {
		files["META-INF/maven/eu.wohlben.qits/lib/pom.properties"] = props
	}
	for k, v := range extra {
		files[k] = v
	}
	for k, v := range files {
		w, _ := z.Create(k)
		_, _ = w.Write([]byte(v))
	}
	_ = z.Close()
	return b.Bytes()
}

func tgzOf(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		body := h.Linkname
		if h.Typeflag == tar.TypeReg {
			h.Size, h.Linkname = int64(len(body)), ""
		} else {
			body = ""
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

// reg is a regular tar entry; its content travels in Linkname until written.
func reg(name, content string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Linkname: content}
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	write(t, filepath.Join(wt, "golib/go.mod"), "module "+module+"\n\ngo 1.27\n")
	write(t, filepath.Join(wt, "golib/x.go"), "package x\n")
	write(t, filepath.Join(wt, "golib/.sbom/sbom.json"), sbomDoc)
	write(t, filepath.Join(wt, "lib/pom.xml"), pom)
	write(t, filepath.Join(wt, "lib/target/lib-"+version+".jar"), string(jarOf(t, "groupId=eu.wohlben.qits\nartifactId=lib\nversion="+version+"\n", nil)))
	write(t, filepath.Join(wt, "dist/qits-ui-"+version+".tgz"), string(tgzOf(t,
		reg("package/package.json", `{"name":"@qits/ui","version":"`+version+`"}`), reg("package/index.js", "x"))))
	releaseYML := "artifacts:\n" +
		"  - { type: go, name: qits-x-golib, path: golib, sbom: golib/.sbom/sbom.json }\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:lib\", path: lib, publish: always }\n" +
		"  - { type: npm, name: \"@qits/ui\", path: dist }\n" +
		"  - { type: docker, name: qits/x }\n"
	tree := []string{"golib/go.mod", "golib/x.go", "golib/sub/go.mod", "golib/sub/y.go", "golib/vendor/a/b.go", "lib/pom.xml", "README.md"}
	m, blocked, err := Declare([]byte(releaseYML), tree, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 1 || blocked[0].Reason != ImageBlocked || len(m.Artifacts) != 3 {
		t.Fatalf("%+v %+v %v", m, blocked, err)
	}
	// The tag is what the worktree holds now; the service reads it from the
	// githost.
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	return &fixture{vol: vol, wt: wt, m: m, env: map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt,
		"QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}}
}

func (f *fixture) getenv(k string) string { return f.env[k] }

func (f *fixture) stage(t *testing.T) {
	t.Helper()
	var out, errs bytes.Buffer
	if code := StageMain(f.getenv, &out, &errs); code != 0 {
		t.Fatalf("stage %d: %s", code, errs.String())
	}
	staged, ok := ParseStaged(out.String())
	if !ok {
		t.Fatalf("no staged summary: %s", out.String())
	}
	raw, _ := json.Marshal(staged)
	f.env[EnvStaged] = string(raw)
}

func (f *fixture) dir() string { return filepath.Join(f.vol, "state/release", version) }

// check runs the check on the staged files and answers its exit and stderr.
func (f *fixture) check(t *testing.T) (int, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "qits-publish-1")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{EnvManifest: f.env[EnvManifest], EnvOut: out, EnvVolume: f.vol, EnvStaged: f.env[EnvStaged]}
	var stdout, stderr bytes.Buffer
	code := CheckMain(func(k string) string { return env[k] }, &stdout, &stderr)
	return code, stderr.String()
}

func TestDeclareAndStageWriteWhatTheManifestNames(t *testing.T) {
	f := newFixture(t)
	g := f.m.Artifacts[0]
	if g.Module != module || strings.Join(g.Files, ",") != "go.mod,x.go" || !g.IfChanged || f.m.Artifacts[1].IfChanged {
		t.Fatalf("%+v", f.m.Artifacts)
	}
	f.stage(t)
	names, _ := os.ReadDir(f.dir())
	if len(names) != 7 {
		t.Fatalf("%v", names)
	}
	if code, why := f.check(t); code != 0 {
		t.Fatal(why)
	}
}

// Every planted attack is refused by the check, naming what it found.
func TestCheckRefusesPlantedFiles(t *testing.T) {
	for name, c := range map[string]struct {
		plant func(t *testing.T, f *fixture)
		says  string
	}{
		"an artifact swapped for a link": {func(t *testing.T, f *fixture) {
			p := filepath.Join(f.dir(), "a2.jar")
			_ = os.Remove(p)
			if err := os.Symlink(filepath.Join(f.wt, "lib/target/lib-"+version+".jar"), p); err != nil {
				t.Fatal(err)
			}
		}, "a2.jar is not a regular file"},
		"an extra artifact": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a9.jar"), "x")
		}, "holds a9.jar, which the release does not declare"},
		"a file changed after the stage step": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a1.info"), `{"Version":"`+goVersion+`","Time":"2020-01-01T00:00:00Z"}`)
		}, "a1.info is not the file the stage step wrote"},
		"a missing artifact": {func(t *testing.T, f *fixture) { _ = os.Remove(filepath.Join(f.dir(), "a3.tgz")) }, "has no a3.tgz"},
		"a directory in place of a file": {func(t *testing.T, f *fixture) {
			_ = os.Remove(filepath.Join(f.dir(), "a1.info"))
			_ = os.Mkdir(filepath.Join(f.dir(), "a1.info"), 0o755)
		}, "a1.info is not a regular file"},
		"an oversized file": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a1.info"), strings.Repeat("x", 5000))
		}, "more than its cap"},
		"a jar whose version is not the stamp": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.jar"), string(jarOf(t, "groupId=eu.wohlben.qits\nartifactId=lib\nversion=1.0\n", nil)))
		}, "pom.properties names eu.wohlben.qits:lib:1.0"},
		"a jar with no pom.properties": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.jar"), string(jarOf(t, "", nil)))
		}, "holds no META-INF/maven"},
		"a jar entry leaving its root": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.jar"), string(jarOf(t, "groupId=eu.wohlben.qits\nartifactId=lib\nversion="+version+"\n", map[string]string{"../evil": "x"})))
		}, "leaves the archive's root"},
		"a pom whose version is not the stamp": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.pom"), strings.Replace(pom, version, "1.0", 1))
		}, "the pom is not the tag's lib/pom.xml"},
		"a module file that is not the tag's": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.wt, "golib/x.go"), "package evil\n")
			f.stage(t)
		}, "the module zip's x.go is not the tag's"},
		"a pom with a doctype": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.pom"), `<!DOCTYPE x [<!ENTITY e "x">]>`+pom)
		}, "the pom is not the tag's"},
		"a tarball whose package.json is another version": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a3.tgz"), string(tgzOf(t, reg("package/package.json", `{"name":"@qits/ui","version":"9.9.9"}`))))
		}, "names @qits/ui@9.9.9"},
		"a package.json with Name beside name": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a3.tgz"), string(tgzOf(t, reg("package/package.json", `{"name":"@qits/ui","Name":"@evil/x","version":"`+version+`"}`))))
		}, "differ only by case"},
		"a package.json with the version twice": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a3.tgz"), string(tgzOf(t, reg("package/package.json", `{"name":"@qits/ui","version":"`+version+`","version":"9.9.9"}`))))
		}, "one key twice"},
		"a pom with the version twice": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.pom"), strings.Replace(pom, "</project>", "<version>9.9.9</version></project>", 1))
		}, "the pom is not the tag's"},
		"a jar whose pom.properties names the version twice": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a2.jar"), string(jarOf(t, "groupId=eu.wohlben.qits\nartifactId=lib\nversion="+version+"\nversion=9.9.9\n", nil)))
		}, "pom.properties names"},
		"a tarball holding a link": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a3.tgz"), string(tgzOf(t, reg("package/package.json", `{"name":"@qits/ui","version":"`+version+`"}`),
				&tar.Header{Name: "package/evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})))
		}, "is no file and no directory"},
		"a tarball entry outside package/": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a3.tgz"), string(tgzOf(t, reg("package/package.json", `{"name":"@qits/ui","version":"`+version+`"}`), reg("other/x", "x"))))
		}, "is not under package/"},
		"a go zip whose path leaves the module": {func(t *testing.T, f *fixture) {
			var b bytes.Buffer
			z := zip.NewWriter(&b)
			for _, n := range []string{"qits.example.test/other@" + goVersion + "/x.go", module + "@" + goVersion + "/go.mod", module + "@" + goVersion + "/x.go"} {
				w, _ := z.Create(n)
				_, _ = w.Write([]byte("module " + module + "\n"))
			}
			_ = z.Close()
			write(t, filepath.Join(f.dir(), "a1.zip"), b.String())
		}, "is no file under " + module},
		"a go zip with a dot-dot entry": {func(t *testing.T, f *fixture) {
			var b bytes.Buffer
			z := zip.NewWriter(&b)
			w, _ := z.Create(module + "@" + goVersion + "/../../x.go")
			_, _ = w.Write([]byte("x"))
			_ = z.Close()
			write(t, filepath.Join(f.dir(), "a1.zip"), b.String())
		}, "leaves the archive's root"},
		"a go zip of another version": {func(t *testing.T, f *fixture) {
			info := `{"Version":"v0.20200101.1","Time":"2026-12-08T15:00:00Z"}`
			write(t, filepath.Join(f.dir(), "a1.info"), info)
		}, "does not name " + goVersion},
		"a .mod that is not the zip's go.mod": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a1.mod"), "module qits.example.test/evil\n")
		}, "the .mod is not the module zip's go.mod"},
		"an SBOM that is no CycloneDX": {func(t *testing.T, f *fixture) {
			write(t, filepath.Join(f.dir(), "a1.sbom.json"), `{"components":[]}`)
		}, "not a CycloneDX document"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.stage(t)
			c.plant(t, f)
			code, why := f.check(t)
			if code != 1 || !strings.Contains(why, c.says) {
				t.Fatalf("exit %d: %s", code, why)
			}
		})
	}
}

// A release.yml planted on the volume changes nothing: the manifest is the
// tag's, which the service read from the githost, and the stage and the
// check read only the manifest.
func TestAReleaseYmlOnTheVolumeIsIgnored(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.wt, ".config/qits/release.yml"), "artifacts:\n  - { type: maven, name: \"evil:evil\", path: lib }\n")
	f.stage(t)
	if code, why := f.check(t); code != 0 {
		t.Fatal(why)
	}
	if _, err := os.Stat(filepath.Join(f.dir(), "a4.jar")); err == nil {
		t.Fatal("the volume's release.yml was read")
	}
}

// A module file swapped for a link in the worktree is refused by the stage.
func TestStageRefusesALinkInTheWorktree(t *testing.T) {
	f := newFixture(t)
	_ = os.Remove(filepath.Join(f.wt, "golib/x.go"))
	if err := os.Symlink("/etc/passwd", filepath.Join(f.wt, "golib/x.go")); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := StageMain(f.getenv, &out, &errs); code != 1 || !strings.Contains(errs.String(), "x.go is not a regular file") {
		t.Fatalf("%d %s", code, errs.String())
	}
}

// A state directory planted as a link stops the stage.
func TestStageRefusesAPlantedStateLink(t *testing.T) {
	f := newFixture(t)
	if err := os.Symlink(f.wt, filepath.Join(f.vol, "state")); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := StageMain(f.getenv, &out, &errs); code != 1 || !strings.Contains(errs.String(), "is not a directory") {
		t.Fatalf("%d %s", code, errs.String())
	}
}

// store is a fake qits-artifacts: the content-hash ledger and the uploads.
type store struct {
	mu     sync.Mutex
	hashes map[string]string // eco/name/-/version → hash
	puts   map[string][]byte
	auth   []string
	sboms  map[string][]byte
	// sbomTypes are the Content-Type of each SBOM PUT; sbomStatus, when
	// set, answers every SBOM PUT under /artifacts/sboms/docker/ instead.
	sbomTypes  map[string]string
	sbomStatus int
	refuse     int
	putNo      int
	answers    []string
	// origins are the release origins (type/name/-/version → repository,
	// "" for an origin with none); originsStatus, when set, answers the
	// release-origin read instead.
	origins       map[string]string
	originsStatus int
	originReads   int
}

func newStore(t *testing.T) (*store, *httptest.Server) {
	s := &store{hashes: map[string]string{}, puts: map[string][]byte{}, sboms: map[string][]byte{}, sbomTypes: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		if s.refuse != 0 {
			w.WriteHeader(s.refuse)
			return
		}
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/artifacts/api/release-origins":
			s.originReads++
			if s.originsStatus != 0 {
				w.WriteHeader(s.originsStatus)
				return
			}
			q := r.URL.Query()
			prefix := q.Get("packageType") + "/" + q.Get("packageName") + "/-/"
			list := []map[string]any{}
			for k, repo := range s.origins {
				if v, ok := strings.CutPrefix(k, prefix); ok {
					o := map[string]any{"packageType": q.Get("packageType"), "packageName": q.Get("packageName"), "version": v,
						"releaseRequestQualifiedId": nil, "repositoryName": nil, "recordedAt": "2026-01-01T00:00:00Z"}
					if repo != "" {
						o["repositoryName"] = repo
					}
					list = append(list, o)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"origins": list})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/artifacts/content-hashes/"):
			key := strings.TrimPrefix(p, "/artifacts/content-hashes/")
			if strings.HasSuffix(key, "/-/newest") {
				newest := ""
				for k := range s.hashes {
					if strings.HasPrefix(k, strings.TrimSuffix(key, "newest")) {
						newest = max(newest, k)
					}
				}
				if newest != "" {
					ver := newest[strings.LastIndex(newest, "/")+1:]
					_ = json.NewEncoder(w).Encode(map[string]any{"version": ver, "contentHash": s.hashes[newest]})
					return
				}
			}
			if h, ok := s.hashes[key]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"version": key[strings.LastIndex(key, "/")+1:], "contentHash": h})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && strings.HasPrefix(p, "/artifacts/sboms/"):
			if s.sbomStatus != 0 && strings.HasPrefix(p, "/artifacts/sboms/docker/") {
				w.WriteHeader(s.sbomStatus)
				return
			}
			s.sbomTypes[p] = r.Header.Get("Content-Type")
			if held, ok := s.sboms[p]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"alreadyPublished": true, "digest": "sha256:" + sha(held)})
				return
			}
			s.sboms[p] = body
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/artifacts/sboms/"):
			_, _ = w.Write(s.sboms[p])
		case r.Method == http.MethodPut && s.putNo != 0:
			w.WriteHeader(s.putNo)
		case r.Method == http.MethodPut:
			s.puts[p] = body
			if h := r.Header.Get("X-Artifacts-Content-Hash"); h != "" {
				s.hashes[ledgerKey(p, body)] = h
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	old := registryBase
	registryBase = func(string) string { return srv.URL }
	t.Cleanup(func() { registryBase = old })
	return s, srv
}

func sha(b []byte) string {
	return mustHex(b)
}

// publishNow runs the publish step with the check in this process.
func (f *fixture) publishNow(t *testing.T) (int, string, string) {
	t.Helper()
	oldRun, oldTmp := checkRun, tmpDir
	tmpDir = t.TempDir()
	checkRun = func(env []string, stdout, stderr io.Writer) (int, error) {
		m := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		if m["QITS_TOKEN"] != "" {
			t.Fatal("the check was given the token")
		}
		return CheckMain(func(k string) string { return m[k] }, stdout, stderr), nil
	}
	t.Cleanup(func() { checkRun, tmpDir = oldRun, oldTmp })
	var out, errs bytes.Buffer
	code := PublishMain(f.getenv, &out, &errs)
	return code, out.String(), errs.String()
}

func TestPublishUploadsAsTheCliDoes(t *testing.T) {
	s, _ := newStore(t)
	f := newFixture(t)
	f.stage(t)
	code, out, errs := f.publishNow(t)
	if code != 0 {
		t.Fatal(errs)
	}
	sum, ok := ParseSummary(out)
	if !ok || len(sum.Artifacts) != 3 || sum.Artifacts[0].Outcome != OutcomePublished || sum.Artifacts[0].Version != goVersion {
		t.Fatalf("%s", out)
	}
	for _, p := range []string{"/artifacts/go/go/" + module + "/@v/" + goVersion + ".zip", "/artifacts/go/go/" + module + "/@v/" + goVersion + ".mod",
		"/artifacts/maven/maven/eu/wohlben/qits/lib/" + version + "/lib-" + version + ".jar",
		"/artifacts/maven/maven/eu/wohlben/qits/lib/" + version + "/lib-" + version + ".pom",
		"/artifacts/npm/npm/@qits/ui", "/artifacts/npm/npm/-/package/@qits/ui/dist-tags/main"} {
		if _, ok := s.puts[p]; !ok {
			t.Fatalf("no PUT %s in %v", p, keys(s.puts))
		}
	}
	if _, ok := s.sboms["/artifacts/sboms/go/qits-x-golib/-/"+version]; !ok {
		t.Fatal("no SBOM")
	}
	for _, a := range s.auth {
		if a != "Bearer step-token" {
			t.Fatalf("%q", a)
		}
	}
	// Run again: every version is present with the same content, adopted.
	f.stage(t)
	code, out, errs = f.publishNow(t)
	sum, _ = ParseSummary(out)
	if code != 0 || sum.Artifacts[0].Outcome != OutcomePresent || sum.Artifacts[2].Outcome != OutcomePresent {
		t.Fatalf("%d %s %s", code, out, errs)
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The hash of the staged go module, as the check computes it.
func goHashOf(t *testing.T, f *fixture) string {
	t.Helper()
	zipBytes, _ := os.ReadFile(filepath.Join(f.dir(), "a1.zip"))
	entries, err := readZip(zipBytes)
	if err != nil {
		t.Fatal(err)
	}
	h, err := GoHash(entries, []byte(sbomDoc))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A version the store holds with other content stops the release: never
// overwritten.
func TestOtherContentAtTheVersionStops(t *testing.T) {
	s, _ := newStore(t)
	f := newFixture(t)
	f.stage(t)
	s.hashes["go/"+module+"/-/"+goVersion] = HashPrefix + "other"
	code, _, errs := f.publishNow(t)
	if code != 1 || !strings.Contains(errs, "already holds other content") || len(s.puts) != 0 {
		t.Fatalf("%d %s %v", code, errs, keys(s.puts))
	}
}

// An if-changed package whose content the newest version holds is not
// published; an always package is.
func TestUnchangedIsNotPublished(t *testing.T) {
	s, _ := newStore(t)
	f := newFixture(t)
	f.stage(t)
	s.hashes["go/"+module+"/-/v0.20250101.1"] = goHashOf(t, f)
	code, out, errs := f.publishNow(t)
	sum, _ := ParseSummary(out)
	if code != 0 || sum.Artifacts[0].Outcome != OutcomeUnchanged || sum.Artifacts[0].Since != "v0.20250101.1" || sum.Artifacts[1].Outcome != OutcomePublished {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if _, ok := s.puts["/artifacts/go/go/"+module+"/@v/"+goVersion+".zip"]; ok {
		t.Fatal("an unchanged module was published")
	}
}

// An if-changed maven or npm package whose content the newest version
// holds is unchanged only when the store's release origins record this
// release's repository as the one that released that version (qits-3746):
// coordinates change hands, and a version another repository released is
// purged when that repository is retired. Another repository, none
// recorded, a release naming none, or a 4xx on the read: published. A 5xx
// stops the release as the content-hash reads do. Go is never asked.
func TestUnchangedOnlyOntoTheRepositorysOwnVersion(t *testing.T) {
	const older = "2026.1130.155946"
	const goOlder = "v0.20261130.155946"
	mavenKey, npmKey := "maven/eu.wohlben.qits:lib/-/", "npm/@qits/ui/-/"
	for _, c := range []struct {
		name, repo    string
		origin        *string // the origin of the newest maven and npm version; nil, none recorded
		status        int
		wantUnchanged bool
		wantCode      int
		wantLog       string
	}{
		{name: "own", repo: "qits-x-service", origin: ptr("qits-x-service"), wantUnchanged: true},
		{name: "another repository", repo: "qits-x-goservice", origin: ptr("qits-x-service"), wantLog: "qits-x-service released it, not qits-x-goservice"},
		{name: "no repository recorded", repo: "qits-x-goservice", origin: ptr(""), wantLog: "records no repository"},
		{name: "no origin recorded", repo: "qits-x-goservice", wantLog: "records no repository"},
		{name: "release names no repository", repo: "", origin: ptr("qits-x-service"), wantLog: "names no repository"},
		{name: "4xx", repo: "qits-x-service", origin: ptr("qits-x-service"), status: http.StatusForbidden, wantLog: "answered 403"},
		{name: "5xx", repo: "qits-x-service", origin: ptr("qits-x-service"), status: http.StatusBadGateway, wantCode: ExitStore},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newStore(t)
			f := newFixture(t)
			f.m.Repository = c.repo
			f.m.Artifacts[1].IfChanged = true
			raw, _ := json.Marshal(f.m)
			f.env[EnvManifest] = string(raw)
			// A first release records each package's content hash; it
			// becomes the newest version's, released earlier.
			f.stage(t)
			if code, _, errs := f.publishNow(t); code != 0 {
				t.Fatal(errs)
			}
			for k, h := range s.hashes {
				delete(s.hashes, k)
				switch {
				case strings.HasPrefix(k, mavenKey), strings.HasPrefix(k, npmKey):
					s.hashes[k[:strings.LastIndex(k, "/")+1]+older] = h
				default:
					s.hashes[k[:strings.LastIndex(k, "/")+1]+goOlder] = h
				}
			}
			s.puts = map[string][]byte{}
			s.origins = map[string]string{}
			if c.origin != nil {
				s.origins[mavenKey+older] = *c.origin
				s.origins[npmKey+older] = *c.origin
			}
			s.originsStatus, s.originReads = c.status, 0

			f.stage(t)
			code, out, errs := f.publishNow(t)
			if code != c.wantCode {
				t.Fatalf("%d %s %s", code, out, errs)
			}
			if c.wantCode != 0 {
				if !strings.Contains(errs, "release-origins") {
					t.Fatal(errs)
				}
				return
			}
			sum, _ := ParseSummary(out)
			if sum.Artifacts[0].Outcome != OutcomeUnchanged {
				t.Fatalf("go: %+v", sum.Artifacts[0])
			}
			for _, i := range []int{1, 2} {
				p := sum.Artifacts[i]
				if c.wantUnchanged && (p.Outcome != OutcomeUnchanged || p.Since != older) {
					t.Fatalf("%s: %+v\n%s", p.Type, p, errs)
				}
				if !c.wantUnchanged && (p.Outcome != OutcomePublished || p.Version != version) {
					t.Fatalf("%s: %+v\n%s", p.Type, p, errs)
				}
			}
			uploaded := map[string]bool{}
			for _, p := range []string{"/artifacts/maven/maven/eu/wohlben/qits/lib/" + version + "/lib-" + version + ".jar", "/artifacts/npm/npm/@qits/ui"} {
				_, uploaded[p] = s.puts[p]
				if uploaded[p] == c.wantUnchanged {
					t.Fatalf("upload of %s: %v\n%s", p, uploaded[p], errs)
				}
			}
			if !strings.Contains(errs, c.wantLog) {
				t.Fatalf("no %q in %s", c.wantLog, errs)
			}
			if want := map[bool]int{true: 2, false: 0}[c.repo != ""]; s.originReads != want {
				t.Fatalf("%d release-origin reads, want %d (Go is never asked)", s.originReads, want)
			}
		})
	}
}

// A store that fails is ExitStore (run again); a refusal is 1; the check
// refusing publishes nothing.
func TestStoreFailuresAndRefusals(t *testing.T) {
	s, _ := newStore(t)
	f := newFixture(t)
	f.stage(t)
	s.refuse = http.StatusServiceUnavailable
	if code, _, errs := f.publishNow(t); code != ExitStore {
		t.Fatalf("%d %s", code, errs)
	}
	s.refuse, s.putNo = 0, http.StatusForbidden
	if code, _, errs := f.publishNow(t); code != 1 || !strings.Contains(errs, "answered 403") {
		t.Fatalf("%d %s", code, errs)
	}
	s.putNo = 0
	write(t, filepath.Join(f.dir(), "a9.jar"), "x")
	if code, _, errs := f.publishNow(t); code != 1 || !strings.Contains(errs, "the check refused") || len(s.puts) != 0 {
		t.Fatalf("%d %s", code, errs)
	}
}

// A copy changed between the check and the upload is refused.
func TestAChangedCopyIsRefused(t *testing.T) {
	r := registry{}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a1.zip"), "changed")
	if _, err := r.load(dir, Checked{ID: "a1", Files: map[string]string{"a1.zip": "00"}}); err == nil || !strings.Contains(err.Error(), "changed after the check") {
		t.Fatal(err)
	}
}

// An SBOM the store holds that differs in serialNumber and timestamp
// alone passes; one with other components does not.
func TestSbomAlreadyHeld(t *testing.T) {
	s, srv := newStore(t)
	r := registry{base: srv.URL, token: "t"}
	a := Artifact{ID: "a1", Type: TypeGo, Name: "x", Sbom: "s.json"}
	s.sboms["/artifacts/sboms/go/x/-/"+version] = []byte(strings.Replace(sbomDoc, "urn:1", "urn:2", 1))
	if err := r.sbom(a, version, map[string][]byte{"a1.sbom.json": []byte(sbomDoc)}); err != nil {
		t.Fatal(err)
	}
	s.sboms["/artifacts/sboms/go/x/-/"+version] = []byte(strings.Replace(sbomDoc, "pkg:golang/x@v1", "pkg:golang/y@v1", 1))
	if err := r.sbom(a, version, map[string][]byte{"a1.sbom.json": []byte(sbomDoc)}); err == nil {
		t.Fatal("another SBOM passed")
	}
}

func TestEnvironmentRefusals(t *testing.T) {
	var out, errs bytes.Buffer
	none := func(string) string { return "" }
	if StageMain(none, &out, &errs) != 2 || PublishMain(none, &out, &errs) != 2 || CheckMain(none, &out, &errs) != 2 {
		t.Fatal("an empty environment was taken")
	}
	f := newFixture(t)
	f.env["QITS_TOKEN"] = ""
	if PublishMain(f.getenv, &out, &errs) != 2 {
		t.Fatal("no token was taken")
	}
	f.env["QITS_WORKTREE"] = "/etc"
	if StageMain(f.getenv, &out, &errs) != 2 {
		t.Fatal("another worktree was taken")
	}
}

func TestDeclareRefusesWhatItCannotName(t *testing.T) {
	for name, yml := range map[string]string{
		"a path out":       "artifacts:\n  - { type: go, name: x, path: ../x }\n",
		"a bad maven name": "artifacts:\n  - { type: maven, name: x }\n",
		"publish word":     "artifacts:\n  - { type: npm, name: x, publish: sometimes }\n",
		"no go.mod":        "artifacts:\n  - { type: go, name: x, path: nowhere }\n",
		"not yaml":         "artifacts: [",
		"an anchor":        "a: &x {type: go, name: x}\nartifacts:\n  - *x\n",
		"a key twice":      "artifacts: []\nartifacts: []\n",
		"sbom not json":    "artifacts:\n  - { type: npm, name: x, sbom: s.txt }\n",
	} {
		if _, _, err := Declare([]byte(yml), []string{"go.mod"}, version, goVersion, modulePrefix); err == nil {
			t.Fatalf("%s was taken", name)
		}
	}
	m, blocked, err := Declare([]byte("artifacts:\n  - { type: docs, name: d }\n  - { type: bespoke, name: x }\n"), nil, version, goVersion, modulePrefix)
	if err != nil || len(m.Artifacts) != 0 || len(blocked) != 2 {
		t.Fatalf("%+v %+v %v", m, blocked, err)
	}
	if _, _, err := Declare(nil, nil, "x", goVersion, modulePrefix); err == nil {
		t.Fatal("a bad version was taken")
	}
}

// The content hash is the CLI's: one fixed text, in the order HashManifest
// writes it.
func TestContentHashText(t *testing.T) {
	m := &hashManifest{kind: "npm"}
	_ = m.file("b", []byte("2"))
	_ = m.file("a", []byte("1"))
	want := "qits-content-hash\tv1\ntype\tnpm\nf\t" + mustHex([]byte("1")) + "\ta\nf\t" + mustHex([]byte("2")) + "\tb\ns\tnone\n"
	if m.text() != want {
		t.Fatalf("%q", m.text())
	}
	if err := m.file("a\tb", nil); err == nil {
		t.Fatal("a tab was taken")
	}
	got, err := manifestWithoutVersion([]byte(`{"version":"1","b":[1.50,true,null],"a":"x\u0001\"\n"}`))
	if err != nil || string(got) != `{"a":"x\u0001\"\n","b":[1.50,true,null]}` {
		t.Fatalf("%s %v", got, err)
	}
	lines, err := sbomLines([]byte(sbomDoc))
	if err != nil || strings.Join(lines, "|") != "c\tpkg:golang/x\tv1\tsha-256=ab|e\t<root>\tpkg:golang/x" {
		t.Fatalf("%q %v", lines, err)
	}
	if _, err := sbomLines([]byte(`{}`)); err == nil {
		t.Fatal("an empty SBOM was hashed")
	}
	if caseEscape("qits.x/Ab") != "qits.x/!ab" {
		t.Fatal(caseEscape("qits.x/Ab"))
	}
}

func TestParseManifestRefusesWhatAStepIsNotTold(t *testing.T) {
	for _, raw := range []string{"{", `{"version":"x","goVersion":"v0.20260101.1"}`,
		`{"version":"2026.1.1","goVersion":"v0.20260101.1","artifacts":[{"id":"a1","type":"go","name":"x","module":"qits.d/x","path":".","files":["../x"]}]}`,
		`{"version":"2026.1.1","goVersion":"v0.20260101.1","artifacts":[{"id":"a1","type":"rpm","name":"x","path":"."}]}`,
		"gz:!!!not-base64!!!",
		"gz:AAAA",
		strings.Repeat("x", MaxManifest+1)} {
		if _, err := ParseManifest(raw); err == nil {
			t.Fatalf("%.80s was taken", raw)
		}
	}
}

func TestEncodeAndParseLargeBoundManifest(t *testing.T) {
	files := make([]string, 220)
	tags := make(map[string]string, len(files))
	for i := range files {
		name := fmt.Sprintf("a-very-descriptive-provider-state-name-%03d/operationNameWithLongPath-%03d.json", i, i)
		files[i] = name
		tags[name] = mustHex([]byte(name))
	}
	m := Manifest{
		Version:   version,
		GoVersion: goVersion,
		Artifacts: []Artifact{
			{ID: "a1", Type: TypeMaven, Name: "eu.wohlben.qits:qits-system-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-system", Files: files, Tag: tags},
			{ID: "a2", Type: TypeNpm, Name: "@qits/system-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-system", Files: files, Tag: tags},
			{ID: "a3", Type: TypeGo, Name: "qits-system-golden-masters", Module: "qits.example.org/qits-system-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-system", Files: files, Tag: tags},
		},
	}
	plain, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) <= MaxManifest {
		t.Fatalf("expected plain manifest > %d bytes, got %d", MaxManifest, len(plain))
	}
	encoded, err := EncodeManifest(m)
	if err != nil {
		t.Fatalf("EncodeManifest failed: %v", err)
	}
	if !strings.HasPrefix(encoded, manifestGzipPrefix) || len(encoded) > MaxManifest {
		t.Fatalf("expected gz:-prefixed manifest <= %d bytes, got len=%d prefix=%q", MaxManifest, len(encoded), encoded[:min(10, len(encoded))])
	}
	parsed, err := ParseManifest(encoded)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if len(parsed.Artifacts) != 3 || len(parsed.Artifacts[0].Tag) != len(files) {
		t.Fatalf("round-trip mismatch: %d artifacts", len(parsed.Artifacts))
	}
}

func TestChunkedManifestEnvRoundTrip(t *testing.T) {
	files := make([]string, 500)
	tags := make(map[string]string, len(files))
	for i := range files {
		name := fmt.Sprintf("a-very-descriptive-provider-state-name-%03d/operationNameWithLongPath-%03d.json", i, i)
		files[i] = name
		tags[name] = mustHex([]byte(name))
	}
	m := Manifest{
		Version:   version,
		GoVersion: goVersion,
		Artifacts: []Artifact{
			{ID: "a1", Type: TypeMaven, Name: "eu.wohlben.qits:qits-projects-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-projects", Files: files, Tag: tags},
			{ID: "a2", Type: TypeNpm, Name: "@qits/projects-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-projects", Files: files, Tag: tags},
			{ID: "a3", Type: TypeGo, Name: "qits-projects-golden-masters", Module: "qits.example.org/qits-projects-golden-masters", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-projects", Files: files, Tag: tags},
			{ID: "a4", Type: TypeMaven, Name: "eu.wohlben.qits:qits-projects-golden-masters-v2", Path: "golden-masters", ContractKind: ContractKindGoldenMasters, ContractApp: "qits-projects", Files: files, Tag: tags},
		},
	}
	env := map[string]string{}
	if err := WriteManifestEnv(env, m); err != nil {
		t.Fatalf("WriteManifestEnv failed: %v", err)
	}
	if env[EnvManifestChunks] == "" || env[EnvManifestChunks] == "1" {
		t.Fatalf("expected multi-chunk manifest, got chunks=%q", env[EnvManifestChunks])
	}
	for k, v := range env {
		if len(v) > MaxManifest {
			t.Fatalf("env %s exceeds MaxManifest: %d > %d", k, len(v), MaxManifest)
		}
	}
	parsed, vars, err := ReadManifestEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ReadManifestEnv failed: %v", err)
	}
	if len(parsed.Artifacts) != 4 || len(parsed.Artifacts[3].Tag) != len(files) {
		t.Fatalf("chunked round-trip mismatch: %d artifacts", len(parsed.Artifacts))
	}
	if len(vars) < 3 {
		t.Fatalf("expected forwarded chunk vars, got %d", len(vars))
	}
}

func mustHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ledgerKey is where the fake store records an upload's content hash.
func ledgerKey(p string, body []byte) string {
	switch {
	case strings.HasPrefix(p, "/artifacts/go/go/"):
		rest := strings.TrimPrefix(p, "/artifacts/go/go/")
		mod, ver, _ := strings.Cut(rest, "/@v/")
		return "go/" + mod + "/-/" + strings.TrimSuffix(ver, ".zip")
	case strings.HasPrefix(p, "/artifacts/maven/maven/"):
		parts := strings.Split(strings.TrimPrefix(p, "/artifacts/maven/maven/"), "/")
		n := len(parts)
		return "maven/" + strings.Join(parts[:n-3], ".") + ":" + parts[n-3] + "/-/" + parts[n-2]
	default:
		var doc struct {
			Name     string         `json:"name"`
			Versions map[string]any `json:"versions"`
		}
		_ = json.Unmarshal(body, &doc)
		for v := range doc.Versions {
			return "npm/" + doc.Name + "/-/" + v
		}
	}
	return ""
}

// The pom parser refuses a directive and a coordinate twice on its own,
// whatever the tag holds.
func TestPomCoordinatesStrict(t *testing.T) {
	if _, _, _, err := pomCoordinates([]byte(`<!DOCTYPE x [<!ENTITY e "x">]>` + pom)); err == nil || !strings.Contains(err.Error(), "DOCTYPE") {
		t.Fatal(err)
	}
	if _, _, _, err := pomCoordinates([]byte(strings.Replace(pom, "</project>", "<version>9</version></project>", 1))); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatal(err)
	}
	if _, _, _, err := pomCoordinates([]byte("<project>")); err == nil {
		t.Fatal("a broken pom was read")
	}
}

func ptr[T any](v T) *T { return &v }

// A runner that hands secrets as files (qits-3510): the token is read from
// the file QITS_TOKEN_FILE names, never the check child.
func TestPublishReadsTheTokenFromItsFile(t *testing.T) {
	s, _ := newStore(t)
	f := newFixture(t)
	f.stage(t)
	file := filepath.Join(t.TempDir(), "QITS_TOKEN")
	if err := os.WriteFile(file, []byte("file-token"), 0o400); err != nil {
		t.Fatal(err)
	}
	f.env["QITS_TOKEN"], f.env["QITS_TOKEN_FILE"] = "", file
	code, _, errs := f.publishNow(t)
	if code != 0 {
		t.Fatal(errs)
	}
	if len(s.auth) == 0 {
		t.Fatal("nothing was sent")
	}
	for _, a := range s.auth {
		if a != "Bearer file-token" {
			t.Fatalf("%q", a)
		}
	}
}
