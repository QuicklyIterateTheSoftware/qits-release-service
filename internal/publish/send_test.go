package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

var realPause = pause

// No test sleeps; one that looks at the pauses sets its own.
func init() { pause = func(context.Context, time.Duration) {} }

// recordPauses answers the pauses taken from now on.
func recordPauses(t *testing.T) *[]time.Duration {
	var got []time.Duration
	old := pause
	pause = func(_ context.Context, d time.Duration) { got = append(got, d) }
	t.Cleanup(func() { pause = old })
	return &got
}

// lossyStore answers an upload it holds as qits-artifacts-goservice does. The
// first try of every request (and all of them, with away) fails: with lost it
// is carried out and its connection closed, else answered 503.
type lossyStore struct {
	mu         sync.Mutex
	lost, away bool
	// noHashes: the content hash of an npm package is not recorded.
	noHashes bool
	tries    map[string]int
	files    map[string][]byte
	hashes   map[string]string
}

func newLossyStore(t *testing.T) (*lossyStore, string) {
	s := &lossyStore{tries: map[string]int{}, files: map[string][]byte{}, hashes: map[string]string{}}
	srv := httptest.NewServer(s)
	old := registryBase
	registryBase = func(string) string { return srv.URL }
	t.Cleanup(func() { registryBase = old; srv.Close() })
	return s, srv.URL
}

func (s *lossyStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.RequestURI()
	s.tries[key]++
	fail := s.away || s.tries[key] == 1
	if fail && !s.lost {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	rec := httptest.NewRecorder()
	s.serve(rec, r, body)
	if fail {
		panic(http.ErrAbortHandler) // the connection closes with no answer
	}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (s *lossyStore) serve(w http.ResponseWriter, r *http.Request, body []byte) {
	p := r.URL.Path
	held, ok := s.files[p]
	same := bytes.Equal(held, body)
	digest := sha256.Sum256(held)
	hexed := hex.EncodeToString(digest[:])
	under := func(prefix string) bool { return strings.HasPrefix(p, "/artifacts/"+prefix) }
	hash := func() {
		if h := r.Header.Get("X-Artifacts-Content-Hash"); h != "" && !(s.noHashes && under("npm/")) {
			s.hashes[ledgerKey(p, body)] = h
		}
	}
	switch {
	case under("content-hashes/"):
		key := strings.TrimPrefix(p, "/artifacts/content-hashes/")
		if h, ok := s.hashes[key]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"version": version, "contentHash": h})
		} else if s.noHashes && strings.HasPrefix(key, "npm/") && s.held("/artifacts/npm/npm/") {
			_ = json.NewEncoder(w).Encode(map[string]any{"version": version, "contentHash": nil})
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	case r.Method == http.MethodHead:
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", `"`+hexed+`"`)
	case r.Method == http.MethodGet:
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(held)
	case strings.Contains(p, "/dist-tags/"):
	case !ok:
		s.files[p] = body
		hash()
		w.WriteHeader(http.StatusCreated)
	case under("maven/"), under("go/"):
		if !same {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		hash()
		w.WriteHeader(http.StatusCreated)
	case under("npm/"):
		w.WriteHeader(http.StatusForbidden)
	case under("sboms/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"alreadyPublished": true, "digest": "sha256:" + hexed})
	default: // daemons, apk, docs
		w.WriteHeader(http.StatusConflict)
	}
}

func (s *lossyStore) held(prefix string) bool {
	for p := range s.files {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// Every request of a maven, npm and go release fails once, unanswered after
// it was carried out or with a 503: the release is published all the same,
// each body whole, and the log says each repeat.
func TestEveryRequestIsRepeatedOnce(t *testing.T) {
	for name, set := range map[string]func(*lossyStore){
		"answers lost after the upload":    func(s *lossyStore) { s.lost = true },
		"lost and no npm hash is recorded": func(s *lossyStore) { s.lost, s.noHashes = true, true },
		"503 once":                         func(*lossyStore) {},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newLossyStore(t)
			set(s)
			f := newFixture(t)
			f.stage(t)
			code, out, errs := f.publishNow(t)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
			sum, _ := ParseSummary(out)
			if len(sum.Artifacts) != 3 {
				t.Fatalf("%+v", sum)
			}
			for _, a := range sum.Artifacts {
				if a.Outcome != OutcomePublished {
					t.Errorf("%+v", a)
				}
			}
			var kinds []string
			for key, n := range s.tries {
				if n != 2 && !strings.Contains(key, "/content-hashes/npm/") {
					t.Errorf("%s was sent %d times", key, n)
				}
				if p, ok := strings.CutPrefix(key, "PUT /artifacts/"); ok {
					kinds = append(kinds, p[:strings.Index(p, "/")])
					if len(s.files["/artifacts/"+p]) == 0 && !strings.Contains(p, "dist-tags") {
						t.Errorf("%s was repeated without its body", key)
					}
				}
			}
			for _, k := range []string{"maven", "npm", "go", "sboms"} {
				if !slices.Contains(kinds, k) {
					t.Errorf("no %s upload in %v", k, kinds)
				}
			}
			if !strings.Contains(errs, "(try 1 of 5); trying again in 5 s\n") {
				t.Errorf("the log names no repeat: %s", errs)
			}
		})
	}
}

// The uploads the store answers with a 409 the second time: a daemon's and an
// apk's stored bytes are compared, and on record for a rerun.
func TestLostAnswersOfDaemonDocsAndApk(t *testing.T) {
	oldSigner := apksignerRun
	apksignerRun = func([]string, string) ([]byte, error) { return []byte(apksignerOut), nil }
	defer func() { apksignerRun = oldSigner }()
	data := []byte("the bytes")
	sum := sha256.Sum256(data)
	hash := "sha256:" + hex.EncodeToString(sum[:])
	for _, tc := range []struct{ typ, ext, path string }{
		{TypeDaemon, ".bin", "/artifacts/daemons/x/" + version},
		{TypeApk, ".apk", "/artifacts/apk/x/" + version},
		{TypeDocs, ".tgz", "/artifacts/docs/docs/x/-/" + version},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			s, base := newLossyStore(t)
			s.lost = true
			var record bytes.Buffer
			r := registry{base: base, token: "t", record: &record}
			p, err := r.publish(Artifact{ID: "a1", Type: tc.typ, Name: "x"}, Manifest{Version: version},
				map[string][]byte{"a1" + tc.ext: data}, hash, io.Discard)
			if err != nil || p.Outcome != OutcomePresent || s.tries["PUT "+tc.path] != 2 || !bytes.Equal(s.files[tc.path], data) {
				t.Fatalf("%+v %v %v", p, err, s.tries)
			}
			if got := ParseStored(record.String()); tc.typ != TypeDocs && (len(got) != 1 || got[0].Digest != hash) {
				t.Fatalf("the stored bytes are not on record: %q", record.String())
			}
		})
	}
}

// A repeat that meets another's content is still refused.
func TestARepeatedNpmUploadOverOtherContentIsRefused(t *testing.T) {
	s, base := newLossyStore(t)
	s.files["/artifacts/npm/npm/x"] = []byte("other")
	s.hashes["npm/x/-/"+version] = "v1:sha256:other"
	err := registry{base: base, token: "t"}.uploadNpm("x", version, []byte("{}"), "v1:sha256:mine")
	if err == nil || !strings.Contains(err.Error(), "answered 403") {
		t.Fatal(err)
	}
}

// A store that stays away ends the step with ExitStore after five tries and
// the image push's pauses.
func TestAStoreThatStaysAway(t *testing.T) {
	for _, lost := range []bool{false, true} {
		s, _ := newLossyStore(t)
		s.away, s.lost = true, lost
		f := newFixture(t)
		f.stage(t)
		got := recordPauses(t)
		code, _, errs := f.publishNow(t)
		if code != ExitStore || !strings.Contains(errs, "(try 5 of 5)\n") || strings.Count(errs, "trying again in") != 4 {
			t.Fatalf("exit %d: %s", code, errs)
		}
		if want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}; !slices.Equal(*got, want) {
			t.Fatalf("pauses %v", *got)
		}
		if len(s.tries) != 1 {
			t.Fatalf("requests after the store stayed away: %v", s.tries)
		}
	}
}

// A 4xx ends the request at once, 408 and 429 too.
func TestARefusalIsNotRepeated(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 408, 409, 429} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n++
			w.WriteHeader(status)
		}))
		err := registry{base: srv.URL, token: "t"}.uploadNpm("x", version, []byte("{}"), "h")
		srv.Close()
		if n != 1 || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("answered %d", status)) {
			t.Errorf("%d: %d requests, %v", status, n, err)
		}
	}
}

// The step's time bounds the repeats: none begins with too little left, a
// store that never answers is given up at the end, and the backfills end with
// the step.
func TestTheStepsTimeBoundsTheRepeats(t *testing.T) {
	step := dsl.ToolStep(dsl.PlanStep{Builtin: dsl.BuiltinPublishArtifacts}, "image")
	if time.Duration(step.TimeoutSeconds)*time.Second != stepLimit {
		t.Fatalf("the step's limit is %d s, stepLimit %s", step.TimeoutSeconds, stepLimit)
	}
	s, base := newLossyStore(t)
	s.away = true
	ctx, cancel := context.WithTimeout(context.Background(), leastTry+7*time.Second)
	defer cancel()
	r := registry{base: base, token: "t", ctx: ctx}
	_, err := r.send(http.MethodGet, base+"/x", nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "(try 2 of 5); too little of the step's time is left") {
		t.Fatal(err)
	}
	if end, _ := ctx.Deadline(); r.within(time.Hour) != end || !r.within(time.Second).Before(end) {
		t.Fatal("a budget outlives the step")
	}

	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer silent.Close()
	short, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	_, err = registry{token: "t", ctx: short}.send(http.MethodGet, silent.URL, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !strings.Contains(err.Error(), "(try 1 of 5)") {
		t.Fatal(err)
	}
}

// A context cancelled during a pause (the real one, 5 s) ends it at once,
// with no further request.
func TestCancelledWhilePausing(t *testing.T) {
	old := pause
	defer func() { pause = old }()
	ctx, cancel := context.WithCancel(context.Background())
	pause = func(ctx context.Context, d time.Duration) {
		cancel()
		realPause(ctx, d)
	}
	s, base := newLossyStore(t)
	start := time.Now()
	_, err := registry{token: "t", ctx: ctx}.send(http.MethodGet, base+"/x", nil, "", nil)
	if err == nil || s.tries["GET /x"] != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("%v %v after %s", err, s.tries, time.Since(start))
	}
}

// An answer that breaks off is no answer.
func TestABrokenOffAnswerIsRepeated(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n++; n == 1 {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = w.Write([]byte("whole"))
	}))
	defer srv.Close()
	a, err := registry{token: "t"}.send(http.MethodGet, srv.URL, nil, "", nil)
	if err != nil || string(a.body) != "whole" || n != 2 {
		t.Fatalf("%q %v after %d", a.body, err, n)
	}
}

// The images' SBOMs and the backfills are sent once.
func TestWhatFailsNothingIsSentOnce(t *testing.T) {
	s, base := newLossyStore(t)
	s.away = true
	r := registry{base: base, token: "t"}
	r.imageSbom(ImageSbom{Name: "qits/x", Sbom: []byte("{}")}, version, nil, io.Discard)
	r.backfillImageSboms(Manifest{Version: version, EarlierImages: []EarlierImageSbom{{Name: "qits/x", Version: "2026.1101.1"}}}, io.Discard)
	for key, n := range s.tries {
		if n != 1 {
			t.Errorf("%s was sent %d times", key, n)
		}
	}
	if len(s.tries) != 2 {
		t.Errorf("%v", s.tries)
	}
}
