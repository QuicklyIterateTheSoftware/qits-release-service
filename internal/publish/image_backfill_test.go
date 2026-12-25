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
// PUTs of the versions in failPut. Its images have the tags in tags; with
// failTags it answers their list with that status.
type imageStore struct {
	mu       sync.Mutex
	tags     map[string][]string // image -> tags
	failTags int
	tagLists int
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
		image, tagList := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/tags/list")
		switch {
		case r.Method == http.MethodGet && tagList && strings.HasPrefix(r.URL.Path, "/v2/"):
			s.tagLists++
			if s.failTags != 0 {
				http.Error(w, "refused", s.failTags)
				return
			}
			tags := s.tags[image]
			if tags == nil {
				tags = []string{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": image, "tags": tags})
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
	}, failPut: map[string]int{"2026.1213.225127": 503}, tags: map[string][]string{
		name: {"2026.1211.173109", "2026.1213.225127", "2026.1214.201802", "2026.1214.214919", "2026.1215.10000", "latest"},
	}}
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

	if s.listings != 1 || s.tagLists != 1 {
		t.Fatalf("listed the SBOMs %d and the tags %d times, want once per image", s.listings, s.tagLists)
	}
	if strings.Contains(log.String(), "passed over") {
		t.Fatal(log.String())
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
	s := &imageStore{held: map[string][]byte{}, tags: map[string][]string{}}
	srv := s.serve(t)
	m := Manifest{Version: "2026.1301.10000"}
	for i := range ImageBackfillVersions + 5 {
		s.tags[name] = append(s.tags[name], fmt.Sprintf("2026.1201.%d", 100+i))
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

// qits-5233: a version whose image the store no longer holds gets no SBOM.
// Forty versions cost two lists and a PUT for the one image that is held and
// lacks its SBOM, and the log says in one line how many were passed over.
func TestImageBackfillPassesOverTheImagesTheStoreNoLongerHolds(t *testing.T) {
	const name = "qits/qits-projects-goservice"
	const lacking, complete = "2026.1201.105", "2026.1201.120"
	s := &imageStore{
		held: map[string][]byte{"/artifacts/sboms/docker/" + name + "/-/" + complete: []byte("held")},
		tags: map[string][]string{name: {lacking, complete, "2026.1301.10000"}},
	}
	srv := s.serve(t)
	m := Manifest{Version: "2026.1301.10000"}
	for i := range ImageBackfillVersions {
		m.EarlierImages = append(m.EarlierImages, earlierImage(name, fmt.Sprintf("2026.1201.%d", 100+i)))
	}
	var log bytes.Buffer
	registry{base: srv.URL, token: "t"}.backfillImageSboms(m, &log)
	if want := []string{"/artifacts/sboms/docker/" + name + "/-/" + lacking}; fmt.Sprint(s.puts) != fmt.Sprint(want) {
		t.Fatalf("PUTs %v, want %v", s.puts, want)
	}
	if s.listings != 1 || s.tagLists != 1 {
		t.Fatalf("listed the SBOMs %d and the tags %d times, want once each", s.listings, s.tagLists)
	}
	want := "qits-release: sbom backfill: docker " + name + ": 38 earlier version(s) without an SBOM passed over: the store no longer holds their image\n" +
		"qits-release: sbom backfill: docker " + name + " " + lacking + " had no SBOM; submitted its Dockerfile's\n"
	if log.String() != want {
		t.Fatalf("log %q, want %q", log.String(), want)
	}
}

// An image the store holds nothing of at all (it answers an empty list) is
// passed over; one whose versions all have an SBOM is not asked about.
func TestImageBackfillAsksForTheTagsOnlyWhenAnSbomIsMissing(t *testing.T) {
	s := &imageStore{held: map[string][]byte{"/artifacts/sboms/docker/qits/x/-/2026.1214.1": []byte("held")}}
	srv := s.serve(t)
	var log bytes.Buffer
	r := registry{base: srv.URL, token: "t"}
	r.backfillImageSboms(Manifest{Version: "2026.1215.10000", EarlierImages: []EarlierImageSbom{earlierImage("qits/x", "2026.1214.1")}}, &log)
	if s.tagLists != 0 || len(s.puts) != 0 || log.Len() != 0 {
		t.Fatalf("%d tag lists, PUTs %v, log %q", s.tagLists, s.puts, log.String())
	}
	r.backfillImageSboms(Manifest{Version: "2026.1215.10000", EarlierImages: []EarlierImageSbom{earlierImage("qits/y", "2026.1214.1")}}, &log)
	if s.tagLists != 1 || len(s.puts) != 0 || !strings.Contains(log.String(), "docker qits/y: 1 earlier version(s) without an SBOM passed over") {
		t.Fatalf("%d tag lists, PUTs %v, log %q", s.tagLists, s.puts, log.String())
	}
}

// A store that cannot list the tags gets no SBOM, and no version is called
// gone: a 404 is no answer either, since the store lists an image it does
// not hold as empty. The next image is still asked about.
func TestImageBackfillSubmitsNothingWithoutTheTags(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized, http.StatusNotFound} {
		s := &imageStore{held: map[string][]byte{}, failTags: status}
		srv := s.serve(t)
		var log bytes.Buffer
		registry{base: srv.URL, token: "t"}.backfillImageSboms(Manifest{Version: "2026.1215.10000", EarlierImages: []EarlierImageSbom{
			earlierImage("qits/x", "2026.1214.1"), earlierImage("qits/y", "2026.1214.1")}}, &log)
		if len(s.puts) != 0 || s.tagLists != 2 {
			t.Fatalf("%d: PUTs %v, %d tag lists", status, s.puts, s.tagLists)
		}
		if got := log.String(); strings.Count(got, "the versions whose image the store holds cannot be listed") != 2 || strings.Contains(got, "passed over") {
			t.Fatalf("%d: %s", status, got)
		}
	}
	// No tag list but another document, and no answer at all.
	for name, answer := range map[string]http.HandlerFunc{
		"cannot be listed":                      func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") },
		"the rest is left for the next release": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method != http.MethodGet:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			case strings.HasPrefix(r.URL.Path, "/v2/"):
				answer(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		var log bytes.Buffer
		registry{base: srv.URL, token: "t"}.backfillImageSboms(Manifest{Version: "2026.1215.10000",
			EarlierImages: []EarlierImageSbom{earlierImage("qits/x", "2026.1214.1")}}, &log)
		srv.Close()
		if !strings.Contains(log.String(), name) || strings.Contains(log.String(), "passed over") {
			t.Fatalf("%s: %s", name, log.String())
		}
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
