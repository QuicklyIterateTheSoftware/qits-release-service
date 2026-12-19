package maintenance_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/maintenance"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

func TestDownstreamCachesAndHandlesErrors(t *testing.T) {
	calls := 0
	status := http.StatusOK
	body := `{"downstream":[{"repository":"qits-ci-service"},{"repository":"qits-landing-app"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/maintenance/api/repositories/r1/downstream" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	c := &maintenance.Client{
		BaseURL: srv.URL,
		HTTP:    srv.Client(),
		TTL:     5 * time.Minute,
		Now:     func() time.Time { return now },
	}
	got, err := c.Of(context.Background(), "r1")
	if err != nil || !slices.Equal(got, []string{"qits-ci-service", "qits-landing-app"}) {
		t.Fatalf("got=%v err=%v", got, err)
	}
	got2, err := c.Of(context.Background(), "r1")
	if err != nil || !slices.Equal(got2, got) || calls != 1 {
		t.Fatalf("expected cache hit: calls=%d got=%v err=%v", calls, got2, err)
	}

	now = now.Add(6 * time.Minute)
	status = http.StatusServiceUnavailable
	if _, err := c.Of(context.Background(), "r1"); !errors.Is(err, requests.ErrClosureUnknown) || calls != 2 {
		t.Fatalf("expected ErrClosureUnknown after expiry: calls=%d err=%v", calls, err)
	}
}

// Direct keeps depth 1 only, and an entry with no depth (an older
// maintenance answer) counts as depth 1; Of keeps every entry. Both read
// one cached answer.
func TestDirectReadsTheDepth(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"downstream":[` +
			`{"repository":"qits-ci-service","depth":1,"via":[]},` +
			`{"repository":"qits-old-answer"},` +
			`{"repository":"qits-landing-app","depth":2,"via":["qits-ci-service"]},` +
			`{"repository":"qits-system-goservice","depth":6,"via":["a","b","c","d","e"]}]}`))
	}))
	defer srv.Close()
	c := &maintenance.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	direct, err := c.Direct(context.Background(), "r1")
	if err != nil || !slices.Equal(direct, []string{"qits-ci-service", "qits-old-answer"}) {
		t.Fatalf("direct=%v err=%v", direct, err)
	}
	all, err := c.Of(context.Background(), "r1")
	if err != nil || !slices.Equal(all, []string{"qits-ci-service", "qits-old-answer", "qits-landing-app", "qits-system-goservice"}) || calls != 1 {
		t.Fatalf("all=%v err=%v calls=%d", all, err, calls)
	}
}

// Direct fails as Of does: an unreadable closure is unknown.
func TestDirectUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"downstream":[{"depth":1}]}`))
	}))
	defer srv.Close()
	c := &maintenance.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.Direct(context.Background(), "r1"); !errors.Is(err, requests.ErrClosureUnknown) {
		t.Fatalf("err=%v", err)
	}
	if _, err := (&maintenance.Client{}).Direct(context.Background(), "r1"); !errors.Is(err, requests.ErrClosureUnknown) {
		t.Fatalf("err=%v", err)
	}
}
