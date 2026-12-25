package holdings_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/publish"
)

const digest = "sha256:abababababababababababababababababababababababababababababababab"

// Every kind is asked where qits-artifacts holds it; a 404 and a list
// without the version mean missing, and anything else means no answer.
func TestHolds(t *testing.T) {
	status, body := 200, ""
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.Path
		w.Header().Set(imagepins.DigestHeader, digest)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	reg := &holdings.Registry{Origin: srv.URL, HTTP: srv.Client()}
	const list = `{"versions":[{"version":"2.0.0"},{"version":"1.0.0"}]}`
	for _, c := range []struct {
		it   holdings.Item
		path string
		list bool
	}{
		{holdings.Item{Type: holdings.TypeImage, Name: "qits/x", Version: "1.0.0"}, "HEAD /v2/qits/x/manifests/1.0.0", false},
		{holdings.Item{Type: publish.TypeMaven, Name: "g.h:a", Version: "1.0.0"}, "GET /artifacts/content-hashes/maven/g.h:a/-/1.0.0", false},
		{holdings.Item{Type: publish.TypeNpm, Name: "@qits/x", Version: "1.0.0"}, "GET /artifacts/content-hashes/npm/@qits/x/-/1.0.0", false},
		{holdings.Item{Type: publish.TypeGo, Name: "qits.example.org/x", Version: "v0.1.0"}, "GET /artifacts/content-hashes/go/qits.example.org/x/-/v0.1.0", false},
		{holdings.Item{Type: publish.TypeDocs, Name: "@contracts/x", Version: "1.0.0"}, "GET /artifacts/docs/docs/@contracts/x", true},
		{holdings.Item{Type: publish.TypeDaemon, Name: "x", Version: "1.0.0"}, "GET /artifacts/api/repositories/daemons/daemons/x/versions", true},
		{holdings.Item{Type: publish.TypeApk, Name: "x", Version: "1.0.0"}, "GET /artifacts/api/repositories/apk/apks/x/versions", true},
		{holdings.Item{Type: publish.TypeNpm, Name: "@qits/x", Version: "1.0.0", Sbom: true}, "GET /artifacts/sboms/npm/@qits/x", true},
	} {
		status, body = 200, "{}"
		if c.list {
			body = list
		}
		held, got, err := reg.Holds(t.Context(), c.it)
		if err != nil || !held || asked != c.path || (got == digest) != (c.it.Type == holdings.TypeImage) {
			t.Errorf("%s: %v %q %v, asked %q", c.it, held, got, err, asked)
		}
		if c.list {
			other := c.it
			other.Version = "1.0"
			if held, _, err := reg.Holds(t.Context(), other); err != nil || held {
				t.Errorf("%s: %v %v, want missing", other, held, err)
			}
			body = "<html>"
			if held, _, err := reg.Holds(t.Context(), c.it); err == nil || held {
				t.Errorf("%s: an unreadable list answered %v %v", c.it, held, err)
			}
		}
		status = 404
		if held, _, err := reg.Holds(t.Context(), c.it); err != nil || held {
			t.Errorf("%s: %v %v on a 404, want missing", c.it, held, err)
		}
		for _, status = range []int{401, 403, 500, 503} {
			if held, _, err := reg.Holds(t.Context(), c.it); err == nil || held {
				t.Errorf("%s: %v %v on a %d, want no answer", c.it, held, err, status)
			}
		}
	}
	for _, it := range []holdings.Item{{Type: "helm", Name: "x", Version: "1"}, {Type: publish.TypeNpm, Name: "../x", Version: "1"},
		{Type: publish.TypeNpm, Name: "x", Version: "newest"}, {Type: publish.TypeNpm, Name: "x"}} {
		if _, _, err := reg.Holds(t.Context(), it); err == nil || !strings.HasPrefix(err.Error(), "holdings: ") {
			t.Errorf("%s: %v", it, err)
		}
	}
	srv.Close()
	if _, _, err := reg.Holds(t.Context(), holdings.Item{Type: publish.TypeNpm, Name: "x", Version: "1"}); err == nil {
		t.Error("a registry that is away answered")
	}
}
