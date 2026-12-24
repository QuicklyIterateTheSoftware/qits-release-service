package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apkversion"
)

// The apk store's publish headers (qits-artifacts-goservice internal/apk).
// Not X-Qits-*: the gate strips every such header of a caller.
const (
	HeaderApkVersionCode = "X-Artifacts-Apk-Version-Code"
	HeaderApkCertificate = "X-Artifacts-Apk-Certificate-Sha256"
)

// checkApk: the staged file is a zip that holds AndroidManifest.xml. Its
// content hash is its SHA-256, as the store's digest.
func checkApk(a Artifact, read map[string][]byte) (string, error) {
	apk := read[a.ID+".apk"]
	if len(apk) == 0 {
		return "", errors.New("the APK is empty")
	}
	entries, err := readZip(apk)
	if err != nil {
		return "", fmt.Errorf("the APK: %v", err)
	}
	if !slices.ContainsFunc(entries, func(e entry) bool { return e.name == "AndroidManifest.xml" && !e.dir }) {
		return "", errors.New("the APK holds no AndroidManifest.xml")
	}
	sum := sha256.Sum256(apk)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// apksignerRun runs `apksigner verify --print-certs file` with env as its
// whole environment and answers its combined output; a test replaces it.
var apksignerRun = func(env []string, file string) ([]byte, error) {
	bin := "apksigner"
	for _, kv := range env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			// Looked up on the step's PATH: the build-tools directory of
			// the tools image (ci-slot) is on it.
			bin = lookPath(p, "apksigner")
		}
	}
	if bin == "" {
		return nil, errApksignerMissing
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "verify", "--print-certs", file)
	cmd.Env = env
	return cmd.CombinedOutput()
}

var errApksignerMissing = errors.New("apksigner is not on the step's PATH (it comes with the Android build-tools of the tools image)")

// lookPath finds an executable name in the directories of path; "" for none.
func lookPath(path, name string) string {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		f := filepath.Join(dir, name)
		if info, err := os.Stat(f); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return f
		}
	}
	return ""
}

// apkCertificate is the SHA-256 of the certificate that signed the APK at
// file, as apksigner prints it. apksigner runs with the step's PATH and
// JAVA_HOME only: never the token.
func (r registry) apkCertificate(file string) (string, error) {
	env := []string{"PATH=" + r.env("PATH"), "LANG=C.UTF-8", "HOME=" + filepath.Dir(file)}
	if jh := r.env("JAVA_HOME"); jh != "" {
		env = append(env, "JAVA_HOME="+jh)
	}
	out, err := apksignerRun(env, file)
	if errors.Is(err, errApksignerMissing) {
		return "", err
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("apksigner does not verify the APK, so it is not signed (exit %d): %s", ee.ExitCode(), excerpt(out))
		}
		return "", fmt.Errorf("apksigner did not run: %v", err)
	}
	return parseApksignerCerts(out)
}

var (
	// apksigner names the signer "Signer #N" when it verified a v1 or v2
	// signature, and "V3.x Signer:" (or "V3.x Signer #N:") when it verified
	// only v3, as it does for an APK whose minSdk is 28 or more.
	signerDigest = regexp.MustCompile(`^(?:Signer #([0-9]+)|V3[.0-9]* Signer(?: #([0-9]+))?:) certificate SHA-256 digest:\s*(.*)$`)
	signerAny    = regexp.MustCompile(`^(?:Signer #([0-9]+) |V3[.0-9]* Signer #([0-9]+):)`)
)

// parseApksignerCerts reads `apksigner verify --print-certs` output: the
// one signer's "Signer #1 certificate SHA-256 digest:" line, as 64 lower
// case hex characters. No signer, another signer or a digest that is not
// one is an error: the store keeps one certificate per version.
func parseApksignerCerts(out []byte) (string, error) {
	var digest string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if m := signerAny.FindStringSubmatch(line); m != nil {
			if n := m[1] + m[2]; n != "1" {
				return "", fmt.Errorf("the APK has more than one signer (apksigner prints signer #%s); the store keeps one certificate", n)
			}
		}
		m := signerDigest.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if n := m[1] + m[2]; n != "" && n != "1" {
			return "", fmt.Errorf("the APK has more than one signer (apksigner prints signer #%s); the store keeps one certificate", n)
		}
		d := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(m[3]), ":", ""))
		if !digestRule.MatchString(d) {
			return "", fmt.Errorf("apksigner printed no SHA-256 digest for signer #1: %q", m[3])
		}
		if digest != "" && digest != d {
			return "", errors.New("apksigner printed two SHA-256 digests for signer #1")
		}
		digest = d
	}
	if digest == "" {
		return "", errors.New("apksigner printed no signer's \"certificate SHA-256 digest:\" line, so the APK is not signed")
	}
	return digest, nil
}

// publishApk publishes a signed APK to the apk store at the release's
// version: a version the store already holds (HEAD 200) is not uploaded
// again, as a daemon's. Other bytes there are adopted only when this
// release's own record says an earlier attempt stored them; never
// overwritten.
func (r registry) publishApk(a Artifact, m Manifest, files map[string][]byte, hash string, log io.Writer) (Published, error) {
	p := Published{ID: a.ID, Type: TypeApk, Name: a.Name, Version: m.Version}
	url := r.base + "/artifacts/apk/" + a.Name + "/" + m.Version
	present := func() (Published, error) {
		status, hdr, _, err := r.doWithHeaders(http.MethodHead, url, nil, "", nil)
		if err != nil {
			return p, err
		}
		if status != http.StatusOK {
			return p, storeError{fmt.Sprintf("HEAD %s answered %d", url, status)}
		}
		stored, ok := normalizeSha256(hdr.Get("ETag"))
		switch {
		case !ok:
			fmt.Fprintf(log, "qits-release: warning: apk %s@%s already exists and HEAD returned no comparable digest\n", a.Name, m.Version)
		case stored != hash:
			why, mine := r.earlier.storedBy(TypeApk, a.Name, m.Version, stored)
			if !mine {
				return p, fmt.Errorf("apk %s@%s already holds other bytes: store has %s, local is %s, and no earlier publish attempt of this release is on record as storing them; never overwritten", a.Name, m.Version, stored, hash)
			}
			fmt.Fprintf(log, "qits-release: apk %s@%s: the store holds %s from an earlier attempt of this release (%s); keeping those bytes\n", a.Name, m.Version, stored, why)
		default:
			// As a daemon's: on record even when the upload's answer was lost.
			r.recordStored(Stored{Type: TypeApk, Name: a.Name, Version: m.Version, Digest: hash})
		}
		p.Outcome = OutcomePresent
		fmt.Fprintf(log, "qits-release: apk %s %s is already in the store; not uploaded again\n", a.Name, m.Version)
		return p, nil
	}
	status, _, _, err := r.doWithHeaders(http.MethodHead, url, nil, "", nil)
	if err != nil {
		return p, err
	}
	switch status {
	case http.StatusOK:
		return present()
	case http.StatusNotFound:
	default:
		return p, storeError{fmt.Sprintf("HEAD %s answered %d; not deciding on an error", url, status)}
	}
	code, err := apkversion.Of(r.env, m.Version)
	if err != nil {
		return p, fmt.Errorf("no versionCode: %v", err)
	}
	dir, err := os.MkdirTemp(tmpDir, "qits-apk-")
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, a.Name+"-"+m.Version+".apk")
	if err := os.WriteFile(file, files[a.ID+".apk"], 0o600); err != nil {
		return p, err
	}
	cert, err := r.apkCertificate(file)
	if err != nil {
		return p, err
	}
	status, _, answer, err := r.doWithHeaders(http.MethodPut, url, files[a.ID+".apk"], "application/vnd.android.package-archive", map[string]string{
		HeaderApkVersionCode: strconv.FormatInt(code, 10),
		HeaderApkCertificate: cert,
	})
	if err != nil {
		return p, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		p.Outcome = OutcomePublished
		fmt.Fprintf(log, "qits-release: published apk %s %s (versionCode %d, certificate %s)\n", a.Name, m.Version, code, cert)
		r.recordStored(Stored{Type: TypeApk, Name: a.Name, Version: m.Version, Digest: hash})
		return p, nil
	case http.StatusConflict:
		// Stored between the HEAD and the PUT.
		return present()
	default:
		return p, fmt.Errorf("PUT %s answered %d: %s", url, status, excerpt(bytes.TrimSpace(answer)))
	}
}
