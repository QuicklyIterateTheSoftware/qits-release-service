package changelogs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type tokens struct{ err error }

func (t tokens) Token(context.Context) (string, error) { return "tok", t.err }

// The changelog is read at the CLI's path, with the service's bearer; a
// 404 is "not published", anything else no answer.
func TestChangelog(t *testing.T) {
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.EscapedPath()
		switch {
		case strings.Contains(path, "/missing/"):
			http.NotFound(w, r)
		case strings.Contains(path, "/broken/"):
			w.WriteHeader(http.StatusBadGateway)
		case strings.Contains(path, "/huge/"):
			w.Write([]byte(strings.Repeat("x", maxBytes+1)))
		case strings.Contains(path, "/cut/"):
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("short"))
		default:
			w.Write([]byte("# notes\n"))
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/", tokens{})
	got, err := c.Changelog(context.Background(), "qits-x", "2026.1204.1")
	if err != nil || got != "# notes\n" || auth != "Bearer tok" || path != "/artifacts/docs/docs/@changelog/qits-x/-/2026.1204.1/CHANGELOG.md" {
		t.Fatalf("%q %v %q %q", got, err, auth, path)
	}
	if _, err := c.Changelog(context.Background(), "missing", "1"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, repo := range []string{"broken", "huge", "cut"} {
		if _, err := c.Changelog(context.Background(), repo, "1"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", repo, err)
		}
	}
	if _, err := New(srv.URL, tokens{err: errors.New("idp down")}).Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("no token, an answer")
	}
	if _, err := New("http://127.0.0.1:1", tokens{}).Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("nothing listening, an answer")
	}
	if _, err := (&Client{Origin: "http://a b", HTTP: http.DefaultClient}).Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("a bad origin")
	}
}
