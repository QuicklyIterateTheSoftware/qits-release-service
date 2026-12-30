package contracts_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	_ "embed"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// The provider states of the signing key's doors (qits-4180, qits-6018), as
// qits-landing-app's /system/signing-keys page, `qits signing-keys`, and
// nodes-control read them. A generate makes the fixed keystore of testdata/
// (or deterministic Ed25519 daemon seeds), so fingerprints and exports are
// the same on every run.
const (
	stateGeneratedKey        = "a generated android signing key"
	stateNoKey               = "no signing key"
	stateNoDaemonKey         = "no daemon signing key"
	stateRotatedDaemonKey    = "a rotated daemon signing key"
)

// The fixed keystore: RSA 2048 (small for the tests), CN=qits,
// O=wohlben.eu, under the alias qits-release.
var (
	//go:embed testdata/android-signing-key.p12
	fixedKeystore []byte
	//go:embed testdata/android-signing-key.password
	fixedKeystorePassword string
)

func (s *states) signingKeyStates() map[string]func() params {
	return map[string]func() params{
		stateNoKey: func() params {
			s.fixedKeys()
			return params{}
		},
		stateGeneratedKey: func() params {
			s.fixedKeys()
			if _, err := s.env.Deps.SigningKeys.Create(context.Background(), person); err != nil {
				s.t.Fatal(err)
			}
			return params{}
		},
		stateNoDaemonKey: func() params {
			s.fixedKeys()
			return params{}
		},
		stateRotatedDaemonKey: func() params {
			s.fixedKeys()
			k1, err := s.env.Deps.SigningKeys.RotateDaemonKey(context.Background(), "system")
			if err != nil {
				s.t.Fatal(err)
			}
			k2, err := s.env.Deps.SigningKeys.RotateDaemonKey(context.Background(), person)
			if err != nil {
				s.t.Fatal(err)
			}
			return params{"activeFingerprint": k2.Fingerprint, "previousFingerprint": k1.Fingerprint}
		},
	}
}

// fixedKeys makes every generate make the fixed keystore and deterministic
// Ed25519 daemon signing keys.
func (s *states) fixedKeys() {
	ks, err := signingkeys.Canonical(fixedKeystore, fixedKeystorePassword)
	if err != nil {
		s.t.Fatal(err)
	}
	// The fixed bytes themselves, so an export answers them.
	ks.PKCS12 = fixedKeystore
	s.env.Deps.SigningKeys.Generate = func(string, time.Time) (signingkeys.Keystore, error) { return ks, nil }
	var seq byte
	s.env.Deps.SigningKeys.GenerateDaemon = func() (ed25519.PrivateKey, error) {
		seq++
		return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seq}, ed25519.SeedSize)), nil
	}
}
