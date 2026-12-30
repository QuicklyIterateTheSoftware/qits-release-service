package signingkeys

import (
	"bytes"
	"errors"
	"testing"
)

// The platform's Android key was sealed on 2026-12-19 under these texts. A rename of the kind must
// never change them (qits-5262): the stored key would no longer open, and phones accept updates only
// when signed with that one key.
func TestThePurposesAreTheTextsTheKeyWasSealedUnder(t *testing.T) {
	for got, want := range map[string]string{
		purposeKeystore:   "signing_key/android/keystore",
		purposePassword:   "signing_key/android/password",
		purposeDaemonSeed: "signing_key/daemon/seed",
		purposeCheck:      "sealing_check",
	} {
		if got != want {
			t.Errorf("purpose %q, want %q", got, want)
		}
	}
}

func TestAValueOpensUnderItsLowerCaseTextAndUnderTheUpperCaseOneOfQits4859(t *testing.T) {
	sealer, err := NewSealer(bytes.Repeat([]byte{7}, KeySize))
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Sealer: sealer}
	plain := []byte("pkcs12")
	for _, sealedUnder := range []string{
		"signing_key/android/keystore", // the platform's key, 2026-12-19
		"signing_key/ANDROID/keystore", // sealed by a release between qits-4859 and qits-5262
	} {
		sealed, err := sealer.Seal(sealedUnder, plain)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.open(purposeKeystore, sealed)
		if err != nil || !bytes.Equal(got, plain) {
			t.Errorf("sealed under %q: open = %q, %v", sealedUnder, got, err)
		}
	}
	// Another column's value still does not open: the fallback is per purpose.
	sealed, err := sealer.Seal("signing_key/android/password", plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.open(purposeKeystore, sealed); !errors.Is(err, ErrUnsealable) {
		t.Errorf("a password opened as the keystore: %v", err)
	}
}
