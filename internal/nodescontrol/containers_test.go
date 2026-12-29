package nodescontrol_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// A refusal with a code is told from everything else, after which nobody knows
// whether the call was carried out. The shapes are held by the pact.
func TestRefusals(t *testing.T) {
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := nodescontrol.New(srv.URL, token("abc"))
	status, body = http.StatusConflict, `{"code":"no-space","message":"full"}`
	if _, err := c.Put(t.Context(), "x", nodescontrol.Request{}); !nodescontrol.Is(err, nodescontrol.CodeNoSpace) || !nodescontrol.Refused(err) {
		t.Errorf("no space: %v", err)
	}
	status, body = http.StatusNotFound, `{"code":"unknown-container","message":"none"}`
	if _, found, err := c.Container(t.Context(), "x"); found || err != nil {
		t.Errorf("unknown: %v %v", found, err)
	}
	if found, err := c.GiveUp(t.Context(), "x"); found || err != nil {
		t.Errorf("unknown: %v %v", found, err)
	}
	// A 404 of something in between says nothing of the container.
	status, body = http.StatusNotFound, `not here`
	if _, _, err := c.Container(t.Context(), "x"); err == nil || nodescontrol.Refused(err) {
		t.Errorf("a proxy's 404: %v", err)
	}
	status, body = http.StatusBadGateway, ``
	if _, err := c.Put(t.Context(), "x", nodescontrol.Request{}); err == nil || nodescontrol.Refused(err) {
		t.Errorf("502: %v", err)
	}
}

func TestSecretsAreNotPrinted(t *testing.T) {
	r := nodescontrol.Request{Secrets: map[string]string{"A": "s3cret"}, RegistryLogin: &nodescontrol.RegistryLogin{Password: "s3cret"}}
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(f, r) + fmt.Sprintf(f, *r.RegistryLogin); strings.Contains(got, "s3cret") {
			t.Errorf("%s prints %s", f, got)
		}
	}
}
