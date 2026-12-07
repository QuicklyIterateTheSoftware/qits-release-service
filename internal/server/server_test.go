package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func get(t *testing.T, url, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// Without the request service every route answers 501 behind the guard;
// health and the OpenAPI document are open.
func TestServer(t *testing.T) {
	idp := testkit.NewIdp(t)
	d := &app.Deps{Auth: idp.Validator(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var probes health.Registry
	ready := errors.New("database down")
	probes.AddReadiness("database", func(context.Context) error { return ready })
	srv := httptest.NewServer(server.New(d, &probes, api.Tables...))
	t.Cleanup(srv.Close)
	base := srv.URL + "/release"

	status, body := get(t, base+"/q/health/started", "")
	var h health.Response
	if status != 200 || json.Unmarshal([]byte(body), &h) != nil || h.Status != health.Up {
		t.Errorf("started: %d %s", status, body)
	}
	if status, body := get(t, base+"/q/health/ready", ""); status != http.StatusServiceUnavailable || !strings.Contains(body, "database") {
		t.Errorf("ready with the database down: %d %s", status, body)
	}
	ready = nil
	if status, _ := get(t, base+"/q/health/ready", ""); status != 200 {
		t.Errorf("ready: %d", status)
	}
	if status, body := get(t, base+"/q/openapi", ""); status != 200 || !strings.Contains(body, "/release/api") {
		t.Errorf("openapi: %d %.80s", status, body)
	}

	list := base + "/api/repositories/r1/release-requests"
	if status, _ := get(t, list, ""); status != http.StatusUnauthorized {
		t.Errorf("no bearer: %d", status)
	}
	if status, _ := get(t, list, idp.Mint(t, "qits:nobody")); status != http.StatusForbidden {
		t.Errorf("wrong role: %d", status)
	}
	status, body = get(t, list, idp.Mint(t, "qits:admin"))
	if status != http.StatusNotImplemented || !strings.Contains(body, `"code":"NOT_IMPLEMENTED"`) {
		t.Errorf("without the request service: %d %s", status, body)
	}
	if status, _ := get(t, srv.URL+"/release/nothing", ""); status != http.StatusNotFound {
		t.Errorf("an unknown path: %d", status)
	}
}

// recorder is a Mux that keeps the patterns registered on it.
type recorder struct{ patterns []string }

func (r *recorder) Handle(p string, _ http.Handler) { r.patterns = append(r.patterns, p) }
func (r *recorder) HandleFunc(p string, _ func(http.ResponseWriter, *http.Request)) {
	r.patterns = append(r.patterns, p)
}

// Register puts every route of every table, and the /release/q tree, on the
// mux it is given: what the OpenAPI check reads.
func TestRegister(t *testing.T) {
	idp := testkit.NewIdp(t)
	var rec recorder
	server.Register(&rec, &app.Deps{Auth: idp.Validator()}, &health.Registry{}, api.Tables...)
	want := 1
	for _, tbl := range api.Tables {
		want += len(tbl.Routes)
	}
	if len(rec.patterns) != want || rec.patterns[0] != "/release/q/" {
		t.Errorf("%d patterns, want %d: %v", len(rec.patterns), want, rec.patterns[:3])
	}
}

func TestMain(m *testing.M) { testkit.Main(m) }

// With the request service the served routes answer; the rest stay 501.
func TestServerServes(t *testing.T) {
	env := testkit.Start(t)
	admin := env.Idp.Mint(t, "qits:admin")
	status, body := get(t, env.URL+"/release/api/projects/p1/release-requests", admin)
	if status != http.StatusOK || strings.Contains(body, "NOT_IMPLEMENTED") {
		t.Errorf("a served route: %d %s", status, body)
	}
	if status, body := get(t, env.URL+"/release/api/repositories/r1/release-requests/x/approval-eligibility", admin); status != http.StatusNotImplemented {
		t.Errorf("a route of a later feature: %d %s", status, body)
	}
}
