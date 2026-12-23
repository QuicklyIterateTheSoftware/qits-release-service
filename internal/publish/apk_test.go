package publish

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const apkCert = "3a1b5c7d9e0f2a4b6c8d0e1f3a5b7c9d1e2f4a6b8c0d2e4f6a8b0c2d4e6f8a0b"

// apksignerOut is what `apksigner verify --print-certs` prints for a
// v2/v3-signed APK with one signer.
const apksignerOut = "Signer #1 certificate DN: CN=qits-landing-kotlinapp, O=qits\n" +
	"Signer #1 certificate SHA-256 digest: " + apkCert + "\n" +
	"Signer #1 certificate SHA-1 digest: 0123456789abcdef0123456789abcdef01234567\n" +
	"Signer #1 certificate MD5 digest: 0123456789abcdef0123456789abcdef\n"

func apkOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for k, v := range files {
		w, _ := z.Create(k)
		_, _ = w.Write([]byte(v))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestDeclareApk(t *testing.T) {
	m, blocked, err := Declare([]byte("artifacts:\n  - { type: apk, name: qits-landing-kotlinapp, path: app/build/outputs/apk/release/app-release.apk }\n"), nil, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 {
		t.Fatalf("Declare: %+v %+v %v", m, blocked, err)
	}
	a := m.Artifacts[0]
	if a.Type != TypeApk || a.Name != "qits-landing-kotlinapp" || a.Path != "app/build/outputs/apk/release/app-release.apk" || a.IfChanged || a.Sbom != "" {
		t.Fatalf("the apk artifact: %+v", a)
	}
	if got := FilesOf(a); len(got) != 1 || got[0] != "a1.apk" {
		t.Fatalf("FilesOf: %v", got)
	}
	raw, _ := json.Marshal(m)
	if _, err := ParseManifest(string(raw)); err != nil {
		t.Fatalf("ParseManifest refused the declared apk: %v", err)
	}
	for name, yml := range map[string]string{
		"no path":      "{ type: apk, name: app }",
		"the worktree": "{ type: apk, name: app, path: . }",
		"no apk file":  "{ type: apk, name: app, path: out/app.zip }",
		"outside":      "{ type: apk, name: app, path: ../app.apk }",
		"publish":      "{ type: apk, name: app, path: app.apk, publish: always }",
		"sbom":         "{ type: apk, name: app, path: app.apk, sbom: out/sbom.json }",
		"link":         "{ type: apk, name: app, path: app.apk, link: [x] }",
		"upper case":   "{ type: apk, name: App, path: app.apk }",
		"a group":      "{ type: apk, name: \"@qits/app\", path: app.apk }",
		"too long":     "{ type: apk, name: " + strings.Repeat("a", 65) + ", path: app.apk }",
	} {
		if m, _, err := Declare([]byte("artifacts:\n  - "+yml+"\n"), nil, version, goVersion, modulePrefix); err == nil {
			t.Errorf("%s: declared %+v, want a refusal", name, m.Artifacts)
		}
	}
	// A manifest a step is told holds an apk only as Declare makes it.
	for name, mutate := range map[string]func(*Artifact){
		"sbom":       func(a *Artifact) { a.Sbom = "out/sbom.json" },
		"if-changed": func(a *Artifact) { a.IfChanged = true },
		"tag":        func(a *Artifact) { a.Tag = map[string]string{"x": strings.Repeat("0", 64)} },
		"worktree":   func(a *Artifact) { a.Path = "." },
		"name":       func(a *Artifact) { a.Name = "App" },
	} {
		bad := m
		bad.Artifacts = []Artifact{a}
		mutate(&bad.Artifacts[0])
		raw, _ := json.Marshal(bad)
		if _, err := ParseManifest(string(raw)); err == nil {
			t.Errorf("ParseManifest took an apk with %s", name)
		}
	}
}

func TestParseApksignerCerts(t *testing.T) {
	if got, err := parseApksignerCerts([]byte(apksignerOut)); err != nil || got != apkCert {
		t.Fatalf("one signer: %q %v", got, err)
	}
	colons := strings.ToUpper(apkCert[0:2])
	for i := 2; i < 64; i += 2 {
		colons += ":" + strings.ToUpper(apkCert[i:i+2])
	}
	withWarning := "WARNING: META-INF/MANIFEST.MF not protected by signature.\nSigner #1 certificate SHA-256 digest: " + colons + "\n"
	if got, err := parseApksignerCerts([]byte(withWarning)); err != nil || got != apkCert {
		t.Fatalf("the colon form: %q %v", got, err)
	}
	for name, out := range map[string]string{
		"no signer":   "DOES NOT VERIFY\nERROR: Missing META-INF/MANIFEST.MF\n",
		"empty":       "",
		"two signers": apksignerOut + "Signer #2 certificate SHA-256 digest: " + strings.Repeat("b", 64) + "\n",
		"no digest":   "Signer #1 certificate SHA-256 digest: nope\n",
	} {
		if got, err := parseApksignerCerts([]byte(out)); err == nil {
			t.Errorf("%s: %q, want an error", name, got)
		}
	}
}

func TestApkStageCheckPublish(t *testing.T) {
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	apk := apkOf(t, map[string]string{"AndroidManifest.xml": "\x03\x00binary-xml", "classes.dex": "dex\n035", "META-INF/CERT.RSA": "sig"})
	sum := sha256.Sum256(apk)
	hexDigest := hex.EncodeToString(sum[:])
	write(t, filepath.Join(wt, "app/build/app-release.apk"), string(apk))

	m, _, err := Declare([]byte("artifacts:\n  - { type: apk, name: qits-landing-kotlinapp, path: app/build/app-release.apk }\n"), nil, version, goVersion, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	env := map[string]string{
		EnvManifest: string(raw), "QITS_WORKTREE": wt, "QITS_DOMAIN": domain, "QITS_TOKEN": "step-token",
		"PATH": "/opt/android-sdk/build-tools/37.0.0:/usr/bin", "JAVA_HOME": "/opt/java",
	}
	getenv := func(k string) string { return env[k] }
	var stageOut, stageErr bytes.Buffer
	if code := StageMain(getenv, &stageOut, &stageErr); code != 0 {
		t.Fatalf("StageMain exit %d: %s", code, stageErr.String())
	}
	staged, ok := ParseStaged(stageOut.String())
	if !ok || staged.Files["a1.apk"] != hexDigest {
		t.Fatalf("staged: %+v (%s)", staged, stageOut.String())
	}
	stagedRaw, _ := json.Marshal(staged)
	env[EnvStaged] = string(stagedRaw)

	origBase, origCheck, origSigner := registryBase, checkRun, apksignerRun
	defer func() { registryBase, checkRun, apksignerRun = origBase, origCheck, origSigner }()
	checkRun = func(cenv []string, stdout, stderr io.Writer) (int, error) {
		m := map[string]string{}
		for _, kv := range cenv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return CheckMain(func(k string) string { return m[k] }, stdout, stderr), nil
	}
	var signerEnv []string
	signerOut, signerErr := []byte(apksignerOut), error(nil)
	apksignerRun = func(env []string, file string) ([]byte, error) {
		signerEnv = env
		return signerOut, signerErr
	}

	var stored bool
	var puts []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/artifacts/apk/qits-landing-kotlinapp/"+version {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodHead:
			if !stored {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"`+hexDigest+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, apk) || r.Header.Get("Authorization") != "Bearer step-token" {
				t.Errorf("the PUT carries other bytes or no token")
			}
			puts = append(puts, r.Header.Clone())
			stored = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"qits-landing-kotlinapp"}`))
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	registryBase = func(string) string { return srv.URL }

	run := func() (int, string, string) {
		var out, errOut bytes.Buffer
		code := PublishMain(getenv, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	// The version code falls back to the minutes since 2026-01-01 the
	// version names: 2026-12-08T15:00Z.
	code, out, errOut := run()
	if code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", code, out, errOut)
	}
	if s, ok := ParseSummary(out); !ok || len(s.Artifacts) != 1 || s.Artifacts[0].Outcome != OutcomePublished || s.Artifacts[0].Type != TypeApk {
		t.Fatalf("summary: %+v (%s)", s, out)
	}
	if len(puts) != 1 || puts[0].Get(HeaderApkVersionCode) != "491940" || puts[0].Get(HeaderApkCertificate) != apkCert ||
		puts[0].Get("Content-Type") != "application/vnd.android.package-archive" {
		t.Fatalf("the PUT's headers: %+v", puts)
	}
	if got := ParseStored(out); len(got) != 1 || got[0].Type != TypeApk || got[0].Digest != "sha256:"+hexDigest {
		t.Fatalf("no stored record: %+v", got)
	}
	for _, kv := range signerEnv {
		if strings.Contains(kv, "step-token") || strings.HasPrefix(kv, "QITS_") {
			t.Fatalf("apksigner ran with %s", kv)
		}
	}
	if !strings.Contains(strings.Join(signerEnv, "\n"), "PATH=/opt/android-sdk/build-tools/37.0.0:/usr/bin") ||
		!strings.Contains(strings.Join(signerEnv, "\n"), "JAVA_HOME=/opt/java") {
		t.Fatalf("apksigner's environment: %v", signerEnv)
	}

	// Present (HEAD 200, same bytes): not uploaded again, no apksigner.
	signerEnv = nil
	code, out, errOut = run()
	if s, _ := ParseSummary(out); code != 0 || len(puts) != 1 || signerEnv != nil || len(s.Artifacts) != 1 || s.Artifacts[0].Outcome != OutcomePresent {
		t.Fatalf("present: exit %d, %d PUTs: %s\n%s", code, len(puts), out, errOut)
	}

	// The archetype's versionCode wins over the fallback.
	stored = false
	env["QITS_APK_VERSION_CODE"] = "77"
	if code, out, errOut = run(); code != 0 || len(puts) != 2 || puts[1].Get(HeaderApkVersionCode) != "77" {
		t.Fatalf("the env's versionCode: exit %d: %s\n%s", code, out, errOut)
	}
	delete(env, "QITS_APK_VERSION_CODE")

	// An unsigned APK and a missing apksigner fail the publish, uploading nothing.
	for name, tc := range map[string]struct {
		out  string
		err  error
		want string
	}{
		"unsigned":         {out: "DOES NOT VERIFY\n", want: "not signed"},
		"apksigner absent": {err: errApksignerMissing, want: "apksigner is not on the step's PATH"},
		"no run":           {err: errors.New("boom"), want: "apksigner did not run"},
	} {
		stored = false
		signerOut, signerErr = []byte(tc.out), tc.err
		before := len(puts)
		if code, out, errOut = run(); code != 1 || len(puts) != before || !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: exit %d, %d PUTs: %s\n%s", name, code, len(puts)-before, out, errOut)
		}
	}
}

func TestCheckApkRefusesNoApk(t *testing.T) {
	a := Artifact{ID: "a1", Type: TypeApk}
	for name, b := range map[string][]byte{
		"empty":       nil,
		"no zip":      []byte("not a zip"),
		"no manifest": apkOf(t, map[string]string{"classes.dex": "x"}),
	} {
		if _, err := checkApk(a, map[string][]byte{"a1.apk": b}); err == nil {
			t.Errorf("%s: checked", name)
		}
	}
}

// An APK whose minSdk is 28 or more is verified by its v3 signature only, and
// apksigner then names the signer "V3.0 Signer:" (build-tools 37, qits-2397).
func TestParseApksignerCertsOfAV3OnlyVerification(t *testing.T) {
	out := "Verifies\nVerified using v2 scheme (APK Signature Scheme v2): false\n" +
		"Verified using v3 scheme (APK Signature Scheme v3): true\nNumber of signers: 1\n" +
		"V3.0 Signer: certificate DN: CN=test\n" +
		"V3.0 Signer: certificate SHA-256 digest: " + apkCert + "\n" +
		"V3.0 Signer: public key SHA-256 digest: c5feee16f4cc0f668ecc122f801c87ba715d36387d7a84f6d1fd4924526d6714\n"
	got, err := parseApksignerCerts([]byte(out))
	if err != nil || got != apkCert {
		t.Fatalf("parseApksignerCerts = %q, %v; want %q", got, err, apkCert)
	}
	two := out + "V3.0 Signer #2: certificate SHA-256 digest: " + apkCert + "\n"
	if _, err := parseApksignerCerts([]byte(two)); err == nil {
		t.Fatal("a second v3 signer was accepted")
	}
}
