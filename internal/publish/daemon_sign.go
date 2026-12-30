package publish

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// EnvDaemonSigningKey is the secret holding the active Ed25519 daemon
// release-signing key's 32-byte seed in standard base64, handed to
// publish-artifacts only as a 0400 secret file (QITS_DAEMON_SIGNING_KEY_FILE)
// when the release manifest declares at least one signable Linux daemon.
const EnvDaemonSigningKey = dsl.DaemonSigningKeyEnv

// signableDaemonRule matches multi-arch Linux daemon artifacts whose binaries
// are signed with Ed25519 and published alongside a detached .sig file.
var signableDaemonRule = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)-linux-(amd64|arm64)$`)

// SignableDaemon reports whether a daemon artifact name requires Ed25519
// release signing, returning its component name and target architecture.
func SignableDaemon(name string) (component, arch string, ok bool) {
	m := signableDaemonRule.FindStringSubmatch(name)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// HasSignableDaemon reports whether m declares at least one signable daemon
// artifact (*-linux-{amd64,arm64}).
func HasSignableDaemon(m Manifest) bool {
	for _, a := range m.Artifacts {
		if a.Type == TypeDaemon {
			if _, _, ok := SignableDaemon(a.Name); ok {
				return true
			}
		}
	}
	return false
}

// DaemonSigningPayload builds the canonical payload signed for a daemon binary,
// matching public-ingress-goservice/internal/signing.Payload:
//
//	<sha256-hex>\n<version>\n<arch>\n<component>\n
func DaemonSigningPayload(sha256Hex, version, arch, component string) []byte {
	digest := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(sha256Hex), "sha256:"))
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%s\n", digest, version, arch, component))
}

func parseDaemonSigningKey(raw string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvDaemonSigningKey, err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("invalid %s: got %d seed bytes, want %d", EnvDaemonSigningKey, len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func (r registry) publishDaemonSig(a Artifact, version, digest, arch, component string, log io.Writer) error {
	if len(r.daemonSigningKey) != ed25519.PrivateKeySize {
		return fmt.Errorf("daemon %s requires signing but no daemon signing key is available", a.Name)
	}
	payload := DaemonSigningPayload(digest, version, arch, component)
	sig := ed25519.Sign(r.daemonSigningKey, payload)
	sigBody := []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
	sigURL := r.base + "/artifacts/daemons/" + a.Name + ".sig/" + version
	status, _, answer, err := r.doWithHeaders(http.MethodPut, sigURL, sigBody, "text/plain", nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		fmt.Fprintf(log, "qits-release: published daemon signature %s.sig %s\n", a.Name, version)
		return nil
	case http.StatusConflict:
		gStatus, held, gerr := r.do(http.MethodGet, sigURL, nil, "", nil)
		if gerr != nil {
			return gerr
		}
		if gStatus != http.StatusOK {
			return storeError{fmt.Sprintf("GET %s answered %d", sigURL, gStatus)}
		}
		storedSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(held)))
		if err != nil || len(storedSig) != ed25519.SignatureSize {
			return errors.New("stored daemon signature " + a.Name + ".sig@" + version + " is not a valid base64 Ed25519 signature")
		}
		pub := r.daemonSigningKey.Public().(ed25519.PublicKey)
		if !ed25519.Verify(pub, payload, storedSig) {
			return fmt.Errorf("stored daemon signature %s.sig@%s does not verify for %s under the active signing key", a.Name, version, digest)
		}
		fmt.Fprintf(log, "qits-release: daemon signature %s.sig@%s already present and valid; adopting\n", a.Name, version)
		return nil
	default:
		return fmt.Errorf("PUT %s answered %d: %s", sigURL, status, excerpt(answer))
	}
}
