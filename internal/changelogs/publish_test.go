package changelogs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestPackDeterministicTarGz(t *testing.T) {
	const md = "# qits-app 2026.1231.1\n\n_Initial release._\n\nassociated tickets:\n"
	a, err := Pack(md)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Pack(md)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("Pack is not byte-for-byte deterministic")
	}

	gz, err := gzip.NewReader(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Name != "CHANGELOG.md" || hdr.Mode != 0o644 || hdr.Typeflag != tar.TypeReg ||
		hdr.Format != tar.FormatUSTAR || hdr.ModTime.Unix() != TarEpoch || hdr.Uid != 0 || hdr.Gid != 0 {
		t.Fatalf("unexpected tar header: %+v (mtime=%d)", hdr, hdr.ModTime.Unix())
	}
	body, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != md {
		t.Fatalf("extracted = %q, want %q", string(body), md)
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected single entry, got %v", err)
	}
}

func TestPublishHeadersAndStatuses(t *testing.T) {
	var (
		mu       sync.Mutex
		gotPath  string
		gotCType string
		gotAuth  string
		gotMeta  map[string]string
		gotBody  []byte
		status   = http.StatusCreated
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.EscapedPath()
		gotCType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		gotMeta = map[string]string{
			"commit":  r.Header.Get("X-Artifacts-Meta-git.commit.hash"),
			"repo":    r.Header.Get("X-Artifacts-Meta-git.repository.name"),
			"project": r.Header.Get("X-Artifacts-Meta-qits.project.slug"),
			"reqId":   r.Header.Get("X-Artifacts-Meta-release.request.id"),
			"reqQid":  r.Header.Get("X-Artifacts-Meta-release.request.qualified-id"),
		}
		gotBody = b
		st := status
		mu.Unlock()
		w.WriteHeader(st)
	}))
	defer srv.Close()

	// New uses httpx.Transport with service token "tok"; Publish must send the
	// explicit ci-run bearer instead of the service token.
	c := New(srv.URL, tokens{})
	c.Sleep = noSleep
	meta := PublishMeta{
		CommitHash:                "0123456789abcdef0123456789abcdef01234567",
		RepositoryName:            "qits-landing-kotlinapp",
		ProjectSlug:               "qits",
		ReleaseRequestID:          "req-1",
		ReleaseRequestQualifiedID: "klapp-rr-1",
	}
	const md = "# qits-landing-kotlinapp 2026.1231.1\n\n_Initial release._\n\nassociated tickets:\n"

	for _, code := range []int{http.StatusCreated, http.StatusOK, http.StatusConflict} {
		mu.Lock()
		status = code
		mu.Unlock()
		if err := c.Publish(context.Background(), "qits-landing-kotlinapp", "2026.1231.1", md, "qits_tok_cirun", meta); err != nil {
			t.Fatalf("status %d: unexpected error %v", code, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/artifacts/docs/docs/@changelog/qits-landing-kotlinapp/-/2026.1231.1" {
		t.Errorf("path = %q", gotPath)
	}
	if gotCType != "application/gzip" {
		t.Errorf("Content-Type = %q", gotCType)
	}
	if gotAuth != "Bearer qits_tok_cirun" {
		t.Errorf("Authorization = %q, want ci-run bearer", gotAuth)
	}
	if gotMeta["commit"] != meta.CommitHash || gotMeta["repo"] != meta.RepositoryName ||
		gotMeta["project"] != meta.ProjectSlug || gotMeta["reqId"] != meta.ReleaseRequestID ||
		gotMeta["reqQid"] != meta.ReleaseRequestQualifiedID {
		t.Errorf("metadata headers = %+v", gotMeta)
	}
	wantTar, _ := Pack(md)
	if !bytes.Equal(gotBody, wantTar) {
		t.Errorf("uploaded body did not match deterministic Pack output")
	}

	// Empty ProjectSlug omits X-Artifacts-Meta-qits.project.slug.
	mu.Unlock()
	metaNoSlug := meta
	metaNoSlug.ProjectSlug = ""
	if err := c.Publish(context.Background(), "qits-landing-kotlinapp", "2026.1231.1", md, "qits_tok_cirun", metaNoSlug); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if gotMeta["project"] != "" {
		t.Errorf("expected empty project slug header, got %q", gotMeta["project"])
	}
}

func TestPublishRetriesTransientAndRejectsPermanent4xx(t *testing.T) {
	var mu sync.Mutex
	script := map[string][]int{
		"flaky":     {503, 502, 201},
		"always5x":  {503, 503, 503},
		"forbidden": {403},
		"badreq":    {400},
	}
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /artifacts/docs/docs/@changelog/<repo>/-/<version>
		rest := r.URL.Path[len(DocsPath+"/@changelog/"):]
		repo := rest[:bytes.IndexByte([]byte(rest), '/')]
		mu.Lock()
		n := calls[repo]
		calls[repo]++
		code := 201
		if n < len(script[repo]) {
			code = script[repo][n]
		}
		mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte("status response"))
	}))
	defer srv.Close()

	// Flaky succeeds on 3rd attempt after Backoff waits.
	c, waits := retrier(srv, time.Second)
	if err := c.Publish(context.Background(), "flaky", "1", "md", "tok", PublishMeta{}); err != nil {
		t.Fatalf("flaky: %v", err)
	}
	if !slices.Equal(*waits, Backoff) || calls["flaky"] != 3 {
		t.Fatalf("flaky: waits=%v calls=%d", *waits, calls["flaky"])
	}

	// Exhausted 5xx returns ErrTransient.
	c, waits = retrier(srv, time.Second)
	err := c.Publish(context.Background(), "always5x", "1", "md", "tok", PublishMeta{})
	if err == nil || !IsTransient(err) || errors.Is(err, ErrRejected) {
		t.Fatalf("always5x: err=%v IsTransient=%v", err, IsTransient(err))
	}
	if !slices.Equal(*waits, Backoff) || calls["always5x"] != 3 {
		t.Fatalf("always5x: waits=%v calls=%d", *waits, calls["always5x"])
	}

	// Permanent non-409 4xx returns ErrRejected without retrying.
	for _, repo := range []string{"forbidden", "badreq"} {
		c, waits = retrier(srv, time.Second)
		err := c.Publish(context.Background(), repo, "1", "md", "tok", PublishMeta{})
		if !errors.Is(err, ErrRejected) || IsTransient(err) {
			t.Fatalf("%s: err=%v IsTransient=%v", repo, err, IsTransient(err))
		}
		if len(*waits) != 0 || calls[repo] != 1 {
			t.Fatalf("%s: waits=%v calls=%d", repo, *waits, calls[repo])
		}
	}

	// Unreachable host retries and returns transient error.
	closed := New("http://127.0.0.1:1", tokens{})
	var closedWaits []time.Duration
	closed.Sleep = func(_ context.Context, d time.Duration) error { closedWaits = append(closedWaits, d); return nil }
	err = closed.Publish(context.Background(), "down", "1", "md", "tok", PublishMeta{})
	if err == nil || !IsTransient(err) || !slices.Equal(closedWaits, Backoff) {
		t.Fatalf("down: err=%v IsTransient=%v waits=%v", err, IsTransient(err), closedWaits)
	}
}
