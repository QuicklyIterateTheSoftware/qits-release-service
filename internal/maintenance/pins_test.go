package maintenance

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	goldenmasters "qits.wohlben.eu/qits-maintenance-golden-masters"
)

// The images of both lists, as qits-maintenance recorded its answers; a refusal is no list.
func TestThePins(t *testing.T) {
	refuse := false
	files := map[string]string{"/maintenance/api/pins": "listDependencyPins", "/maintenance/api/pins/images": "listImagePins"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := fs.ReadFile(goldenmasters.FS, "golden-masters/manifests-that-pin-artifacts/"+files[r.URL.Path]+".json")
		if refuse || err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	for _, l := range []struct {
		name string
		read func() ([]string, error)
		want []string
	}{
		{"of the platform", func() ([]string, error) { return c.DockerPins(t.Context()) },
			[]string{"qits/build-images/maven-base:2026.813.1", "qits/eventstream-daemon:2026.811.1"}},
		{"of others", func() ([]string, error) { return c.PinnedImages(t.Context()) }, []string{"hub/library/postgres:18.4", "node:24-alpine"}},
	} {
		refuse = false
		if got, err := l.read(); err != nil || !slices.Equal(got, l.want) {
			t.Errorf("the pins %s: %q %v", l.name, got, err)
		}
		refuse = true
		if got, err := l.read(); err == nil {
			t.Errorf("the pins %s after a refusal: %q", l.name, got)
		}
	}
}
