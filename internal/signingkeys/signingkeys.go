// Package signingkeys keeps the platform's Android signing key (qits-4180,
// epic qits-2397): one key, generated once or imported, sealed at rest under
// the sealing key, exported only to an admin who names its fingerprint, and
// unsealed for the release's sign step.
//
// The sealing key (QITS_RELEASE_SEALING_KEY) is a qits-deployments secret
// setting: it lives in another database than the sealed key, so a dump of
// this service's database opens nothing. Without it the service starts, and
// every door that needs it answers ErrSealingKeyMissing. A sealing key that
// does not open the stored check value stops the start (CheckSealing); the
// stored key is never overwritten.
package signingkeys

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The purposes each sealed value is bound to. A stored value opens only under the text it was sealed
// with, so these stay as they are whatever the document calls the kind: written out, never built from
// an enum. The platform's key was sealed on 2026-12-19 under the lower-case texts (qits-5262).
const (
	purposeKeystore = "signing_key/android/keystore"
	purposePassword = "signing_key/android/password"
	purposeCheck    = "sealing_check"
)

// legacyPurposes are texts a value may have been sealed under by the releases between qits-4859 and
// qits-5262, which wrote the kind in upper case. open tries them after the purpose itself, so a key
// generated or imported in that window on another installation opens too. Nothing seals under them.
var legacyPurposes = map[string]string{
	purposeKeystore: "signing_key/ANDROID/keystore",
	purposePassword: "signing_key/ANDROID/password",
}

// checkValue is what the check value seals.
var checkValue = []byte("qits-release sealing check")

// The refusals.
var (
	// ErrSealingKeyMissing: QITS_RELEASE_SEALING_KEY is not set.
	ErrSealingKeyMissing = errors.New("no sealing key is set (QITS_RELEASE_SEALING_KEY)")
	// ErrNoKey: no key of the kind is stored.
	ErrNoKey = errors.New("no signing key is stored")
	// ErrConfirmMismatch: an export's confirm is not the key's fingerprint.
	ErrConfirmMismatch = errors.New("confirm is not the stored key's certificateSha256")
)

// ExistsError: a key is stored already, and none is ever replaced.
type ExistsError struct{ Stored string }

func (e *ExistsError) Error() string {
	return "a signing key is stored already (" + e.Stored + "); it is never replaced"
}

// DiffersError: an imported key is not the stored one.
type DiffersError struct{ Stored, Offered string }

func (e *DiffersError) Error() string {
	return "the stored signing key is " + e.Stored + ", the offered one " + e.Offered + "; a signing key is never replaced"
}

// Publisher sends an event. *events.Publisher is one.
type Publisher interface {
	Publish(ctx context.Context, name string, at time.Time, payload any) error
}

// Service keeps the signing key.
type Service struct {
	DB *db.Pool
	// Sealer seals under QITS_RELEASE_SEALING_KEY; nil when it is not set.
	Sealer *Sealer
	Events Publisher
	// Domain is QITS_DOMAIN, the O= of a generated key's subject.
	Domain string
	// Now is the clock; nil: time.Now.
	Now func() time.Time
	// Generate makes a new key; nil: Generate with KeyBits. Tests make
	// smaller or fixed ones.
	Generate func(domain string, now time.Time) (Keystore, error)
	// GenerateDaemon makes a new Ed25519 daemon signing key; nil uses crypto/rand.
	// Tests supply deterministic keys.
	GenerateDaemon func() (ed25519.PrivateKey, error)
}

// Key is what is shown of a stored key: never the key itself.
type Key = apigen.SigningKeyDto

// Export is the key handed to an admin: the PKCS#12 keystore (base64), its
// password, the key's alias and its fingerprint.
type Export = apigen.SigningKeyExportDto

// CheckSealing refuses a sealing key that does not open the stored check
// value. Without a sealing key, or without a check value (no key was ever
// stored), it passes.
func (s *Service) CheckSealing(ctx context.Context) error {
	if s.Sealer == nil {
		return nil
	}
	sealed, err := store.Open(s.DB).SealingCheck(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.open(purposeCheck, sealed); err != nil {
		return errors.New("QITS_RELEASE_SEALING_KEY does not open the stored sealing check: it is not the sealing key " +
			"the stored signing key was sealed under, and with it that key cannot be read. Set the sealing key that " +
			"sealed it (the bootstrap keeps it in .qits-bootstrap.env as RELEASE_SEALING_KEY); nothing was overwritten")
	}
	return nil
}

// Get is the stored key, or ErrNoKey. It needs no sealing key.
func (s *Service) Get(ctx context.Context) (Key, error) {
	row, err := s.row(ctx)
	if err != nil {
		return Key{}, err
	}
	return view(row), nil
}

// Create generates the key, unless one is stored (ExistsError).
func (s *Service) Create(ctx context.Context, by string) (Key, error) {
	if s.Sealer == nil {
		return Key{}, ErrSealingKeyMissing
	}
	if row, err := s.row(ctx); err == nil {
		return Key{}, &ExistsError{Stored: row.CertificateSha256}
	} else if !errors.Is(err, ErrNoKey) {
		return Key{}, err
	}
	generate := s.Generate
	if generate == nil {
		generate = func(domain string, now time.Time) (Keystore, error) { return Generate(domain, KeyBits, now) }
	}
	ks, err := generate(s.Domain, s.now())
	if err != nil {
		return Key{}, err
	}
	k, stored, err := s.store(ctx, ks, apigen.SigningKeyDtoSourceGenerated.String(), by)
	if err != nil {
		return Key{}, err
	}
	if !stored {
		return Key{}, &ExistsError{Stored: k.CertificateSha256}
	}
	return k, nil
}

// Import stores the keystore's key, opened with password, unless one is
// stored. created says it was stored; the same key again is no change, and
// another is a DiffersError. A keystore that does not open, or holds other
// than one private key and its certificate, is ErrInvalidKeystore.
func (s *Service) Import(ctx context.Context, keystore []byte, password, by string) (k Key, created bool, err error) {
	if s.Sealer == nil {
		return Key{}, false, ErrSealingKeyMissing
	}
	ks, err := Canonical(keystore, password)
	if err != nil {
		return Key{}, false, err
	}
	same := func(row store.SigningKey) (Key, bool, error) {
		if row.CertificateSha256 != ks.Fingerprint {
			return Key{}, false, &DiffersError{Stored: row.CertificateSha256, Offered: ks.Fingerprint}
		}
		return view(row), false, nil
	}
	if row, err := s.row(ctx); err == nil {
		return same(row)
	} else if !errors.Is(err, ErrNoKey) {
		return Key{}, false, err
	}
	k, stored, err := s.store(ctx, ks, apigen.SigningKeyDtoSourceImported.String(), by)
	if err != nil || stored {
		return k, stored, err
	}
	// Another import or generate stored one meanwhile.
	row, err := s.row(ctx)
	if err != nil {
		return Key{}, false, err
	}
	return same(row)
}

// Export unseals the key for an admin who confirms its fingerprint, and
// records the export as SigningKeyExported naming by. It may be done again:
// a one-time download is a trap. An export whose record cannot be written
// is refused.
func (s *Service) Export(ctx context.Context, confirm, by string) (Export, error) {
	if s.Sealer == nil {
		return Export{}, ErrSealingKeyMissing
	}
	row, err := s.row(ctx)
	if err != nil {
		return Export{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(confirm), row.CertificateSha256) {
		return Export{}, ErrConfirmMismatch
	}
	keystore, password, err := s.unseal(row)
	if err != nil {
		return Export{}, err
	}
	at := s.now()
	if s.Events != nil {
		if err := s.Events.Publish(ctx, events.NameSigningKeyExported, at, events.SigningKeyExported{
			Kind: row.Kind, CertificateSha256: row.CertificateSha256, ExportedBy: by, ExportedAt: events.Instant(at),
		}); err != nil {
			return Export{}, fmt.Errorf("the export could not be recorded: %w", err)
		}
	}
	return Export{Keystore: base64.StdEncoding.EncodeToString(keystore), Password: password, Alias: enum.Of(apigen.ParseSigningKeyExportDtoAlias, apigen.SigningKeyExportDtoAliasQitsRelease.String()),
		CertificateSha256: row.CertificateSha256}, nil
}

// Unseal is the stored key for the release's sign step: the PKCS#12
// keystore, its password and its certificate's fingerprint.
// ErrSealingKeyMissing without a sealing key, ErrNoKey without a key.
func (s *Service) Unseal(ctx context.Context) (keystore []byte, password string, fingerprint string, err error) {
	if s.Sealer == nil {
		return nil, "", "", ErrSealingKeyMissing
	}
	row, err := s.row(ctx)
	if err != nil {
		return nil, "", "", err
	}
	keystore, password, err = s.unseal(row)
	if err != nil {
		return nil, "", "", err
	}
	return keystore, password, row.CertificateSha256, nil
}

func (s *Service) unseal(row store.SigningKey) ([]byte, string, error) {
	keystore, err := s.open(purposeKeystore, row.KeystoreSealed)
	if err != nil {
		return nil, "", err
	}
	password, err := s.open(purposePassword, row.PasswordSealed)
	if err != nil {
		return nil, "", err
	}
	return keystore, string(password), nil
}

func (s *Service) open(purpose string, sealed []byte) ([]byte, error) {
	plain, err := s.Sealer.Open(purpose, sealed)
	if errors.Is(err, ErrUnsealable) {
		if legacy, ok := legacyPurposes[purpose]; ok {
			return s.Sealer.Open(legacy, sealed)
		}
	}
	return plain, err
}

func (s *Service) row(ctx context.Context) (store.SigningKey, error) {
	row, err := store.Open(s.DB).SigningKey(ctx, apigen.SigningKeyDtoKindAndroid.String())
	if errors.Is(err, pgx.ErrNoRows) {
		return store.SigningKey{}, ErrNoKey
	}
	return row, err
}

// store seals and stores ks, with the check value when there is none yet,
// in one transaction. stored is false when a key was there already. The
// check value it finds must open under this sealing key: a key sealed under
// another could never be read beside it.
func (s *Service) store(ctx context.Context, ks Keystore, source, by string) (k Key, stored bool, err error) {
	at := s.now().UTC().Truncate(time.Microsecond)
	check, err := s.Sealer.Seal(purposeCheck, checkValue)
	if err != nil {
		return Key{}, false, err
	}
	keystore, err := s.Sealer.Seal(purposeKeystore, ks.PKCS12)
	if err != nil {
		return Key{}, false, err
	}
	password, err := s.Sealer.Seal(purposePassword, []byte(ks.Password))
	if err != nil {
		return Key{}, false, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Key{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	b64 := base64.StdEncoding.EncodeToString
	if err := q.InsertSealingCheck(ctx, store.InsertSealingCheckParams{CheckSealedBase64: b64(check), CreatedAt: at}); err != nil {
		return Key{}, false, err
	}
	storedCheck, err := q.SealingCheck(ctx)
	if err != nil {
		return Key{}, false, err
	}
	if plain, err := s.open(purposeCheck, storedCheck); err != nil || !bytes.Equal(plain, checkValue) {
		return Key{}, false, errors.New("the stored sealing check does not open under QITS_RELEASE_SEALING_KEY; nothing was stored")
	}
	row := store.InsertSigningKeyParams{Kind: apigen.SigningKeyDtoKindAndroid.String(), KeystoreSealedBase64: b64(keystore), PasswordSealedBase64: b64(password),
		CertificateSha256: ks.Fingerprint, Source: source, CreatedAt: at, CreatedBy: by}
	n, err := q.InsertSigningKey(ctx, row)
	if err != nil {
		return Key{}, false, err
	}
	if n == 0 {
		existing, err := q.SigningKey(ctx, apigen.SigningKeyDtoKindAndroid.String())
		if err != nil {
			return Key{}, false, err
		}
		return view(existing), false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return Key{}, false, err
	}
	k = Key{Kind: enum.Of(apigen.ParseSigningKeyDtoKind, apigen.SigningKeyDtoKindAndroid.String()), CertificateSha256: ks.Fingerprint, Source: enum.Of(apigen.ParseSigningKeyDtoSource, source), CreatedAt: at, CreatedBy: by}
	if s.Events != nil {
		// The key is stored: a failure is logged by the publisher, and the
		// answer stands.
		_ = s.Events.Publish(ctx, events.NameSigningKeyCreated, at, events.SigningKeyCreated{
			Kind: k.Kind.String(), CertificateSha256: k.CertificateSha256, Source: source, CreatedBy: by,
		})
	}
	return k, true, nil
}

func view(row store.SigningKey) Key {
	return Key{Kind: enum.Of(apigen.ParseSigningKeyDtoKind, row.Kind), CertificateSha256: row.CertificateSha256, Source: enum.Of(apigen.ParseSigningKeyDtoSource, row.Source), CreatedAt: row.CreatedAt,
		CreatedBy: row.CreatedBy}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
