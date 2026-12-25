package deployedpacts

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The cases of the qits CLI's DeployedPactsCommandTest, against one fake
// platform that is both qits-maintenance and qits-artifacts.

const (
	provider = "qits-projects-service"
	consumer = "qits-maintenance-service"
	artifact = consumer + "-pacts-" + provider
	list     = "/maintenance/api/deployed-pacts"
	older    = "2026.1028.235307"
	newer    = "2026.1030.200000"
	pactFile = consumer + "_" + provider + ".json"
	token    = "ci-run-token"
)

// What the step itself uses.
var stepClient, stepWaits = newClient, waits

type platform struct {
	t       *testing.T
	url     string
	answers map[string]func(http.ResponseWriter)
	asked   []string
	out     string
}

func newPlatform(t *testing.T) *platform {
	p := &platform{t: t, answers: map[string]func(http.ResponseWriter){}, out: filepath.Join(t.TempDir(), "qits-deployed-pacts.Ab1", "out")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.asked = append(p.asked, r.URL.RequestURI())
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("%s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		if a := p.answers[r.URL.Path]; a != nil {
			a(w)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	if err := os.MkdirAll(p.out, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { newClient, waits = stepClient, stepWaits })
	waits = []time.Duration{0, 0}
	newClient = func(domain, tok string, log io.Writer) *Client {
		c := stepClient(domain, tok, log)
		if c.Maintenance != "https://maintenance.qits.example.org" || c.Artifacts != "https://registry.qits.example.org" {
			t.Errorf("the platform is asked at %s and %s", c.Maintenance, c.Artifacts)
		}
		c.Maintenance, c.Artifacts = p.url, p.url
		return c
	}
	return p
}

func (p *platform) answer(path string, status int, body []byte) {
	p.answers[path] = func(w http.ResponseWriter) { w.WriteHeader(status); _, _ = w.Write(body) }
}

func (p *platform) pacts(entries ...string) {
	p.answer(list, 200, []byte(`{"provider":"`+provider+`","pacts":[`+strings.Join(entries, ",")+`]}`))
}

// fetch runs the command as the step does.
func (p *platform) fetch(env map[string]string) (code int, stdout, stderr string) {
	vars := map[string]string{"QITS_DOMAIN": "example.org", "QITS_TOKEN": token, EnvProviders: provider, EnvOut: p.out}
	maps.Copy(vars, env)
	var out, errs bytes.Buffer
	code = Main(func(k string) string { return vars[k] }, &out, &errs)
	if strings.Contains(out.String()+errs.String(), token) {
		p.t.Errorf("the token is in the log:\n%s%s", &out, &errs)
	}
	return code, out.String(), errs.String()
}

// files are the files under out, with their content.
func (p *platform) files() map[string]string {
	found := map[string]string{}
	err := fs.WalkDir(os.DirFS(p.out), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(filepath.Join(p.out, name))
		found[name] = string(b)
		return err
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return found
}

func entry(version string, deployed ...string) string {
	return fmt.Sprintf(`{"consumerRepository":%q,"groupId":"eu.wohlben.qits","artifactId":%q,"pactVersion":%q,"deployedVersions":["%s"]}`,
		consumer, artifact, version, strings.Join(deployed, `","`))
}

func jarPath(version string) string {
	return "/artifacts/maven/maven/eu/wohlben/qits/" + artifact + "/" + version + "/" + artifact + "-" + version + ".jar"
}

// jar holds files as name, content pairs, a directory being a name that ends in a slash.
func jar(t *testing.T, files ...string) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	files = append([]string{"META-INF/", "", "META-INF/MANIFEST.MF", "Manifest-Version: 1.0\n", "pacts/", ""}, files...)
	for i := 0; i < len(files); i += 2 {
		w, err := z.Create(files[i])
		if err == nil && files[i+1] != "" {
			_, err = io.WriteString(w, files[i+1])
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func at(version string) string { return provider + "/" + consumer + "/" + version + "/" + pactFile }

func TestTwoVersionsOfOneConsumerAreEachWritten(t *testing.T) {
	p := newPlatform(t)
	p.pacts(entry(older, "2026.1030.192107", "2026.1029.90000"), entry(newer, `2026.1030.204903\nx`))
	p.answer(jarPath(older), 200, jar(t, "pacts/"+pactFile, "old"))
	p.answer(jarPath(newer), 200, jar(t, "pacts/"+pactFile, "new"))
	code, out, errs := p.fetch(nil)
	want := "fetched " + consumer + " pact " + older + " for deployed 2026.1030.192107, 2026.1029.90000\n" +
		"fetched " + consumer + " pact " + newer + " for deployed 2026.1030.204903?x\n"
	if code != 0 || out != want || errs != "" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if got := p.files(); !maps.Equal(got, map[string]string{at(older): "old", at(newer): "new"}) {
		t.Fatalf("%v", got)
	}
	if p.asked[0] != list+"?provider="+provider {
		t.Fatalf("%v", p.asked)
	}
}

func TestOnlyThisProvidersTopLevelPactsAreUnpacked(t *testing.T) {
	p := newPlatform(t)
	// The same consumer version twice: the later package replaces the earlier.
	other := strings.Replace(entry(older, "1"), artifact, "another-package", 1)
	p.pacts(other, entry(older, "1"))
	p.answer(strings.ReplaceAll(jarPath(older), artifact, "another-package"), 200, jar(t, "pacts/stale_"+provider+".json", "stale"))
	p.answer(jarPath(older), 200, jar(t,
		"pacts/"+pactFile, "mine",
		"pacts/"+consumer+"_qits-ci-service.json", "another provider's",
		"pacts/nested/"+pactFile, "nested",
		"pacts/../../"+pactFile, "outside",
		"pacts/.x_"+provider+".json", "hidden",
		"pacts/_"+provider+".json", "no consumer",
		"golden-masters/"+pactFile, "elsewhere"))
	if code, _, errs := p.fetch(nil); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if got := p.files(); !maps.Equal(got, map[string]string{at(older): "mine"}) {
		t.Fatalf("%v", got)
	}
}

func TestNoDeployedConsumerIsSuccessWithAnEmptyDirectory(t *testing.T) {
	p := newPlatform(t)
	p.pacts()
	code, out, errs := p.fetch(nil)
	if code != 0 || out != "no deployed consumer pacts for "+provider+"\n" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if entries, err := os.ReadDir(filepath.Join(p.out, provider)); err != nil || len(entries) != 0 {
		t.Fatalf("%v %v", entries, err)
	}
}

// Each provider name has a directory of its own; one that fails fails all.
func TestEachProviderIsFetched(t *testing.T) {
	p := newPlatform(t)
	p.pacts()
	if code, _, errs := p.fetch(map[string]string{EnvProviders: provider + " qits-former-service"}); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if want := []string{list + "?provider=" + provider, list + "?provider=qits-former-service"}; !slices.Equal(p.asked, want) {
		t.Fatalf("%v", p.asked)
	}
	for _, name := range []string{provider, "qits-former-service"} {
		if _, err := os.Stat(filepath.Join(p.out, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// The limit holds for all of a provider's pacts together.
func TestPactsThatAreTooLargeTogetherFail(t *testing.T) {
	p := newPlatform(t)
	half := strings.Repeat("0", maxBytes/2+1)
	p.pacts(entry(older, "1"), entry(newer, "2"))
	p.answer(jarPath(older), 200, jar(t, "pacts/"+pactFile, half))
	p.answer(jarPath(newer), 200, jar(t, "pacts/"+pactFile, half))
	if code, _, errs := p.fetch(nil); code != 1 || !strings.Contains(errs, "unpack to more than") {
		t.Fatalf("%d %s", code, errs)
	}
}

// Whatever keeps a deployed pact from being fetched fails the fetch.
func TestAFetchThatIsNotWholeFails(t *testing.T) {
	large := "0"
	for len(large) <= maxFile {
		large += large
	}
	for name, c := range map[string]struct {
		set   func(p *platform)
		want  string
		tries int // requests in all
	}{
		"maintenance cannot say what serves": {func(p *platform) {
			p.answer(list, 503, []byte(`{"message":"qits-deployments did not answer `+token+`"}`))
		}, "HTTP 503: \"{\\\"message\\\":\\\"qits-deployments did not answer <redacted>", 3},
		"maintenance refuses":      {func(p *platform) { p.answer(list, 403, nil) }, "HTTP 403", 1},
		"no JSON":                  {func(p *platform) { p.answer(list, 200, []byte("<html>")) }, "cannot be read", 1},
		"no list":                  {func(p *platform) { p.answer(list, 200, []byte(`{}`)) }, "without a pacts list", 1},
		"an entry that is nothing": {func(p *platform) { p.pacts("null") }, "consumerRepository is not a plain name", 1},
		"a consumer that leaves":   {func(p *platform) { p.pacts(strings.Replace(entry(older, "1"), consumer, "../etc", 1)) }, "consumerRepository is not a plain name", 1},
		"a version that leaves":    {func(p *platform) { p.pacts(entry("1..2", "1")) }, "pactVersion is not a plain name", 1},
		"an artifact with a slash": {func(p *platform) { p.pacts(strings.Replace(entry(older, "1"), artifact, "a/b", 1)) }, "artifactId is not a plain name", 1},
		"a group that is no group": {func(p *platform) { p.pacts(strings.Replace(entry(older, "1"), "eu.wohlben", "eu..", 1)) }, "groupId is not a plain name", 1},
		"a jar that is not there":  {func(p *platform) { p.pacts(entry(older, "1")) }, "cannot download eu.wohlben.qits:" + artifact + ":" + older, 2},
		"a jar that is no jar":     {func(p *platform) { p.pacts(entry(older, "1")); p.answer(jarPath(older), 200, []byte("x")) }, "not a readable jar", 2},
		"a jar without the pact":   {func(p *platform) { p.pacts(entry(older, "1")); p.answer(jarPath(older), 200, jar(t)) }, "holds no pacts/*_" + provider + ".json", 2},
		"a jar that is too large":  {func(p *platform) { p.pacts(entry(older, "1")); p.answer(jarPath(older), 200, []byte(large)) }, "larger", 2},
		"a pact that is too large": {func(p *platform) {
			p.pacts(entry(older, "1"))
			p.answer(jarPath(older), 200, jar(t, "pacts/"+pactFile, large))
		}, "unpack to more than", 2},
		"many pacts": {func(p *platform) {
			var files []string
			for i := range maxFiles + 1 {
				files = append(files, fmt.Sprintf("pacts/c%d_%s.json", i, provider), "{}")
			}
			p.pacts(entry(older, "1"))
			p.answer(jarPath(older), 200, jar(t, files...))
		}, "more than 1000 files", 2},
		"a redirect is not followed": {func(p *platform) {
			p.answers[list] = func(w http.ResponseWriter) { w.Header().Set("Location", p.url+"/x"); w.WriteHeader(302) }
		}, "HTTP 302", 1},
		"an answer that is cut": {func(p *platform) {
			p.answers[list] = func(w http.ResponseWriter) { w.Header().Set("Content-Length", "9"); _, _ = w.Write([]byte("{")) }
		}, "unexpected EOF", 3},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlatform(t)
			c.set(p)
			code, _, errs := p.fetch(nil)
			if code != 1 || !strings.Contains(errs, c.want) || !strings.Contains(errs, "could not fetch the deployed consumers' pacts for "+provider) {
				t.Fatalf("%d %s", code, errs)
			}
			if len(p.asked) != c.tries {
				t.Fatalf("%d requests: %v", len(p.asked), p.asked)
			}
			if got := p.files(); len(got) != 0 {
				t.Fatalf("written: %v", slices.Collect(maps.Keys(got)))
			}
		})
	}
}

// Nothing answers: the fetch fails, as the CLI does.
func TestAPeerThatCannotBeReachedFails(t *testing.T) {
	p := newPlatform(t)
	p.url = "http://127.0.0.1:1"
	code, _, errs := p.fetch(nil)
	if code != 1 || strings.Count(errs, "trying again") != 2 || !strings.Contains(errs, "connection refused") {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestAFailureThatPassesIsTriedAgain(t *testing.T) {
	p := newPlatform(t)
	tries := 0
	p.answers[list] = func(w http.ResponseWriter) {
		if tries++; tries < 3 {
			w.WriteHeader(502)
			return
		}
		_, _ = io.WriteString(w, `{"pacts":[]}`)
	}
	if code, _, errs := p.fetch(nil); code != 0 || tries != 3 || strings.Count(errs, "trying again") != 2 {
		t.Fatalf("%d %d %s", code, tries, errs)
	}
	// The step's time is up: it waits no more.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Client{Maintenance: p.url, Token: token, HTTP: http.DefaultClient, Waits: []time.Duration{time.Hour}, Log: io.Discard}
	if _, err := c.List(ctx, provider); err == nil {
		t.Fatal("a cancelled fetch passed")
	}
}

func TestAWrongEnvironmentIsRefused(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no token":            {"QITS_TOKEN": ""},
		"no domain":           {"QITS_DOMAIN": "a/b"},
		"no provider":         {EnvProviders: " "},
		"a hostile provider":  {EnvProviders: "../x"},
		"no directory":        {EnvOut: ""},
		"another directory":   {EnvOut: "/work/state/deployed-pacts"},
		"a path that leaves":  {EnvOut: "/tmp/../work/qits-deployed-pacts.a/out"},
		"an unreadable token": {"QITS_TOKEN_FILE": "/nowhere/token"},
	} {
		p := newPlatform(t)
		if code, _, errs := p.fetch(env); code != 2 || len(p.asked) != 0 {
			t.Errorf("%s: %d %s %v", name, code, errs, p.asked)
		}
	}
	// The runner hands the token as a file.
	p := newPlatform(t)
	p.pacts()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := p.fetch(map[string]string{"QITS_TOKEN": "", "QITS_TOKEN_FILE": file}); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
}

// A list that names a pact is told before a download may fail, bound to the
// step's nonce; an empty list and a failed one are not (qits-4846).
func TestTheListedPactsAreCounted(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	for name, c := range map[string]struct {
		set  func(p *platform)
		code int
		want int
		told bool
	}{
		"two pacts": {func(p *platform) {
			p.pacts(entry(older, "1"), entry(newer, "2"))
			p.answer(jarPath(older), 200, jar(t, "pacts/"+pactFile, "old"))
			p.answer(jarPath(newer), 200, jar(t, "pacts/"+pactFile, "new"))
		}, 0, 2, true},
		"a jar that is not there": {func(p *platform) { p.pacts(entry(older, "1")) }, 1, 1, true},
		"no pact":                 {func(p *platform) { p.pacts() }, 0, 0, false},
		"no list":                 {func(p *platform) { p.answer(list, 403, nil) }, 1, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlatform(t)
			c.set(p)
			code, out, _ := p.fetch(map[string]string{tool.EnvNonce: nonce})
			n, told := ParseCount(tool.BoundLines(out, nonce))
			if code != c.code || n != c.want || told != c.told {
				t.Fatalf("%d, %d %v: %q", code, n, told, out)
			}
			if n, told := ParseCount(out); n != 0 || told {
				t.Fatalf("a line without the nonce counts: %q", out)
			}
		})
	}
	if n, told := ParseCount(CountPrefix + "0"); n != 0 || !told {
		t.Fatalf("none fetched: %d %v", n, told)
	}
	if n, told := ParseCount(CountPrefix + "3\n" + CountPrefix + "0\n" + CountPrefix + "x"); n != 3 || !told {
		t.Fatalf("%d %v", n, told)
	}
}

// qits-5294: the last line counts, and only a whole SHA-256 is a set.
func TestTheSetOfPactsIsParsed(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("0", 64)
	for log, want := range map[string]string{
		"":                                   "",
		CountPrefix + "2":                    "",
		SetPrefix + a:                        a,
		SetPrefix + a + "\n" + SetPrefix + b: b,
		SetPrefix + a + "\n" + SetPrefix:     "",
		SetPrefix + a[1:]:                    "",
		SetPrefix + a + "a":                  "",
		SetPrefix + a + " ":                  "",
		SetPrefix + strings.Repeat("A", 64):  "",
		"x " + SetPrefix + a:                 "",
	} {
		if got := ParseSet(log); got != want {
			t.Errorf("%q: %q", log, got)
		}
	}
	if n, told := ParseCount(SetPrefix + a); n != 0 || told {
		t.Fatalf("a set is no count: %d", n)
	}
}
