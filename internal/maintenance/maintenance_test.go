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

// MemoryLimits reads one repository's decisions, by name in the query, and
// fails on an answer that is no decision list.
func TestMemoryLimits(t *testing.T) {
	status, body := http.StatusOK, `{"decisions":[{"repository":"qits-x","file":".config/qits/deployments.yml","application":"qits-x",`+
		`"current":"256m","proposed":"384m","step":"384m","reason":"RAISE_OOM","heldBecause":null,"effectivePeakBytes":268435456,`+
		`"oomKills":2,"window":{"from":"2026-12-11","until":"2026-12-20"},"version":"2026.1220.1"}],"unclaimed":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/maintenance/api/memory-limits" || r.URL.Query().Get("repository") != "qits-x" {
			t.Errorf("unexpected %s", r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &maintenance.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	got, err := c.MemoryLimits(context.Background(), "qits-x")
	if err != nil || len(got) != 1 || *got[0].Proposed != "384m" || got[0].HeldBecause != nil || got[0].OOMKills != 2 ||
		*got[0].EffectivePeakBytes != 268435456 || got[0].Window.Until != "2026-12-20" {
		t.Fatalf("%+v %v", got, err)
	}
	body = `{}`
	if _, err := c.MemoryLimits(context.Background(), "qits-x"); err == nil {
		t.Fatal("no decisions read as none")
	}
	status = http.StatusServiceUnavailable
	if _, err := c.MemoryLimits(context.Background(), "qits-x"); err == nil {
		t.Fatal("a 503 read as an answer")
	}
}

// OnlyPactStates is true when every pin of the upstream's packages is a
// golden-masters one. Its two reads are cached.
func TestOnlyPactStates(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/maintenance/api/artifacts":
			_, _ = w.Write([]byte(`[{"ecosystem":"npm","name":"@qits/release-golden-masters","repository":"rel"},` +
				`{"ecosystem":"go","name":"x/rel-golden-masters","repository":"rel"},{"ecosystem":"docker","name":"qits/rel","repository":"rel"},` +
				`{"ecosystem":"go","name":"x/lib","repository":"lib"}]`))
		case "/maintenance/api/repositories/app":
			_, _ = w.Write([]byte(`{"pins":[{"ecosystem":"npm","name":"@qits/release-golden-masters"},{"ecosystem":"go","name":"x/lib"},{"ecosystem":"npm","name":"zod"}]}`))
		case "/maintenance/api/repositories/images":
			_, _ = w.Write([]byte(`{"pins":[{"ecosystem":"go","name":"x/rel-golden-masters"},{"ecosystem":"docker","name":"qits/rel"}]}`))
		case "/maintenance/api/repositories/odd":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &maintenance.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	for _, w := range []struct {
		consumer, upstream string
		only, fails        bool
	}{
		{"app", "rel", true, false},
		{"app", "lib", false, false},
		{"app", "other", false, false},
		{"images", "rel", false, false},
		{"odd", "rel", false, true},
		{"gone", "rel", false, true},
	} {
		only, err := c.OnlyPactStates(context.Background(), w.consumer, w.upstream)
		if only != w.only || (err != nil) != w.fails {
			t.Errorf("%s uses of %s: only=%v err=%v", w.consumer, w.upstream, only, err)
		}
	}
	if calls != 5 {
		t.Errorf("%d calls, want 5: the artifacts once and each repository once", calls)
	}
}
