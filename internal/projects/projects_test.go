package projects_test

import (
	"context"
	"errors"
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
	if id, err := c.ProjectID(context.Background(), "b"); err != nil || id != "p2" {
		t.Fatalf("%q %v", id, err)
	}
	// A name is no slug.
	if _, err := c.ProjectID(context.Background(), "Qits"); !errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	body = `{"entries":[{"project":{"slug":"qits"}}]}`
	if _, err := c.ProjectID(context.Background(), "qits"); err == nil || errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("a project without its id: %v", err)
	}
	body = "no json"
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("a list that is no JSON")
	}
	status = http.StatusBadGateway
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("a 502")
	}
	if _, err := c.ProjectID(context.Background(), "qits"); err == nil || errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("a 502 reads as no such project: %v", err)
	}
}

func TestWorkItem(t *testing.T) {
	status, body := http.StatusOK, `{"qualifiedId":"qits-6109","title":"Restore per-release changelogs","status":"IMPLEMENTING"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/projects/api/work/qits-6109" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &projects.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	item, err := c.WorkItem(context.Background(), "qits-6109")
	if err != nil || item != (projects.WorkItem{QualifiedID: "qits-6109", Title: "Restore per-release changelogs"}) {
		t.Fatalf("%+v %v", item, err)
	}
	status, body = http.StatusNotFound, `{"message":"not found"}`
	if _, err := c.WorkItem(context.Background(), "qits-6109"); !errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("404: %v", err)
	}
	status, body = http.StatusServiceUnavailable, "down"
	if _, err := c.WorkItem(context.Background(), "qits-6109"); err == nil || errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("503: %v", err)
	}
	status, body = http.StatusOK, `{"title":"no id"}`
	if _, err := c.WorkItem(context.Background(), "qits-6109"); err == nil {
		t.Fatalf("missing qualifiedId succeeded")
	}
	status, body = http.StatusOK, "not json"
	if _, err := c.WorkItem(context.Background(), "qits-6109"); err == nil {
		t.Fatalf("bad JSON succeeded")
	}
}
