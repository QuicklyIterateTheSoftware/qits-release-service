package signingkeys

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const purposeDaemonSeed = "signing_key/daemon/seed"

// ErrActiveKey: the currently active daemon signing key cannot be retired;
// rotate to a new key first.
var ErrActiveKey = errors.New("cannot retire the active daemon signing key; rotate to a new key first")

// DaemonKey is one Ed25519 daemon release-signing public key.
type DaemonKey = apigen.DaemonSigningKeyDto

// DaemonKeys is the non-retired trusted set of daemon signing public keys.
type DaemonKeys = apigen.DaemonSigningKeysDto

// DaemonFingerprint is the 64-character lowercase hex SHA-256 of the 32-byte
// raw Ed25519 public key.
func DaemonFingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

func (s *Service) generateDaemonKey() (ed25519.PrivateKey, error) {
	if s.GenerateDaemon != nil {
		return s.GenerateDaemon()
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return priv, err
}

// ListDaemonKeys returns all non-retired Ed25519 daemon signing public keys,
// active key first, then remaining trusted keys newest-first. Works without a
// sealing key.
func (s *Service) ListDaemonKeys(ctx context.Context) (DaemonKeys, error) {
	rows, err := store.Open(s.DB).ListDaemonSigningKeys(ctx)
	if err != nil {
		return DaemonKeys{}, err
	}
	keys := make([]DaemonKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, daemonView(row))
	}
	return DaemonKeys{Keys: keys}, nil
}

// EnsureDaemonKey idempotently generates and stores an initial active Ed25519
// daemon signing key if no active key exists. Safe under concurrent startups
// via the daemon_signing_key_one_active partial unique index.
func (s *Service) EnsureDaemonKey(ctx context.Context, by string) (DaemonKey, bool, error) {
	if s.Sealer == nil {
		return DaemonKey{}, false, ErrSealingKeyMissing
	}
	if existing, err := store.Open(s.DB).ActiveDaemonSigningKey(ctx); err == nil {
		return daemonView(existing), false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return DaemonKey{}, false, err
	}
	priv, err := s.generateDaemonKey()
	if err != nil {
		return DaemonKey{}, false, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	fp := DaemonFingerprint(pub)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	at := s.now().UTC().Truncate(time.Microsecond)

	check, err := s.Sealer.Seal(purposeCheck, checkValue)
	if err != nil {
		return DaemonKey{}, false, err
	}
	seedSealed, err := s.Sealer.Seal(purposeDaemonSeed, priv.Seed())
	if err != nil {
		return DaemonKey{}, false, err
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return DaemonKey{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	b64 := base64.StdEncoding.EncodeToString
	if err := q.InsertSealingCheck(ctx, store.InsertSealingCheckParams{CheckSealedBase64: b64(check), CreatedAt: at}); err != nil {
		return DaemonKey{}, false, err
	}
	storedCheck, err := q.SealingCheck(ctx)
	if err != nil {
		return DaemonKey{}, false, err
	}
	if plain, err := s.open(purposeCheck, storedCheck); err != nil || !bytes.Equal(plain, checkValue) {
		return DaemonKey{}, false, errors.New("the stored sealing check does not open under QITS_RELEASE_SEALING_KEY; nothing was stored")
	}
	n, err := q.InsertDaemonSigningKeyIfNoActive(ctx, store.InsertDaemonSigningKeyIfNoActiveParams{
		Fingerprint:      fp,
		PublicKey:        pubB64,
		SeedSealedBase64: b64(seedSealed),
		CreatedAt:        at,
		CreatedBy:        by,
	})
	if err != nil {
		return DaemonKey{}, false, err
	}
	if n == 0 {
		existing, err := q.ActiveDaemonSigningKey(ctx)
		if err != nil {
			return DaemonKey{}, false, err
		}
		return daemonView(existing), false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return DaemonKey{}, false, err
	}
	k := DaemonKey{Fingerprint: fp, PublicKey: pubB64, Active: true, CreatedAt: at, CreatedBy: by}
	if s.Events != nil {
		_ = s.Events.Publish(ctx, events.NameSigningKeyCreated, at, events.SigningKeyCreated{
			Kind: "daemon", CertificateSha256: fp, Source: "generated", CreatedBy: by,
		})
	}
	return k, true, nil
}

// RotateDaemonKey generates a new active Ed25519 daemon signing key, atomically
// demoting any previous active key to verify-only (trusted until retired).
func (s *Service) RotateDaemonKey(ctx context.Context, by string) (DaemonKey, error) {
	if s.Sealer == nil {
		return DaemonKey{}, ErrSealingKeyMissing
	}
	priv, err := s.generateDaemonKey()
	if err != nil {
		return DaemonKey{}, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	fp := DaemonFingerprint(pub)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	at := s.now().UTC().Truncate(time.Microsecond)

	check, err := s.Sealer.Seal(purposeCheck, checkValue)
	if err != nil {
		return DaemonKey{}, err
	}
	seedSealed, err := s.Sealer.Seal(purposeDaemonSeed, priv.Seed())
	if err != nil {
		return DaemonKey{}, err
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return DaemonKey{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	b64 := base64.StdEncoding.EncodeToString
	if err := q.InsertSealingCheck(ctx, store.InsertSealingCheckParams{CheckSealedBase64: b64(check), CreatedAt: at}); err != nil {
		return DaemonKey{}, err
	}
	storedCheck, err := q.SealingCheck(ctx)
	if err != nil {
		return DaemonKey{}, err
	}
	if plain, err := s.open(purposeCheck, storedCheck); err != nil || !bytes.Equal(plain, checkValue) {
		return DaemonKey{}, errors.New("the stored sealing check does not open under QITS_RELEASE_SEALING_KEY; nothing was stored")
	}
	if err := q.DeactivateDaemonSigningKeys(ctx); err != nil {
		return DaemonKey{}, err
	}
	if err := q.InsertDaemonSigningKey(ctx, store.InsertDaemonSigningKeyParams{
		Fingerprint:      fp,
		PublicKey:        pubB64,
		SeedSealedBase64: b64(seedSealed),
		Active:           true,
		CreatedAt:        at,
		CreatedBy:        by,
	}); err != nil {
		return DaemonKey{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DaemonKey{}, err
	}
	k := DaemonKey{Fingerprint: fp, PublicKey: pubB64, Active: true, CreatedAt: at, CreatedBy: by}
	if s.Events != nil {
		_ = s.Events.Publish(ctx, events.NameSigningKeyCreated, at, events.SigningKeyCreated{
			Kind: "daemon", CertificateSha256: fp, Source: "generated", CreatedBy: by,
		})
	}
	return k, nil
}

// RetireDaemonKey marks a non-active daemon signing key retired, removing it
// from the trusted public keys list. Refuses to retire the active key
// (ErrActiveKey), and returns ErrNoKey if unknown or already retired.
func (s *Service) RetireDaemonKey(ctx context.Context, fingerprint string) error {
	fp := strings.ToLower(strings.TrimSpace(fingerprint))
	at := s.now().UTC().Truncate(time.Microsecond)
	q := store.Open(s.DB)
	n, err := q.RetireDaemonSigningKey(ctx, store.RetireDaemonSigningKeyParams{
		Fingerprint: fp,
		RetiredAt:   &at,
	})
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	row, err := q.DaemonSigningKeyByFingerprint(ctx, fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoKey
	}
	if err != nil {
		return err
	}
	if row.Active {
		return ErrActiveKey
	}
	return ErrNoKey
}

// UnsealDaemonKey returns the active Ed25519 daemon signing private key and its
// fingerprint. Never exposed via any HTTP API.
func (s *Service) UnsealDaemonKey(ctx context.Context) (ed25519.PrivateKey, string, error) {
	if s.Sealer == nil {
		return nil, "", ErrSealingKeyMissing
	}
	row, err := store.Open(s.DB).ActiveDaemonSigningKey(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNoKey
	}
	if err != nil {
		return nil, "", err
	}
	seed, err := s.open(purposeDaemonSeed, row.SeedSealed)
	if err != nil {
		return nil, "", err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, "", fmt.Errorf("stored daemon signing seed has %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), row.Fingerprint, nil
}

func daemonView(row store.DaemonSigningKey) DaemonKey {
	return DaemonKey{
		Fingerprint: row.Fingerprint,
		PublicKey:   row.PublicKey,
		Active:      row.Active,
		CreatedAt:   row.CreatedAt,
		CreatedBy:   row.CreatedBy,
	}
}
