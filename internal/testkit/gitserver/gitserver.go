// Package gitserver is a githost's git over HTTPS for tests: git
// http-backend behind a TLS server that admits one bearer as the basic-auth
// password, as the githost admits a step's token. A step's checkout runs
// against it for real.
package gitserver

import (
	"crypto/subtle"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Token is the bearer the server admits.
const Token = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJxaXRzLXJlbGVhc2UifQ.c2lnbmF0dXJl"

// Served is one request the server answered.
type Served struct {
	Path       string
	Authorized bool
	// Bytes is the size of the answer's body.
	Bytes int
}

// Server is a git host over HTTPS.
type Server struct {
	// URL is the origin: https://127.0.0.1:<port>.
	URL string
	// CAFile is the server certificate, for GIT_SSL_CAINFO.
	CAFile string
	// Root holds the bare repositories, <project>/<name>.
	Root string

	mu     sync.Mutex
	served []Served
}

// New starts a server for the test.
func New(t testing.TB) *Server {
	t.Helper()
	exe, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal("git is needed: ", err)
	}
	s := &Server{Root: t.TempDir()}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(exe)), "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + s.Root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + s.Root},
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, ok := r.BasicAuth()
		authorized := ok && subtle.ConstantTimeCompare([]byte(password), []byte(Token)) == 1
		counted := &counter{ResponseWriter: w}
		if authorized {
			backend.ServeHTTP(counted, r)
		} else {
			w.Header().Set("WWW-Authenticate", `Basic realm="githost"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
		s.mu.Lock()
		s.served = append(s.served, Served{Path: r.URL.RequestURI(), Authorized: authorized, Bytes: counted.n})
		s.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	s.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(s.CAFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

type counter struct {
	http.ResponseWriter
	n int
}

func (c *counter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += n
	return n, err
}

// Served are the requests answered so far.
func (s *Server) Served() []Served {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Served(nil), s.served...)
}

// Repo is a repository on the server and a working clone to commit from.
type Repo struct {
	// URL is its address on the server: <origin>/git/<project>/<name>.
	URL  string
	bare string
	work string
	t    testing.TB
}

// Repo makes project/name with main at a first commit.
func (s *Server) Repo(t testing.TB, project, name string) *Repo {
	t.Helper()
	r := &Repo{URL: s.URL + "/git/" + project + "/" + name, bare: filepath.Join(s.Root, project, name), work: t.TempDir(), t: t}
	Git(t, "", "init", "--quiet", "--bare", "-b", "main", r.bare)
	Git(t, r.work, "init", "--quiet", "-b", "main", ".")
	r.Commit("main", "README.md", "a repository\n")
	return r
}

// Commit writes path on branch (made off main when it is new), commits and
// pushes it, and answers the commit.
func (r *Repo) Commit(branch, path, content string) string {
	r.t.Helper()
	return r.CommitMode(branch, path, content, 0o644)
}

// CommitMode is Commit with the file's mode: 0o755 commits an executable.
func (r *Repo) CommitMode(branch, path, content string, mode os.FileMode) string {
	r.t.Helper()
	if Git(r.t, r.work, "rev-parse", "--verify", "--quiet", "HEAD^{commit}") != "" {
		if Git(r.t, r.work, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch) != "" {
			Git(r.t, r.work, "checkout", "--quiet", branch)
		} else {
			Git(r.t, r.work, "checkout", "--quiet", "-b", branch, "main")
		}
	}
	file := filepath.Join(r.work, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chmod(file, mode); err != nil {
		r.t.Fatal(err)
	}
	Git(r.t, r.work, "add", "--", path)
	Git(r.t, r.work, "commit", "--quiet", "-m", "change "+path)
	Git(r.t, r.work, "push", "--quiet", "--force", r.bare, "HEAD:refs/heads/"+branch)
	return Git(r.t, r.work, "rev-parse", "HEAD")
}

// Tag tags the working clone's HEAD and pushes the tag.
func (r *Repo) Tag(name string) {
	r.t.Helper()
	Git(r.t, r.work, "tag", name)
	Git(r.t, r.work, "push", "--quiet", r.bare, "refs/tags/"+name)
}

// Head is where branch stands on the server.
func (r *Repo) Head(branch string) string {
	r.t.Helper()
	return Git(r.t, r.bare, "rev-parse", "refs/heads/"+branch)
}

// Bare is the repository's directory on the server.
func (r *Repo) Bare() string { return r.bare }

// Git runs git in dir with a clean configuration and answers its output,
// trimmed. A failure ends the test, except for rev-parse --verify, which
// answers "".
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = Env(t)
	out, err := cmd.Output()
	if err != nil {
		if len(args) > 1 && args[0] == "rev-parse" && args[1] == "--verify" {
			return ""
		}
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			msg = string(ee.Stderr)
		}
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(string(out))
}

// Env is a clean environment for git: no system or user configuration, and
// a committer.
func Env(t testing.TB) []string {
	return []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
}
