package imagepins_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/imagepins"
)

const digest = "sha256:c72a09fad6e69c2220e61bb2c087722adfc090110961c6a47712221aaf702cce"

func registry(t *testing.T, h http.HandlerFunc) *imagepins.Registry {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &imagepins.Registry{Origin: srv.URL, HTTP: srv.Client()}
}

func TestATagIsPinnedToTheDigestTheRegistryNames(t *testing.T) {
	var method, path, accept string
	r := registry(t, func(w http.ResponseWriter, req *http.Request) {
		method, path, accept = req.Method, req.URL.Path, req.Header.Get("Accept")
		w.Header().Set(imagepins.DigestHeader, digest)
	})
	got, err := r.Pin(context.Background(), "qits/build-images/ci-slot:latest")
	if err != nil || got != "qits/build-images/ci-slot@"+digest {
		t.Fatalf("%q %v", got, err)
	}
	if method != http.MethodHead || path != "/v2/qits/build-images/ci-slot/manifests/latest" ||
		!strings.HasPrefix(accept, "application/vnd.oci.image.index.v1+json") {
		t.Fatalf("%s %s %s", method, path, accept)
	}
}

func TestADigestIsKeptAndNoRegistryIsAsked(t *testing.T) {
	r := registry(t, func(http.ResponseWriter, *http.Request) { t.Error("the registry was asked") })
	ref := "qits/build-images/ci-slot@" + digest
	if got, err := r.Pin(context.Background(), ref); err != nil || got != ref {
		t.Fatalf("%q %v", got, err)
	}
}

func TestNoAnswerIsAnError(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"not found":    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"unauthorized": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"no digest":    func(http.ResponseWriter, *http.Request) {},
		"bad digest": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(imagepins.DigestHeader, "sha256:nothex")
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := registry(t, h).Pin(context.Background(), "qits/build-images/ci-slot:latest"); err == nil {
				t.Fatalf("pinned %q", got)
			}
		})
	}
	// Only a 404 says the image is gone; the rest may pass.
	gone := registry(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	if _, err := gone.Pin(context.Background(), "qits/build-images/ci-slot:latest"); !errors.Is(err, imagepins.ErrNoImage) {
		t.Fatalf("a 404: %v", err)
	}
	if _, err := registry(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }).Pin(context.Background(), "qits/build-images/ci-slot:latest"); errors.Is(err, imagepins.ErrNoImage) {
		t.Fatal("a 502 says the image is gone")
	}
	down := &imagepins.Registry{Origin: "http://127.0.0.1:1", HTTP: http.DefaultClient}
	if _, err := down.Pin(context.Background(), "qits/build-images/ci-slot:latest"); err == nil {
		t.Fatal("pinned with no registry")
	}
}

func TestARefWithoutATagIsRefused(t *testing.T) {
	r := registry(t, func(http.ResponseWriter, *http.Request) { t.Error("the registry was asked") })
	for _, ref := range []string{"qits/build-images/ci-slot", "registry:5000/qits/x", "qits/../x:1", "qits/x:bad tag", "Qits/x:1"} {
		if got, err := r.Pin(context.Background(), ref); err == nil {
			t.Fatalf("%q pinned to %q", ref, got)
		}
	}
}

func TestNewSendsTheBearerToTheRegistry(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth = req.Header.Get("Authorization")
		w.Header().Set(imagepins.DigestHeader, digest)
	}))
	defer srv.Close()
	r := imagepins.New(srv.URL+"/", tokens("tok"))
	if _, err := r.Pin(context.Background(), "qits/build-images/ci-slot:1"); err != nil || auth != "Bearer tok" {
		t.Fatalf("%q %v", auth, err)
	}
}

type tokens string

func (s tokens) Token(context.Context) (string, error) { return string(s), nil }
