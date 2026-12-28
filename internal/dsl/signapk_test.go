package dsl

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The image has no Android build-tools in a test, so stand-ins record how
// the sign step calls zipalign and apksigner: the keystore file apksigner
// is handed (its place, mode and bytes), the password file, the alias and
// the schemes. Their verify prints the digest FAKE_DIGEST names.
const fakeZipalign = `#!/bin/bash
echo "$*" >> "$FAKE_SEEN/zipalign"
n=$#; in=${@:n-1:1}; out=${@:n:1}
cp -- "$in" "$out"
`

const fakeApksigner = `#!/bin/bash
env | grep -q '^QITS_ANDROID_KEYSTORE' && env | grep '^QITS_ANDROID_KEYSTORE' | grep -v '_FILE=' >> "$FAKE_SEEN/leaks"
case "$1" in
  sign)
    echo "$*" >> "$FAKE_SEEN/sign"
    shift
    while [ $# -gt 1 ]; do
      case "$1" in
        --ks) shift; stat -c '%a' "$1" > "$FAKE_SEEN/ks.mode"; cp -- "$1" "$FAKE_SEEN/ks.bytes"; echo "$1" > "$FAKE_SEEN/ks.path" ;;
        --ks-pass) shift; cat -- "${1#file:}" > "$FAKE_SEEN/ks.pass" ;;
        --out) shift; out=$1 ;;
      esac
      shift
    done
    { cat -- "$1"; echo signed; } > "$out"
    [ -z "${FAKE_PLANT:-}" ] || ln -sf -- "$FAKE_PLANT" "$FAKE_PLANT_AT"
    ;;
  verify)
    echo "$*" >> "$FAKE_SEEN/verify"
    n=$#; f=${@:n:1}
    grep -q signed "$f" || { echo "DOES NOT VERIFY"; exit 1; }
    echo "Verifies"
    echo "Verified using v1 scheme (JAR signing): false"
    echo "Verified using v2 scheme (APK Signature Scheme v2): ${FAKE_V2:-true}"
    echo "Verified using v3 scheme (APK Signature Scheme v3): ${FAKE_V3:-true}"
    echo "Number of signers: ${FAKE_SIGNERS:-1}"
    if [ -n "${FAKE_V3_NAMES:-}" ]; then
      echo "V3.0 Signer: certificate DN: CN=qits, O=example.org"
      echo "V3.0 Signer: certificate SHA-256 digest: $FAKE_DIGEST"
    else
      echo "Signer #1 certificate DN: CN=qits, O=example.org"
      echo "Signer #1 certificate SHA-256 digest: $FAKE_DIGEST"
    fi
    ;;
esac
`

const (
	storedFingerprint = "AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89"
	printedDigest     = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	apkPath           = "app/build/outputs/apk/release/app-release.apk"
)

type signRun struct {
	v                *volume
	seen, shm, tools string
	env              map[string]string
}

func newSignRun(t *testing.T) *signRun {
	t.Helper()
	v := newVolume(t, gitserver.New(t))
	sdk, seen := t.TempDir(), t.TempDir()
	tools := filepath.Join(sdk, "build-tools", "37.0.0")
	// An older build-tools beside it is never the one run.
	write(t, filepath.Join(sdk, "build-tools", "9.0.0", "apksigner"), "#!/bin/sh\necho old >> "+seen+"/old\nexit 9\n", 0o755)
	write(t, filepath.Join(tools, "zipalign"), fakeZipalign, 0o755)
	write(t, filepath.Join(tools, "apksigner"), fakeApksigner, 0o755)
	write(t, v.root+"/rel/1.0/"+apkPath, "unsigned apk\n", 0o644)
	shm := filepath.Join(t.TempDir(), "qits-exec.step-1-1")
	if err := os.MkdirAll(shm, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, shm+"/QITS_ANDROID_KEYSTORE_SECRET", base64.StdEncoding.EncodeToString([]byte("\x30\x82PKCS12 bytes\x00")), 0o400)
	write(t, shm+"/QITS_ANDROID_KEYSTORE_PASSWORD", "pa55-word_", 0o400)
	return &signRun{v: v, seen: seen, shm: shm, tools: tools, env: map[string]string{
		"PATH": "/usr/local/bin:/usr/bin:/bin", "ANDROID_HOME": sdk, "FAKE_SEEN": seen, "FAKE_DIGEST": printedDigest,
		"QITS_WORKTREE":                      "/workspace/rel/1.0",
		AndroidKeystoreEnv + "_FILE":         shm + "/QITS_ANDROID_KEYSTORE_SECRET",
		AndroidKeystorePasswordEnv + "_FILE": shm + "/QITS_ANDROID_KEYSTORE_PASSWORD",
		AndroidCertificateEnv:                storedFingerprint,
		SignApkPathsEnv:                      apkPath,
	}}
}

func (r *signRun) run() (string, int) { return r.v.run(SignApk(), r.env) }

func (r *signRun) seenFile(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.seen, name))
	return strings.TrimSpace(string(b))
}

// qits-4187: zipalign, then apksigner sign with the platform's keystore
// (decoded outside the worktree, 0600), its password from its file, the
// alias qits-release and schemes v2 and v3, then apksigner verify; the
// signed APK replaces the unsigned one, and every secret file is gone.
func TestTheSignStepSignsWithTheKeyFromItsSecretFiles(t *testing.T) {
	r := newSignRun(t)
	out, code := r.run()
	if code != 0 || !strings.Contains(out, "signed "+apkPath+" (certificate SHA-256 "+printedDigest+")") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// It aligns its own copy, never the worktree's file (qits-4252).
	if got := r.seenFile("zipalign"); !strings.HasPrefix(got, "-p -f 4 "+r.v.tmp) || !strings.Contains(got, "/1-unsigned.apk ") {
		t.Errorf("zipalign ran with %q", got)
	}
	sign := r.seenFile("sign")
	for _, arg := range []string{"--ks-type PKCS12", "--ks-key-alias qits-release", "--v2-signing-enabled true", "--v3-signing-enabled true", "--v4-signing-enabled false"} {
		if !strings.Contains(sign, arg) {
			t.Errorf("apksigner sign lacks %q: %s", arg, sign)
		}
	}
	if strings.Contains(sign, "pa55-word_") {
		t.Errorf("the password is on apksigner's command line: %s", sign)
	}
	ks := r.seenFile("ks.path")
	if !strings.HasPrefix(ks, r.shm+"/") || strings.HasPrefix(ks, r.v.root) {
		t.Errorf("the keystore was decoded to %s, not beside its secret file in %s", ks, r.shm)
	}
	if mode := r.seenFile("ks.mode"); mode != "600" {
		t.Errorf("the decoded keystore has mode %s, want 600", mode)
	}
	if b, _ := os.ReadFile(filepath.Join(r.seen, "ks.bytes")); string(b) != "\x30\x82PKCS12 bytes\x00" {
		t.Errorf("apksigner was handed the keystore %q", b)
	}
	if got := r.seenFile("ks.pass"); got != "pa55-word_" {
		t.Errorf("apksigner read the password %q", got)
	}
	if got := r.seenFile("verify"); !strings.Contains(got, "--print-certs") {
		t.Errorf("apksigner verify ran with %q", got)
	}
	if r.seenFile("old") != "" || r.seenFile("leaks") != "" {
		t.Errorf("an older apksigner ran (%q), or a tool saw a key variable (%q)", r.seenFile("old"), r.seenFile("leaks"))
	}
	if b, _ := os.ReadFile(r.v.root + "/rel/1.0/" + apkPath); string(b) != "unsigned apk\nsigned\n" {
		t.Errorf("the APK at the declared path is %q, not the signed one", b)
	}
	if left, _ := os.ReadDir(r.shm); len(left) != 0 {
		t.Errorf("the secret directory still holds %v", left)
	}
}

// The release fails when the signed APK carries another certificate than
// the stored key's, or lacks a scheme, and the unsigned APK stays; the
// secret files are removed whatever the outcome.
func TestTheSignStepRefusesAnotherCertificate(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"another certificate": {"FAKE_DIGEST": strings.Repeat("0", 64)},
		"no v3 signature":     {"FAKE_V3": "false"},
		"two signers":         {"FAKE_SIGNERS": "2"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSignRun(t)
			for k, v := range env {
				r.env[k] = v
			}
			out, code := r.run()
			if code == 0 || !strings.Contains(out, "qits-release: the signed "+apkPath) {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if b, _ := os.ReadFile(r.v.root + "/rel/1.0/" + apkPath); string(b) != "unsigned apk\n" {
				t.Errorf("a refused APK replaced the unsigned one: %q", b)
			}
			if left, _ := os.ReadDir(r.shm); len(left) != 0 {
				t.Errorf("the secret directory still holds %v", left)
			}
		})
	}
}

// The key never comes as a variable, a path never leaves the worktree, a
// planted link is refused, and an APK the publish steps did not leave
// fails the step.
func TestTheSignStepRefusesWhatItDoesNotTake(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		link bool
		want string
	}{
		"the key as a variable": {env: map[string]string{AndroidKeystoreEnv: "a2V5"}, want: "reached this step as a variable"},
		"no keystore file":      {env: map[string]string{AndroidKeystoreEnv + "_FILE": ""}, want: "no keystore file"},
		"no fingerprint":        {env: map[string]string{AndroidCertificateEnv: ""}, want: "is not a certificate fingerprint"},
		"no APK":                {env: map[string]string{SignApkPathsEnv: ""}, want: "told no APK to sign"},
		"a path out":            {env: map[string]string{SignApkPathsEnv: "../x.apk"}, want: "is not a path in the worktree"},
		"an absolute path":      {env: map[string]string{SignApkPathsEnv: "/etc/x.apk"}, want: "is not a path in the worktree"},
		"a missing APK":         {env: map[string]string{SignApkPathsEnv: "app/other.apk"}, want: "app/other.apk is not there"},
		"a planted link":        {link: true, want: "is a link"},
		"a planted parent link": {link: true, want: "lies in one"},
		"a planted worktree":    {link: true, want: "reached through a link"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSignRun(t)
			for k, v := range c.env {
				r.env[k] = v
			}
			switch {
			case name == "a planted parent link":
				// qits-4249: in the preparer, a directory of the APK's path
				// linked into another request's directory.
				other := t.TempDir()
				write(t, other+"/release/app-release.apk", "another request's apk\n", 0o644)
				p := r.v.root + "/rel/1.0/app/build/outputs/apk"
				if err := os.RemoveAll(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, p); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if b, _ := os.ReadFile(other + "/release/app-release.apk"); string(b) != "another request's apk\n" {
						t.Errorf("the other request's APK was written: %q", b)
					}
				}()
			case name == "a planted worktree":
				other := t.TempDir()
				if err := os.Rename(r.v.root+"/rel/1.0", other+"/wt"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other+"/wt", r.v.root+"/rel/1.0"); err != nil {
					t.Fatal(err)
				}
			case c.link:
				p := r.v.root + "/rel/1.0/" + apkPath
				_ = os.Remove(p)
				if err := os.Symlink(r.shm+"/QITS_ANDROID_KEYSTORE_PASSWORD", p); err != nil {
					t.Fatal(err)
				}
			}
			out, code := r.run()
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("(%d), want %q:\n%s", code, c.want, out)
			}
			if r.seenFile("sign") != "" {
				t.Errorf("apksigner signed: %s", r.seenFile("sign"))
			}
		})
	}
}

// build-tools 37 verifies an APK of minSdk 28 or more by v3 only: it reports
// v2 false and names the signer "V3.0 Signer:". That APK is signed.
func TestTheSignStepTakesAV3OnlyVerification(t *testing.T) {
	r := newSignRun(t)
	r.env["FAKE_V2"] = "false"
	r.env["FAKE_V3_NAMES"] = "1"
	out, code := r.run()
	if code != 0 || !strings.Contains(out, "qits-release: signed "+apkPath) {
		t.Fatalf("(%d):\n%s", code, out)
	}
}
