package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The number of routes per Java controller. A route added or lost in a
// table fails here first.
var wantCounts = map[string]int{
	"ReleaseRequestController":         38, // 23 of Java, 2 of qits-3376, 1 of qits-3377, 1 of qits-3378 (maintenance's automations read), 1 of qits-3601, 5 of qits-3639 (review threads), 1 of qits-3929 (builds), 2 of qits-3953 (a step's cancel and rerun), 1 of qits-3964 (relocate), 1 of qits-3721 (reports)
	"ProjectReleaseRequestsController": 9,  // 2 of Java, 2 of qits-3953 (the project's steps), 1 of qits-4011 (last releases), 3 of qits-3721 (parity and its two actions), 1 of qits-4741 (flaky tests)
	"BranchDeliveriesController":       1,
	"Preparers":                        1, // qits-4253
	"SigningKeys":                      4, // qits-4180: get, generate, import, export
}

// known are every role the Java controllers name; other is one they never
// admit.
var (
	known = []string{api.Admin, api.AdminAgent, api.DeskAdmin, api.Desk, api.Agent, api.System, api.CIRun}
	other = "qits:runner"
)

// Every Java route is here, and the new reads: the standing checkout's
// (qits-3376) and review threads' (qits-3639).
func TestTablesHoldEveryJavaRoute(t *testing.T) {
	total := 0
	for _, table := range api.Tables {
		want, ok := wantCounts[table.Name]
		if !ok {
			t.Errorf("table %q is not expected", table.Name)
		}
		if len(table.Routes) != want {
			t.Errorf("%s: %d routes, want %d", table.Name, len(table.Routes), want)
		}
		total += len(table.Routes)
	}
	if len(api.Tables) != len(wantCounts) || total != 53 {
		t.Errorf("%d tables and %d routes, want %d and 53", len(api.Tables), total, len(wantCounts))
	}
}

var task = regexp.MustCompile(`^qits-(33(7[5-9]|8[0-2])|3601|3639|3721|3929|3953|3964|4180|4253|4741)$`)

// Every route has a feature of the epic, roles the Java controllers know, a
// pattern no other route has, and a path under /release/api.
func TestRoutesAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			if !task.MatchString(r.Task) {
				t.Errorf("%s: task %q", r.Pattern(), r.Task)
			}
			if r.Method == "" || len(r.Roles) == 0 {
				t.Errorf("%s: a method and roles are required", r.Pattern())
			}
			for _, role := range r.Roles {
				if !slices.Contains(known, role) {
					t.Errorf("%s: unknown role %q", r.Pattern(), role)
				}
			}
			if seen[r.Pattern()] {
				t.Errorf("%s twice", r.Pattern())
			}
			seen[r.Pattern()] = true
			if !strings.HasPrefix(r.Path, api.Prefix+"/") {
				t.Errorf("%s: outside %s", r.Pattern(), api.Prefix)
			}
		}
	}
}

// path fills a route's parameters.
func path(r api.Route) string {
	return regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(r.Path, "1")
}

// implemented answers in place of each implemented route, so the role
// checks are tested apart from what the routes do.
const implemented = http.StatusTeapot

// stubs are the implemented routes, each answering implemented.
func stubs() map[string]http.Handler {
	out := map[string]http.Handler{}
	for pattern := range allHandlers() {
		out[pattern] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(implemented) })
	}
	return out
}

// Every route in api.Tables is implemented.
func TestHandlersAreTheTasksRoutes(t *testing.T) {
	handlers := allHandlers()
	n := 0
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			_, ok := handlers[r.Pattern()]
			if !ok {
				t.Errorf("%s: not implemented", r.Pattern())
			}
			if ok {
				n++
			}
		}
	}
	if n != len(handlers) {
		t.Errorf("%d handlers match no route", len(handlers)-n)
	}
}

// allHandlers are the request routes' and the signing key's (qits-4180).
func allHandlers() map[string]http.Handler {
	out := api.Handlers(nil, nil, slog.Default())
	maps.Copy(out, api.SigningKeyHandlers(nil, slog.Default()))
	return out
}

func serve(t *testing.T) (*testkit.Idp, *httptest.Server) {
	t.Helper()
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	api.Register(mux, idp.Validator(), stubs(), api.Tables...)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return idp, srv
}

// Every route checks the caller as its Java controller does: no bearer 401,
// a role it does not name 403, each role it names and qits:system reach the
// route: an implemented one's handler, or 501 with a body naming its task.
func TestEveryRouteChecksItsRoles(t *testing.T) {
	idp, srv := serve(t)
	bearers := map[string]string{other: idp.Mint(t, other)}
	for _, role := range known {
		bearers[role] = idp.Mint(t, role)
	}
	do := func(t *testing.T, r api.Route, bearer string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(r.Method, srv.URL+path(r), nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body
	}
	handlers := stubs()
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			_, done := handlers[r.Pattern()]
			t.Run(r.Pattern(), func(t *testing.T) {
				if code, _ := do(t, r, ""); code != http.StatusUnauthorized {
					t.Errorf("no bearer: %d", code)
				}
				if code, _ := do(t, r, "not-a-jwt"); code != http.StatusUnauthorized {
					t.Errorf("a bad bearer: %d", code)
				}
				for _, role := range append([]string{other}, known...) {
					code, body := do(t, r, bearers[role])
					if role != api.System && !slices.Contains(r.Roles, role) {
						if code != http.StatusForbidden {
							t.Errorf("%s: %d, want 403", role, code)
						}
						continue
					}
					if done {
						if code != implemented {
							t.Errorf("%s: %d, want the handler", role, code)
						}
						continue
					}
					var p app.Problem
					if code != http.StatusNotImplemented || json.Unmarshal(body, &p) != nil ||
						p.Code != "NOT_IMPLEMENTED" || !strings.Contains(p.Message, r.Task) {
						t.Errorf("%s: %d %s", role, code, body)
					}
				}
			})
		}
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
		{"GET", "/release/api/repositories/r/release-requests", api.CIRun, implemented},
		{"GET", "/release/api/repositories/r/release-requests/1/commits", api.CIRun, implemented},
		{"POST", "/release/api/repositories/r/release-requests", api.Desk, http.StatusForbidden},
		{"GET", "/release/api/repositories/r/release-requests/1", api.CIRun, http.StatusForbidden},
		// The parity view's actions (qits-3721): a ticket is every person's
		// and agent's, an ignore a person's alone.
		{"POST", "/release/api/projects/p/parity/tickets", api.Desk, implemented},
		{"POST", "/release/api/projects/p/parity/tickets", api.Agent, implemented},
		{"POST", "/release/api/projects/p/parity/ignores", api.Admin, implemented},
		{"POST", "/release/api/projects/p/parity/ignores", api.Agent, http.StatusForbidden},
		{"POST", "/release/api/projects/p/parity/ignores", api.AdminAgent, http.StatusForbidden},
		{"POST", "/release/api/projects/p/parity/ignores", api.Desk, http.StatusForbidden},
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
