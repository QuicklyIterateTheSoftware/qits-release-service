package projects_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/projects"
)

func TestProjects(t *testing.T) {
	status, body := http.StatusOK, `{"entries":[{"project":{"id":"p1","slug":"qits","name":"Qits"}},{"project":{"id":"p2","slug":"b","name":"B"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/projects/api/projects" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &projects.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	all, err := c.Projects(context.Background())
	if err != nil || len(all) != 2 || all[0] != (projects.Project{ID: "p1", Slug: "qits", Name: "Qits"}) {
		t.Fatalf("%v %v", all, err)
	}
	body = "no json"
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("a list that is no JSON")
	}
	status = http.StatusBadGateway
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("a 502")
	}
}
