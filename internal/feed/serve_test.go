package feed_test

import (
	"net/http"
	"net/http/httptest"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/feed"
)

// serve serves the request's stream of f alone.
func (w *world) serve(f *feed.Feed, id string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if err := f.ServeRequest(rw, r, "a", id, time.Time{}); err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
		}
	}))
	w.Cleanup(srv.Close)
	return srv.URL
}
