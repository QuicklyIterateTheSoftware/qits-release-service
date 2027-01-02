package ingress

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// Without a gate and CORS the handler is the service's own.
func TestWrapWithNothingIsTheHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("OPTIONS", "/release/api/branch-deliveries", nil)
	r.Header.Set("Origin", "https://projects.qits.example.test")
	r.Header.Set("Access-Control-Request-Method", "GET")
	Wrap(http.NotFoundHandler(), Options{}).ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

// The gate lets health through on an exact path; everything else, the API
// document included, needs a credential.
func TestOnlyHealthAndTheStepReportPassTheGateAnonymously(t *testing.T) {
	served := 0
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }),
		Options{Gate: &auth.Normalizer{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1/idp"}}})
	for path, passes := range map[string]bool{
		"/release/q/health":                            true,
		"/release/q/health/live":                       true,
		"/release/q/health/ready":                      true,
		"/release/q/health/started":                    true,
		"/release/api/step-report":                     true,
		"/release/api/step-report/":                    false,
		"/release/api/step-report/x":                   false,
		"/release/api/./step-report":                   false,
		"/release/api//step-report":                    false,
		"/release/api/release-commit-files":            true,
		"/release/api/release-commit-files/":           false,
		"/release/api/release-commit-files/x":          false,
		"/release/api/./release-commit-files":          false,
		"/release/api//release-commit-files":           false,
		"/release/q/health/live/x":                     false,
		"/release/q/health/../openapi":                 false,
		"/release/q/openapi":                           false,
		"/release/api/branch-deliveries":               false,
		"/release/api/repositories/r/release-requests": false,
	} {
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if (served == 1) != passes || (!passes && rec.Code != http.StatusUnauthorized) {
			t.Errorf("%s: served %d, code %d", path, served, rec.Code)
		}
	}
}

func TestOriginPoliciesForCORS(t *testing.T) {
	const domain = "example.test"
	const listPath = "/release/api/release-requests?agent=refiner"

	idp := testkit.NewIdp(t)
	token := idp.Mint(t, "qits:admin")

	var served int
	var gotAuth string
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}), Options{
		Gate:   &auth.Normalizer{Validator: idp.Validator()},
		CORS:   true,
		Domain: domain,
	})

	t.Run("private sibling project subdomains get bearer-only CORS without credentials", func(t *testing.T) {
		for _, origin := range []string{
			"https://shop." + domain,
			"https://app.shop." + domain,
		} {
			// Preflight OPTIONS answered 204 before the gate, without credentials.
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodOptions, listPath, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code != http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight: code=%d served=%d", origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s preflight ACAO=%q, want %q", origin, got, origin)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s preflight ACAC=%q, want empty", origin, got)
			}
			if !strings.Contains(pre.Header().Get("Vary"), "Origin") {
				t.Errorf("%s preflight Vary=%q, want Origin", origin, pre.Header().Get("Vary"))
			}

			// Bearer GET echoes ACAO without ACAC and passes the gate.
			served, gotAuth = 0, ""
			rec := httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, listPath, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
				t.Errorf("%s bearer GET: code=%d served=%d auth=%q", origin, rec.Code, served, gotAuth)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s bearer GET ACAO=%q, want %q", origin, got, origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s bearer GET ACAC=%q, want empty", origin, got)
			}
			if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
				t.Errorf("%s bearer GET Vary=%q, want Origin", origin, rec.Header().Get("Vary"))
			}

			// Without a bearer token, the gate rejects the GET (401) and never emits ACAC.
			served = 0
			rec = httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, listPath, nil)
			req.Header.Set("Origin", origin)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || served != 0 {
				t.Errorf("%s unauth GET: code=%d served=%d", origin, rec.Code, served)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s unauth GET ACAC=%q, want empty", origin, got)
			}
		}
	})

	t.Run("platform and loopback origins keep existing behavior", func(t *testing.T) {
		for _, tc := range []struct {
			origin string
			creds  string
		}{
			{"https://qits." + domain, "true"},
			{"https://release.qits." + domain, "true"},
			{"https://projects.qits." + domain, "true"},
			{"http://localhost:4200", ""},
			{"http://127.0.0.1:4200", ""},
		} {
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodOptions, listPath, nil)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code != http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight: code=%d served=%d", tc.origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("%s preflight ACAO=%q, want %q", tc.origin, got, tc.origin)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != tc.creds {
				t.Errorf("%s preflight ACAC=%q, want %q", tc.origin, got, tc.creds)
			}

			served, gotAuth = 0, ""
			rec := httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, listPath, nil)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
				t.Errorf("%s bearer GET: code=%d served=%d auth=%q", tc.origin, rec.Code, served, gotAuth)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("%s bearer GET ACAO=%q, want %q", tc.origin, got, tc.origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != tc.creds {
				t.Errorf("%s bearer GET ACAC=%q, want %q", tc.origin, got, tc.creds)
			}
		}
	})

	t.Run("blocked origins get no CORS headers", func(t *testing.T) {
		blocked := []string{
			"https://public." + domain,
			"https://x.public." + domain,
			"https://app.public." + domain,
			"https://public.qits." + domain,
			"https://nodes." + domain,
			"https://x.nodes." + domain,
			"https://node." + domain,
			"https://a.b.qits." + domain,
			"https://a.b.c." + domain,
			"https://" + domain,
			"null",
			"https://shop." + domain + ":8443",
			"https://app.shop." + domain + ":8443",
			"http://shop." + domain,
			"http://app.shop." + domain,
			"https://evil.example",
		}
		for _, origin := range blocked {
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodOptions, listPath, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code == http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight unexpectedly admitted: code=%d served=%d", origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s preflight ACAO=%q, want empty", origin, got)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s preflight ACAC=%q, want empty", origin, got)
			}

			served = 0
			rec := httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, listPath, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 {
				t.Errorf("%s bearer GET: code=%d served=%d", origin, rec.Code, served)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s bearer GET ACAO=%q, want empty", origin, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s bearer GET ACAC=%q, want empty", origin, got)
			}
		}
	})
}
