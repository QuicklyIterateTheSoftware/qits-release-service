package signingkeys_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func deterministicDaemonGenerator() func() (ed25519.PrivateKey, error) {
	var n byte
	return func() (ed25519.PrivateKey, error) {
		n++
		seed := bytes.Repeat([]byte{n}, ed25519.SeedSize)
		return ed25519.NewKeyFromSeed(seed), nil
	}
}

func TestDaemonSigningKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	sealer, err := signingkeys.NewSealer(bytes.Repeat([]byte{9}, signingkeys.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	pub := &published{}
	s := &signingkeys.Service{
		DB:             pool,
		Sealer:         sealer,
		Events:         pub,
		Now:            func() time.Time { return now },
		GenerateDaemon: deterministicDaemonGenerator(),
	}

	// Empty initially.
	list, err := s.ListDaemonKeys(ctx)
	if err != nil || len(list.Keys) != 0 {
		t.Fatalf("empty list: %+v, %v", list, err)
	}
	if _, _, err := s.UnsealDaemonKey(ctx); !errors.Is(err, signingkeys.ErrNoKey) {
		t.Fatalf("unseal before bootstrap: %v", err)
	}

	// Auto-bootstrap creates one active key and is idempotent.
	k1, created, err := s.EnsureDaemonKey(ctx, "system")
	if err != nil || !created || !k1.Active || k1.CreatedBy != "system" || len(k1.Fingerprint) != 64 || len(k1.PublicKey) != 44 {
		t.Fatalf("ensure 1: %+v created=%v err=%v", k1, created, err)
	}
	k1Again, createdAgain, err := s.EnsureDaemonKey(ctx, "system")
	if err != nil || createdAgain || k1Again.Fingerprint != k1.Fingerprint {
		t.Fatalf("ensure 2: %+v created=%v err=%v", k1Again, createdAgain, err)
	}
	if len(pub.got) != 1 || pub.got[0] != events.NameSigningKeyCreated {
		t.Fatalf("events after ensure: %+v", pub.got)
	}
	if ev := pub.body[0].(events.SigningKeyCreated); ev.Kind != "daemon" || ev.CertificateSha256 != k1.Fingerprint || ev.CreatedBy != "system" {
		t.Fatalf("event payload: %+v", ev)
	}

	// Unseal returns the active key and matches public key + fingerprint.
	priv1, fp1, err := s.UnsealDaemonKey(ctx)
	if err != nil || fp1 != k1.Fingerprint {
		t.Fatalf("unseal 1: fp=%s err=%v", fp1, err)
	}
	if gotPub := base64.StdEncoding.EncodeToString(priv1.Public().(ed25519.PublicKey)); gotPub != k1.PublicKey {
		t.Fatalf("public key mismatch: %s vs %s", gotPub, k1.PublicKey)
	}

	// Rotate demotes k1 to verify-only and activates k2.
	now = now.Add(time.Minute)
	k2, err := s.RotateDaemonKey(ctx, "alice")
	if err != nil || !k2.Active || k2.CreatedBy != "alice" || k2.Fingerprint == k1.Fingerprint {
		t.Fatalf("rotate: %+v err=%v", k2, err)
	}
	list, err = s.ListDaemonKeys(ctx)
	if err != nil || len(list.Keys) != 2 {
		t.Fatalf("list after rotate: %+v err=%v", list, err)
	}
	if list.Keys[0].Fingerprint != k2.Fingerprint || !list.Keys[0].Active {
		t.Fatalf("first key should be active k2: %+v", list.Keys[0])
	}
	if list.Keys[1].Fingerprint != k1.Fingerprint || list.Keys[1].Active {
		t.Fatalf("second key should be non-active k1: %+v", list.Keys[1])
	}
	priv2, fp2, err := s.UnsealDaemonKey(ctx)
	if err != nil || fp2 != k2.Fingerprint || bytes.Equal(priv2.Seed(), priv1.Seed()) {
		t.Fatalf("unseal 2: fp=%s err=%v", fp2, err)
	}

	// Retiring the active key is refused with ErrActiveKey.
	if err := s.RetireDaemonKey(ctx, k2.Fingerprint); !errors.Is(err, signingkeys.ErrActiveKey) {
		t.Fatalf("retire active: %v", err)
	}
	// Retiring the non-active key removes it from ListDaemonKeys.
	if err := s.RetireDaemonKey(ctx, k1.Fingerprint); err != nil {
		t.Fatalf("retire k1: %v", err)
	}
	if err := s.RetireDaemonKey(ctx, k1.Fingerprint); !errors.Is(err, signingkeys.ErrNoKey) {
		t.Fatalf("retire k1 twice: %v", err)
	}
	if err := s.RetireDaemonKey(ctx, "0000"); !errors.Is(err, signingkeys.ErrNoKey) {
		t.Fatalf("retire unknown: %v", err)
	}
	list, err = s.ListDaemonKeys(ctx)
	if err != nil || len(list.Keys) != 1 || list.Keys[0].Fingerprint != k2.Fingerprint {
		t.Fatalf("list after retire: %+v err=%v", list, err)
	}

	// Without sealing key: ListDaemonKeys still works; Ensure/Rotate/Unseal return ErrSealingKeyMissing.
	s.Sealer = nil
	if list, err := s.ListDaemonKeys(ctx); err != nil || len(list.Keys) != 1 {
		t.Fatalf("list without sealer: %+v err=%v", list, err)
	}
	if _, _, err := s.EnsureDaemonKey(ctx, "system"); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Fatalf("ensure without sealer: %v", err)
	}
	if _, err := s.RotateDaemonKey(ctx, "alice"); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Fatalf("rotate without sealer: %v", err)
	}
	if _, _, err := s.UnsealDaemonKey(ctx); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Fatalf("unseal without sealer: %v", err)
	}

	// Wrong sealing key cannot unseal.
	wrong, _ := signingkeys.NewSealer(bytes.Repeat([]byte{8}, signingkeys.KeySize))
	s.Sealer = wrong
	if _, _, err := s.UnsealDaemonKey(ctx); !errors.Is(err, signingkeys.ErrUnsealable) {
		t.Fatalf("unseal with wrong sealer: %v", err)
	}
}
