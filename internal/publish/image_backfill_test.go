package publish

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// imageStore is a fake SBOM store for the image backfill: it lists the
// versions it holds per package, keeps the first document, and fails the
// PUTs of the versions in failPut.
type imageStore struct {
	mu       sync.Mutex
	held     map[string][]byte // path -> document
	failPut  map[string]int    // version -> status
	listings int
	puts     []string
}

func (s *imageStore) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		pkg, version, doc := strings.Cut(r.URL.Path, "/-/")
		switch {
		case r.Method == http.MethodGet && !doc:
			s.listings++
			var versions []map[string]string
			for p := range s.held {
				if held, v, _ := strings.Cut(p, "/-/"); held == pkg {
					versions = append(versions, map[string]string{"version": v})
				}
			}
			if len(versions) == 0 {
				http.Error(w, "no such sbom package", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"versions": versions})
		case r.Method == http.MethodPut && doc:
			s.puts = append(s.puts, r.URL.Path)
			if status := s.failPut[version]; status != 0 {
				http.Error(w, "refused", status)
				return
			}
			if _, ok := s.held[r.URL.Path]; ok {
				w.WriteHeader(http.StatusOK)
				return
			}
			b, _ := io.ReadAll(r.Body)
			s.held[r.URL.Path] = b
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func earlierImage(name, v string) EarlierImageSbom {
	return EarlierImageSbom{Name: name, Version: v, Sbom: []byte(`{"bomFormat":"CycloneDX","v":"` + v + `"}`)}
}

const imgPkg = "/artifacts/sboms/docker/qits/build-images/release-tools"

// qits-3949: the SBOMs of an image's earlier versions the store holds none
// for are submitted, from the manifest's documents made from each tagged
// Dockerfile; a held one is never sent, and the release's own version is
// not one of them. A failed PUT is a warning and the rest go on.
func TestImageBackfillSubmitsTheMissingEarlierVersions(t *testing.T) {
	const name = "qits/build-images/release-tools"
	s := &imageStore{held: map[string][]byte{
		imgPkg + "/-/2026.1214.214919": []byte("held"),
	}, failPut: map[string]int{"2026.1213.225127": 503}}
	srv := s.serve(t)
	m := Manifest{Version: "2026.1215.10000", EarlierImages: []EarlierImageSbom{
		earlierImage(name, "2026.1215.10000"), // this release's: never
		earlierImage(name, "2026.1214.214919"),
		earlierImage(name, "2026.1214.201802"),
		earlierImage(name, "2026.1213.225127"),
		earlierImage(name, "2026.1211.173109"),
	}}
	var log bytes.Buffer
	registry{base: srv.URL, token: "t"}.backfillImageSboms(m, &log)

	if s.listings != 1 {
		t.Fatalf("listed %d times, want once per image", s.listings)
	}
	if string(s.held[imgPkg+"/-/2026.1214.214919"]) != "held" {
		t.Fatal("a held SBOM was overwritten")
	}
	for _, v := range []string{"2026.1214.201802", "2026.1211.173109"} {
		if got := s.held[imgPkg+"/-/"+v]; !strings.Contains(string(got), v) {
			t.Fatalf("%s: %q\n%s", v, got, log.String())
		}
	}
	want := []string{imgPkg + "/-/2026.1214.201802", imgPkg + "/-/2026.1213.225127", imgPkg + "/-/2026.1211.173109"}
	if fmt.Sprint(s.puts) != fmt.Sprint(want) {
		t.Fatalf("PUTs %v, want %v", s.puts, want)
	}
	if _, ok := s.held[imgPkg+"/-/2026.1215.10000"]; ok {
		t.Fatal("the release's own version was backfilled")
	}
	if !strings.Contains(log.String(), "docker "+name+" 2026.1213.225127: PUT ") || !strings.Contains(log.String(), "answered 503") {
		t.Fatal(log.String())
	}
}

// The backfill is bounded: at most ImageBackfillVersions versions of an
// image, the newest.
func TestImageBackfillIsBounded(t *testing.T) {
	const name = "qits/build-images/ci-slot"
	s := &imageStore{held: map[string][]byte{}}
	srv := s.serve(t)
	m := Manifest{Version: "2026.1301.10000"}
	for i := range ImageBackfillVersions + 5 {
		m.EarlierImages = append(m.EarlierImages, earlierImage(name, fmt.Sprintf("2026.1201.%d", 100+i)))
	}
	registry{base: srv.URL, token: "t"}.backfillImageSboms(m, io.Discard)
	if len(s.puts) != ImageBackfillVersions {
		t.Fatalf("%d PUTs, want %d", len(s.puts), ImageBackfillVersions)
	}
	for i := range 5 {
		if _, ok := s.held["/artifacts/sboms/docker/"+name+"/-/"+fmt.Sprintf("2026.1201.%d", 100+i)]; ok {
			t.Fatalf("an older version beyond the bound was submitted: 2026.1201.%d", 100+i)
		}
	}
}

// A store whose listing fails leaves the image for the next release and
// fails nothing.
func TestImageBackfillLeavesAnUnlistableImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()
	var log bytes.Buffer
	m := Manifest{Version: "2026.1215.10000", EarlierImages: []EarlierImageSbom{earlierImage("qits/x", "2026.1214.1")}}
	registry{base: srv.URL, token: "t"}.backfillImageSboms(m, &log)
	if !strings.Contains(log.String(), "docker qits/x: the versions with an SBOM cannot be listed") {
		t.Fatal(log.String())
	}
}

// The earlier images travel in the manifest; a publish step checks them as
// it checks the release's own.
func TestParseManifestHoldsEarlierImages(t *testing.T) {
	m := Manifest{Version: version, GoVersion: goVersion, Artifacts: []Artifact{},
		Images:        []ImageSbom{{Name: "qits/x", Sbom: []byte("{}")}},
		EarlierImages: []EarlierImageSbom{earlierImage("qits/x", "2026.1214.1")}}
	raw, err := EncodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseManifest(raw)
	if err != nil || len(got.EarlierImages) != 1 || got.EarlierImages[0].Version != "2026.1214.1" {
		t.Fatalf("%+v %v", got.EarlierImages, err)
	}
	for _, e := range []EarlierImageSbom{{Name: "Qits/X", Version: "2026.1214.1", Sbom: []byte("{}")},
		{Name: "qits/x", Version: "latest", Sbom: []byte("{}")}, {Name: "qits/x", Version: "2026.1214.1"}} {
		m.EarlierImages = []EarlierImageSbom{e}
		raw, _ := json.Marshal(m)
		if _, err := ParseManifest(string(raw)); err == nil {
			t.Fatalf("%+v was taken", e)
		}
	}
	if !ReleasedBefore("2026.1214.1", "2026.1215.1") || ReleasedBefore("2026.1215.1", "2026.1215.1") || ReleasedBefore("2026.1216.1", "2026.1215.1") {
		t.Fatal("ReleasedBefore")
	}
}
