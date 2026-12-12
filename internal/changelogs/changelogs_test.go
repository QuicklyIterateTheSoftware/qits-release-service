package changelogs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	c.Sleep = noSleep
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
	closed := New("http://127.0.0.1:1", tokens{})
	closed.Sleep = noSleep
	if _, err := closed.Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("nothing listening, an answer")
	}
	if _, err := (&Client{Origin: "http://a b", HTTP: http.DefaultClient}).Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("a bad origin")
	}
}

func noSleep(context.Context, time.Duration) error { return nil }

// retrier is a client of srv that records its waits instead of sleeping.
func retrier(srv *httptest.Server, timeout time.Duration) (*Client, *[]time.Duration) {
	var waits []time.Duration
	c := New(srv.URL, tokens{})
	c.HTTP.Timeout = timeout
	c.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	return c, &waits
}

// A registry read that fails transiently is tried again, three attempts in
// all with waits of 2 s and 5 s; a 4xx is an answer (qits-3757).
func TestChangelogRetries(t *testing.T) {
	var mu sync.Mutex
	script := map[string][]int{}
	calls := map[string]int{}
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo := strings.Split(strings.TrimPrefix(r.URL.Path, DocsPath+"/@changelog/"), "/")[0]
		mu.Lock()
		n := calls[repo]
		calls[repo]++
		status := 200
		if n < len(script[repo]) {
			status = script[repo][n]
		}
		mu.Unlock()
		switch status {
		case 0: // a stall past the client's timeout
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case 200:
			w.Write([]byte("# notes\n"))
		default:
			w.WriteHeader(status)
		}
	}))
	defer srv.Close()
	script["stall-once"] = []int{0}
	script["unavailable"] = []int{503, 503}
	script["stalls"] = []int{0, 0, 0}
	script["gone"] = []int{404}
	script["refused"] = []int{403}

	count := func(repo string) int { mu.Lock(); defer mu.Unlock(); return calls[repo] }
	for _, repo := range []string{"stall-once", "unavailable"} {
		c, waits := retrier(srv, 200*time.Millisecond)
		got, err := c.Changelog(context.Background(), repo, "1")
		if err != nil || got != "# notes\n" {
			t.Fatalf("%s: %q %v", repo, got, err)
		}
		want := Backoff[:len(script[repo])]
		if !slices.Equal(*waits, want) || count(repo) != len(script[repo])+1 {
			t.Errorf("%s: waits %v calls %d", repo, *waits, count(repo))
		}
	}

	c, waits := retrier(srv, 200*time.Millisecond)
	_, err := c.Changelog(context.Background(), "stalls", "1")
	var ue *url.Error
	if err == nil || errors.Is(err, ErrNotFound) || !errors.As(err, &ue) || !ue.Timeout() {
		t.Fatalf("three stalls: %v", err)
	}
	if !slices.Equal(*waits, Backoff) || count("stalls") != 3 {
		t.Errorf("three stalls: waits %v calls %d", *waits, count("stalls"))
	}

	c, waits = retrier(srv, time.Second)
	if _, err := c.Changelog(context.Background(), "gone", "1"); !errors.Is(err, ErrNotFound) || len(*waits) != 0 || count("gone") != 1 {
		t.Errorf("404: %v waits %v calls %d", err, *waits, count("gone"))
	}
	if _, err := c.Changelog(context.Background(), "refused", "1"); err == nil || len(*waits) != 0 || count("refused") != 1 {
		t.Errorf("403: %v waits %v calls %d", err, *waits, count("refused"))
	}
	// No token is no transient failure of the registry.
	c = New(srv.URL, tokens{err: errors.New("idp down")})
	c.Sleep = func(context.Context, time.Duration) error { t.Error("a missing token retried"); return nil }
	if _, err := c.Changelog(context.Background(), "x", "1"); err == nil {
		t.Fatal("no token, an answer")
	}
	// An ended context stops the waiting.
	ctx, cancel := context.WithCancel(context.Background())
	c, _ = retrier(srv, time.Second)
	c.Sleep = nil
	cancel()
	if _, err := c.Changelog(ctx, "unavailable", "1"); err == nil {
		t.Fatal("a cancelled read answered")
	}
}
