package contracts_test

import (
	"context"
	_ "embed"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// The provider states of the signing key's doors (qits-4180), as
// qits-landing-app's /system/signing-keys page and `qits signing-keys`
// read them. A generate makes the fixed keystore of testdata/, so its
// fingerprint and its export are the same on every run.
const (
	stateGeneratedKey = "a generated android signing key"
	stateNoKey        = "no signing key"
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
	}
}

// fixedKeys makes every generate make the fixed keystore.
func (s *states) fixedKeys() {
	ks, err := signingkeys.Canonical(fixedKeystore, fixedKeystorePassword)
	if err != nil {
		s.t.Fatal(err)
	}
	// The fixed bytes themselves, so an export answers them.
	ks.PKCS12 = fixedKeystore
	s.env.Deps.SigningKeys.Generate = func(string, time.Time) (signingkeys.Keystore, error) { return ks, nil }
}
