package publish

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignableDaemonAndCanonicalPayload(t *testing.T) {
	for _, tc := range []struct {
		name      string
		component string
		arch      string
		ok        bool
	}{
		{"public-ingress-linux-amd64", "public-ingress", "amd64", true},
		{"public-ingress-linux-arm64", "public-ingress", "arm64", true},
		{"qits-demo-daemon", "", "", false},
		{"public-ingress-darwin-arm64", "", "", false},
		{"public-ingress-linux-amd64.sig", "", "", false},
	} {
		comp, arch, ok := SignableDaemon(tc.name)
		if ok != tc.ok || comp != tc.component || arch != tc.arch {
			t.Errorf("SignableDaemon(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.name, comp, arch, ok, tc.component, tc.arch, tc.ok)
		}
	}

	sum := sha256.Sum256([]byte("binary-bytes"))
	hexSum := hex.EncodeToString(sum[:])
	want := hexSum + "\n2026.1230.151240\namd64\npublic-ingress\n"
	if got := string(DaemonSigningPayload("sha256:"+hexSum, "2026.1230.151240", "amd64", "public-ingress")); got != want {
		t.Fatalf("DaemonSigningPayload = %q, want %q", got, want)
	}
}

func stageSignableDaemons(t *testing.T, amd64Bytes, arm64Bytes []byte) (wt string, env map[string]string) {
	t.Helper()
	vol := t.TempDir()
	wt = filepath.Join(vol, "rel", version)
	write(t, filepath.Join(wt, "amd64/out/public-ingress"), string(amd64Bytes))
	write(t, filepath.Join(wt, "arm64/out/public-ingress"), string(arm64Bytes))
	releaseYML := "" +
		"artifacts:\n" +
		"  - { type: daemon, name: public-ingress-linux-amd64, path: amd64 }\n" +
		"  - { type: daemon, name: public-ingress-linux-arm64, path: arm64 }\n"
	m, blocked, err := Declare([]byte(releaseYML), nil, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 2 {
		t.Fatalf("Declare: m=%+v blocked=%+v err=%v", m, blocked, err)
	}
	raw, _ := json.Marshal(m)
	env = map[string]string{
		EnvManifest:     string(raw),
		"QITS_WORKTREE": wt,
		"QITS_DOMAIN":   domain,
		"QITS_TOKEN":    "step-token",
	}
	var stageOut, stageErr bytes.Buffer
	if code := StageMain(func(k string) string { return env[k] }, &stageOut, &stageErr); code != 0 {
		t.Fatalf("StageMain exit %d: %s\n%s", code, stageOut.String(), stageErr.String())
	}
	staged, ok := ParseStaged(stageOut.String())
	if !ok {
		t.Fatalf("no staged summary: %s", stageOut.String())
	}
	stagedRaw, _ := json.Marshal(staged)
	env[EnvStaged] = string(stagedRaw)
	return wt, env
}

func withLocalCheckAndServer(t *testing.T, srvURL string) func() {
	t.Helper()
	origBase := registryBase
	origCheck := checkRun
	registryBase = func(string) string { return srvURL }
	checkRun = func(cenv []string, stdout, stderr io.Writer) (int, error) {
		m := map[string]string{}
		for _, kv := range cenv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		if m[EnvDaemonSigningKey] != "" || m[EnvDaemonSigningKey+"_FILE"] != "" {
			t.Errorf("CheckMain must never receive %s", EnvDaemonSigningKey)
		}
		return CheckMain(func(k string) string { return m[k] }, stdout, stderr), nil
	}
	return func() {
		registryBase = origBase
		checkRun = origCheck
	}
}

func TestPublishSignedDaemonHappyPath(t *testing.T) {
	amd64Bytes := []byte("\x7fELF-public-ingress-amd64")
	arm64Bytes := []byte("\x7fELF-public-ingress-arm64")
	_, env := stageSignableDaemons(t, amd64Bytes, arm64Bytes)

	seed := bytes.Repeat([]byte{0x42}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	// Deliver key as a 0400 secret file (QITS_DAEMON_SIGNING_KEY_FILE).
	keyFile := filepath.Join(t.TempDir(), EnvDaemonSigningKey)
	if err := os.WriteFile(keyFile, []byte(base64.StdEncoding.EncodeToString(seed)), 0o400); err != nil {
		t.Fatal(err)
	}
	env[EnvDaemonSigningKey+"_FILE"] = keyFile

	sigs := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ".sig/"+version):
			sigs[r.URL.Path] = body
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/artifacts/daemons/"):
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer withLocalCheckAndServer(t, srv.URL)()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(func(k string) string { return env[k] }, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}

	for _, tc := range []struct {
		arch string
		bin  []byte
	}{
		{"amd64", amd64Bytes},
		{"arm64", arm64Bytes},
	} {
		sigPath := "/artifacts/daemons/public-ingress-linux-" + tc.arch + ".sig/" + version
		rawSig, ok := sigs[sigPath]
		if !ok {
			t.Fatalf("missing signature upload for %s", sigPath)
		}
		if len(rawSig) != 89 || rawSig[len(rawSig)-1] != '\n' {
			t.Fatalf("%s: unexpected sig length/format: %d %q", sigPath, len(rawSig), string(rawSig))
		}
		sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawSig)))
		if err != nil || len(sig) != ed25519.SignatureSize {
			t.Fatalf("%s: invalid base64 sig: %v", sigPath, err)
		}
		sum := sha256.Sum256(tc.bin)
		payload := DaemonSigningPayload(hex.EncodeToString(sum[:]), version, tc.arch, "public-ingress")
		if !ed25519.Verify(pub, payload, sig) {
			t.Fatalf("%s: Ed25519 signature did not verify", sigPath)
		}
	}
}

func TestPublishSignedDaemonFailsClosedWithoutKey(t *testing.T) {
	_, env := stageSignableDaemons(t, []byte("amd64"), []byte("arm64"))

	uploads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads++
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	defer withLocalCheckAndServer(t, srv.URL)()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(func(k string) string { return env[k] }, &pubOut, &pubErr); code != 1 {
		t.Fatalf("PublishMain without key: exit %d, want 1\n%s", code, pubErr.String())
	}
	if uploads != 0 {
		t.Fatalf("expected 0 uploads without signing key, got %d", uploads)
	}
}

func TestPublishSignedDaemonRetrySignsStoredDigestAndAdoptsValidSig(t *testing.T) {
	amd64Rebuild := []byte("\x7fELF-rebuilt-amd64")
	arm64Bytes := []byte("\x7fELF-arm64")
	_, env := stageSignableDaemons(t, amd64Rebuild, arm64Bytes)

	// Earlier attempt uploaded different amd64 bytes.
	storedAmd64Sum := sha256.Sum256([]byte("\x7fELF-earlier-amd64"))
	storedAmd64Digest := "sha256:" + hex.EncodeToString(storedAmd64Sum[:])
	earlierRaw, _ := json.Marshal(Earlier{
		Stored: []Stored{{Type: TypeDaemon, Name: "public-ingress-linux-amd64", Version: version, Digest: storedAmd64Digest}},
	})
	env[EnvEarlier] = string(earlierRaw)

	seed := bytes.Repeat([]byte{0x77}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	env[EnvDaemonSigningKey] = base64.StdEncoding.EncodeToString(seed)

	// Precompute valid existing sig for arm64 (simulating 409 on .sig upload).
	arm64Sum := sha256.Sum256(arm64Bytes)
	arm64Digest := "sha256:" + hex.EncodeToString(arm64Sum[:])
	arm64Payload := DaemonSigningPayload(arm64Digest, version, "arm64", "public-ingress")
	arm64ValidSig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, arm64Payload)) + "\n"

	var uploadedAmd64Sig []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/public-ingress-linux-amd64/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodHead && r.URL.Path == "/artifacts/daemons/public-ingress-linux-amd64/"+version:
			w.Header().Set("Docker-Content-Digest", storedAmd64Digest)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/public-ingress-linux-amd64.sig/"+version:
			uploadedAmd64Sig = body
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/public-ingress-linux-arm64/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodHead && r.URL.Path == "/artifacts/daemons/public-ingress-linux-arm64/"+version:
			w.Header().Set("Docker-Content-Digest", arm64Digest)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/public-ingress-linux-arm64.sig/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/daemons/public-ingress-linux-arm64.sig/"+version:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(arm64ValidSig))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer withLocalCheckAndServer(t, srv.URL)()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(func(k string) string { return env[k] }, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain retry exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}

	// Verify amd64 .sig signed storedAmd64Digest (NOT amd64Rebuild).
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(uploadedAmd64Sig)))
	if err != nil {
		t.Fatalf("decode amd64 sig: %v", err)
	}
	storedPayload := DaemonSigningPayload(storedAmd64Digest, version, "amd64", "public-ingress")
	if !ed25519.Verify(pub, storedPayload, sig) {
		t.Fatal("amd64 .sig did not verify over the stored earlier digest")
	}
	rebuiltSum := sha256.Sum256(amd64Rebuild)
	rebuiltPayload := DaemonSigningPayload(hex.EncodeToString(rebuiltSum[:]), version, "amd64", "public-ingress")
	if ed25519.Verify(pub, rebuiltPayload, sig) {
		t.Fatal("amd64 .sig verified over the un-uploaded rebuild digest instead of stored")
	}
}
