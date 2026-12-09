package clireleases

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

// listing is qits-artifacts' golden master
// the-qits-cli-published-as-a-daemon/listDaemons.json, with a second daemon.
const listing = `{"daemons":[{"name":"qits-other","versionCount":1,"latestVersion":"1.0.0"},
{"name":"qits-platform-access-cli","versionCount":1,"latestVersion":"2100.1.0",
"latestPublishedAt":"2026-01-01T00:00:00Z","sizeBytes":34}]}`

// The newest release is read from the store's listing with the service's
// bearer; a package it does not name, or names with no release version, is
// not published; anything else is no answer.
func TestLatest(t *testing.T) {
	var auth, path string
	body := listing
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.EscapedPath()
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	ctx := context.Background()
	c := New(srv.URL+"/", tokens{})
	got, err := c.Latest(ctx, "qits-platform-access-cli")
	if err != nil || got != "2100.1.0" || auth != "Bearer tok" || path != ListPath {
		t.Fatalf("%q %v %q %q", got, err, auth, path)
	}
	for _, pkg := range []string{"qits-none", "qits-other"} {
		if _, err := c.Latest(ctx, pkg); !errors.Is(err, ErrNotPublished) {
			t.Errorf("%s: %v", pkg, err)
		}
	}
	for name, b := range map[string]struct {
		status int
		body   string
	}{"answered 502": {http.StatusBadGateway, ""}, "not json": {http.StatusOK, "{"}, "huge": {http.StatusOK, strings.Repeat("x", maxBytes+1)}} {
		status, body = b.status, b.body
		if _, err := c.Latest(ctx, "qits-platform-access-cli"); err == nil || errors.Is(err, ErrNotPublished) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := New(srv.URL, tokens{err: errors.New("idp down")}).Latest(ctx, "x"); err == nil {
		t.Fatal("no token, an answer")
	}
	if _, err := (&Client{Origin: "http://a b", HTTP: http.DefaultClient}).Latest(ctx, "x"); err == nil {
		t.Fatal("a bad origin")
	}
}

// A body cut short is no answer.
func TestLatestCutShort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("short"))
	}))
	defer srv.Close()
	if _, err := New(srv.URL, tokens{}).Latest(context.Background(), "x"); err == nil || errors.Is(err, ErrNotPublished) {
		t.Fatal(err)
	}
}
