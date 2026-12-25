package ingress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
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
