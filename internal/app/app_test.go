package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// JSON sets the type and status before the body, and writes the problem
// body in the Java services' shape.
func TestJSON(t *testing.T) {
	w := httptest.NewRecorder()
	JSON(w, http.StatusConflict, Problem{Message: "no short slug", Code: "NO_SHORT_SLUG"})
	if w.Code != http.StatusConflict || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if got := w.Body.String(); got != `{"message":"no short slug","code":"NO_SHORT_SLUG"}`+"\n" {
		t.Errorf("body %s", got)
	}
	w = httptest.NewRecorder()
	JSON(w, http.StatusBadRequest, Problem{Message: "bad"})
	if got := w.Body.String(); got != `{"message":"bad"}`+"\n" {
		t.Errorf("a problem without a code: %s", got)
	}
	// A value JSON cannot write still answers the status.
	w = httptest.NewRecorder()
	JSON(w, http.StatusOK, func() {})
	if w.Code != http.StatusOK {
		t.Errorf("%d", w.Code)
	}
}
