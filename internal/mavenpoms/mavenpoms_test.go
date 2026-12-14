package mavenpoms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestPom: the hosted repository first, then the mirror; a 404 in both is
// nil, nil; a 5xx is retried; a pom read once is not read again.
func TestPom(t *testing.T) {
	var hits []string
	fail := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		switch r.URL.Path {
		case "/central/io/quarkus/platform/quarkus-bom/3.40.1/quarkus-bom-3.40.1.pom":
			if fail > 0 {
				fail--
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte("<project/>"))
		case "/hosted/eu/wohlben/qits/parent/1/parent-1.pom":
			_, _ = w.Write([]byte("<project>hosted</project>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{Repositories: []string{srv.URL + "/hosted", srv.URL + "/central"}, HTTP: srv.Client(),
		Sleep: func(context.Context, time.Duration) error { return nil }}
	ctx := context.Background()

	b, err := c.Pom(ctx, "io.quarkus.platform", "quarkus-bom", "3.40.1")
	if err != nil || string(b) != "<project/>" {
		t.Fatalf("Pom = %q, %v", b, err)
	}
	want := []string{
		"/hosted/io/quarkus/platform/quarkus-bom/3.40.1/quarkus-bom-3.40.1.pom",
		"/central/io/quarkus/platform/quarkus-bom/3.40.1/quarkus-bom-3.40.1.pom",
		"/central/io/quarkus/platform/quarkus-bom/3.40.1/quarkus-bom-3.40.1.pom",
	}
	if strings.Join(hits, " ") != strings.Join(want, " ") {
		t.Fatalf("reads %v, want %v", hits, want)
	}
	hits = nil
	if b, err := c.Pom(ctx, "io.quarkus.platform", "quarkus-bom", "3.40.1"); err != nil || string(b) != "<project/>" || len(hits) != 0 {
		t.Fatalf("a cached pom is read again: %v %v", hits, err)
	}
	if b, err := c.Pom(ctx, "eu.wohlben.qits", "parent", "1"); err != nil || string(b) != "<project>hosted</project>" {
		t.Fatalf("hosted: %q %v", b, err)
	}
	if b, err := c.Pom(ctx, "org.example", "absent", "1"); err != nil || b != nil {
		t.Fatalf("absent: %q %v", b, err)
	}
	if _, err := c.Pom(ctx, "org.example", "../../etc", "1"); err == nil {
		t.Fatalf("a coordinate that walks out of the layout is read")
	}
}

// TestPomRefused: an answer that is neither a pom nor a 404 is an error.
func TestPomRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := &Client{Repositories: []string{srv.URL}, HTTP: srv.Client()}
	if _, err := c.Pom(context.Background(), "a", "b", "1"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}
