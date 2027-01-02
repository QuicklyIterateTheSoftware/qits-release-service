package api_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// known are every role the Java controllers name; other is one they never
// admit.
var (
	known = []string{api.Admin, api.AdminAgent, api.DeskAdmin, api.Desk, api.Agent, api.System, api.CIRun}
	other = "qits:runner"
)

// recorder is a Mux that keeps the patterns registered on it.
type recorder struct{ patterns []string }

func (r *recorder) Handle(p string, _ http.Handler) { r.patterns = append(r.patterns, p) }
func (r *recorder) HandleFunc(p string, _ func(http.ResponseWriter, *http.Request)) {
	r.patterns = append(r.patterns, p)
}

// Every operation of docs/openapi.yml is a route, once, with roles the Java
// controllers know and a path under /release/api; and no route is another.
func TestRoutesAreTheOperations(t *testing.T) {
	var rec recorder
	api.Register(&rec, testkit.NewIdp(t).Validator(), api.API{Log: slog.Default()})
	var routes []string
	for _, r := range api.Routes {
		routes = append(routes, r.Pattern())
		if r.Method == "" || len(r.Roles) == 0 {
			t.Errorf("%s: a method and roles are required", r.Pattern())
		}
		for _, role := range r.Roles {
			if !slices.Contains(known, role) {
				t.Errorf("%s: unknown role %q", r.Pattern(), role)
			}
		}
		if !strings.HasPrefix(r.Path, api.Prefix+"/") {
			t.Errorf("%s: outside %s", r.Pattern(), api.Prefix)
		}
	}
	// The two operations without roles: their callers have a step's nonce only.
	routes = append(routes, apigen.OpPutStepReport.Pattern, apigen.OpGetReleaseCommitFiles.Pattern)
	slices.Sort(routes)
	slices.Sort(rec.patterns)
	if !slices.Equal(routes, rec.patterns) {
		t.Errorf("the routes %v\nare not the operations %v", routes, rec.patterns)
	}
}

// path fills a route's parameters.
func path(r api.Route) string {
	return regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(r.Path, "1")
}

// implemented answers in place of each operation, so the role checks are tested
// apart from what the operations do.
const implemented = http.StatusTeapot

func serve(t *testing.T) (*testkit.Idp, *httptest.Server) {
	t.Helper()
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	gate := api.Roles(idp.Validator(), func(apicall.Operation, http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(implemented) })
	})
	for _, r := range api.Routes {
		mux.Handle(r.Pattern(), gate(r.Operation, nil))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return idp, srv
}

// Every route checks the caller as its Java controller does: no bearer 401,
// a role it does not name 403, each role it names and qits:system reach the
// operation.
func TestEveryRouteChecksItsRoles(t *testing.T) {
	idp, srv := serve(t)
	bearers := map[string]string{other: idp.Mint(t, other)}
	for _, role := range known {
		bearers[role] = idp.Mint(t, role)
	}
	do := func(t *testing.T, r api.Route, bearer string) int {
		t.Helper()
		req, _ := http.NewRequest(r.Method, srv.URL+path(r), nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for _, r := range api.Routes {
		t.Run(r.Pattern(), func(t *testing.T) {
			if code := do(t, r, ""); code != http.StatusUnauthorized {
				t.Errorf("no bearer: %d", code)
			}
			if code := do(t, r, "not-a-jwt"); code != http.StatusUnauthorized {
				t.Errorf("a bad bearer: %d", code)
			}
			for _, role := range append([]string{other}, known...) {
				want := http.StatusForbidden
				if role == api.System || slices.Contains(r.Roles, role) {
					want = implemented
				}
				if code := do(t, r, bearers[role]); code != want {
					t.Errorf("%s: %d, want %d", role, code, want)
				}
			}
		})
	}
}

// Some routes name fewer roles than the class: approve leaves out the desk,
// the gate overrides leave out agents.
func TestNarrowRoutes(t *testing.T) {
	idp, srv := serve(t)
	for _, c := range []struct {
		method, path, role string
		want               int
	}{
		{"POST", "/release/api/repositories/r/release-requests/1/approve", api.Desk, http.StatusForbidden},
		{"POST", "/release/api/repositories/r/release-requests/1/approve", api.Agent, implemented},
		{"POST", "/release/api/repositories/r/release-requests/1/upstream-overrides", api.Agent, http.StatusForbidden},
		{"POST", "/release/api/repositories/r/release-requests/1/upstream-overrides", api.Desk, implemented},
		{"PUT", "/release/api/repositories/r/release-requests/1/deploy-hold", api.Desk, implemented},
		{"GET", "/release/api/branch-deliveries", api.Agent, implemented},
		{"GET", "/release/api/branch-deliveries/family", api.Agent, implemented},
		{"GET", "/release/api/branch-deliveries/family", api.CIRun, http.StatusForbidden},
		{"GET", "/release/api/repositories/r/release-requests", api.CIRun, implemented},
		{"GET", "/release/api/repositories/r/release-requests/1/commits", api.CIRun, implemented},
		{"POST", "/release/api/repositories/r/release-requests", api.Desk, http.StatusForbidden},
		{"GET", "/release/api/repositories/r/release-requests/1", api.CIRun, http.StatusForbidden},
		// The parity view's actions (qits-3721): a ticket is every person's
		// and agent's, an ignore a person's or an admin agent's (qits-5558).
		{"POST", "/release/api/projects/p/parity/tickets", api.Desk, implemented},
		{"POST", "/release/api/projects/p/parity/tickets", api.Agent, implemented},
		{"POST", "/release/api/projects/p/parity/ignores", api.Admin, implemented},
		{"POST", "/release/api/projects/p/parity/ignores", api.Agent, http.StatusForbidden},
		{"POST", "/release/api/projects/p/parity/ignores", api.AdminAgent, implemented},
		{"POST", "/release/api/projects/p/parity/ignores", api.Desk, http.StatusForbidden},
		{"POST", "/release/api/projects/p/parity/ignores", api.DeskAdmin, http.StatusForbidden},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		req.Header.Set("Authorization", "Bearer "+idp.Mint(t, c.role))
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s %s as %s: %d, want %d", c.method, c.path, c.role, res.StatusCode, c.want)
		}
	}
}

// A route refuses the methods it does not have, as JAX-RS does.
func TestOtherMethodsAreRefused(t *testing.T) {
	_, srv := serve(t)
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/release/api/branch-deliveries", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /branch-deliveries: %d", res.StatusCode)
	}
}
