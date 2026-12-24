package signingkeys_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"software.sslmate.com/src/go-pkcs12"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func sealer(t *testing.T, fill byte) *signingkeys.Sealer {
	t.Helper()
	s, err := signingkeys.NewSealer(bytes.Repeat([]byte{fill}, signingkeys.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A value opens under the key and purpose it was sealed with, and under no
// other; each seal takes a fresh nonce.
func TestSealing(t *testing.T) {
	s := sealer(t, 1)
	a, err := s.Seal("p", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.Seal("p", []byte("secret"))
	if bytes.Equal(a, b) || bytes.Equal(a[:12], b[:12]) {
		t.Fatal("two seals share a nonce")
	}
	if bytes.Contains(a, []byte("secret")) {
		t.Fatal("the value is in the clear")
	}
	if got, err := s.Open("p", a); err != nil || string(got) != "secret" {
		t.Fatalf("open: %q, %v", got, err)
	}
	tampered := bytes.Clone(a)
	tampered[len(tampered)-1] ^= 1
	for name, open := range map[string]func() ([]byte, error){
		"another key":     func() ([]byte, error) { return sealer(t, 2).Open("p", a) },
		"another purpose": func() ([]byte, error) { return s.Open("q", a) },
		"a changed value": func() ([]byte, error) { return s.Open("p", tampered) },
		"a short value":   func() ([]byte, error) { return s.Open("p", a[:10]) },
	} {
		if _, err := open(); !errors.Is(err, signingkeys.ErrUnsealable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := signingkeys.NewSealer(make([]byte, 16)); err == nil {
		t.Fatal("a 16-byte sealing key was taken")
	}
}

var (
	keysOnce sync.Once
	keyA     signingkeys.Keystore
	keyB     signingkeys.Keystore
)

// keys are two generated keystores, small for speed.
func keys(t *testing.T) (signingkeys.Keystore, signingkeys.Keystore) {
	keysOnce.Do(func() {
		var err error
		if keyA, err = signingkeys.Generate("example.test", 2048, time.Now()); err != nil {
			panic(err)
		}
		if keyB, err = signingkeys.Generate("example.test", 2048, time.Now()); err != nil {
			panic(err)
		}
	})
	return keyA, keyB
}

// A generated key is RSA, self-signed SHA256withRSA for CN=qits,
// O=<domain>, valid 50 years, under the alias qits-release, with a
// password of 32 random bytes in base64url; its fingerprint is the
// certificate's SHA-256 as keytool prints it.
func TestGenerate(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	ks, err := signingkeys.Generate("example.test", 2048, now)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(ks.Password); err != nil || len(raw) != 32 {
		t.Fatalf("password %q: %d bytes, %v", ks.Password, len(raw), err)
	}
	key, cert, err := pkcs12.Decode(ks.PKCS12, ks.Password)
	if err != nil {
		t.Fatal(err)
	}
	if key == nil || cert.Subject.String() != "CN=qits,O=example.test" || cert.Issuer.String() != cert.Subject.String() ||
		cert.SignatureAlgorithm != x509.SHA256WithRSA || cert.PublicKeyAlgorithm != x509.RSA ||
		!cert.NotBefore.Equal(now) || !cert.NotAfter.Equal(now.AddDate(50, 0, 0)) ||
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
		t.Fatalf("certificate: %s %s %v %v..%v", cert.Subject, cert.Issuer, cert.SignatureAlgorithm, cert.NotBefore, cert.NotAfter)
	}
	if ks.Fingerprint != signingkeys.Fingerprint(cert.Raw) ||
		!regexp.MustCompile(`^[0-9A-F]{2}(:[0-9A-F]{2}){31}$`).MatchString(ks.Fingerprint) {
		t.Fatalf("fingerprint %q", ks.Fingerprint)
	}
	if got := friendlyNames(t, ks); got != "PRIVATE KEY:"+apigen.SigningKeyExportDtoAliasQitsRelease.String() {
		t.Fatalf("friendly names: %q", got)
	}
}

// friendlyNames are the keystore's bags that carry a friendlyName.
func friendlyNames(t *testing.T, ks signingkeys.Keystore) string {
	t.Helper()
	blocks, err := pkcs12.ToPEM(ks.PKCS12, ks.Password)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range blocks {
		if name, ok := b.Headers["friendlyName"]; ok {
			out = append(out, b.Type+":"+name)
		}
	}
	return strings.Join(out, ",")
}

// An imported keystore is stored under the alias qits-release with its own
// password, whatever alias it had; one that does not open is refused.
func TestCanonical(t *testing.T) {
	a, _ := keys(t)
	key, cert, _ := pkcs12.Decode(a.PKCS12, a.Password)
	foreign, err := pkcs12.Modern.Encode(key, cert, nil, "their-password")
	if err != nil {
		t.Fatal(err)
	}
	ks, err := signingkeys.Canonical(foreign, "their-password")
	if err != nil || ks.Fingerprint != a.Fingerprint || ks.Password != "their-password" {
		t.Fatalf("%+v, %v", ks.Fingerprint, err)
	}
	if got := friendlyNames(t, ks); got != "PRIVATE KEY:"+apigen.SigningKeyExportDtoAliasQitsRelease.String() {
		t.Fatalf("friendly names: %q", got)
	}
	for name, c := range map[string]struct {
		pfx      []byte
		password string
	}{
		"a wrong password": {foreign, "wrong"},
		"no password":      {foreign, ""},
		"no keystore":      {[]byte("not a keystore"), "their-password"},
	} {
		if _, err := signingkeys.Canonical(c.pfx, c.password); !errors.Is(err, signingkeys.ErrInvalidKeystore) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A trust store holds no private key.
	trust, _ := pkcs12.Modern.EncodeTrustStore([]*x509.Certificate{cert}, "their-password")
	if _, err := signingkeys.Canonical(trust, "their-password"); !errors.Is(err, signingkeys.ErrInvalidKeystore) {
		t.Errorf("a trust store: %v", err)
	}
}

// same: the same key view, the instant compared as an instant.
func same(a, b signingkeys.Key) bool {
	ok := a.CreatedAt.Equal(b.CreatedAt)
	a.CreatedAt, b.CreatedAt = time.Time{}, time.Time{}
	return ok && a == b
}

type published struct {
	mu   sync.Mutex
	got  []string
	body []any
	fail error
}

func (p *published) Publish(_ context.Context, name string, _ time.Time, payload any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	p.got, p.body = append(p.got, name), append(p.body, payload)
	return nil
}

func service(t *testing.T) (*signingkeys.Service, *published) {
	a, _ := keys(t)
	pub := &published{}
	s := &signingkeys.Service{DB: testkit.Database(t), Sealer: sealer(t, 7), Events: pub, Domain: "example.test",
		Generate: func(string, time.Time) (signingkeys.Keystore, error) { return a, nil }}
	return s, pub
}

// A key is generated once: a second generate is refused, naming the stored
// key, and the stored key unseals to the keystore made. An export needs the
// fingerprint and is recorded each time.
func TestGenerateOnceAndExport(t *testing.T) {
	ctx := context.Background()
	s, pub := service(t)
	a, b := keys(t)
	if _, err := s.Get(ctx); !errors.Is(err, signingkeys.ErrNoKey) {
		t.Fatalf("before: %v", err)
	}
	if _, _, _, err := s.Unseal(ctx); !errors.Is(err, signingkeys.ErrNoKey) {
		t.Fatalf("unseal before: %v", err)
	}
	k, err := s.Create(ctx, "admin")
	if err != nil || k.Source.String() != apigen.SigningKeyDtoSourceGenerated.String() || k.CertificateSha256 != a.Fingerprint || k.CreatedBy != "admin" {
		t.Fatalf("create: %+v, %v", k, err)
	}
	if got, err := s.Get(ctx); err != nil || !same(got, k) {
		t.Fatalf("get: %+v, %v; created %+v", got, err, k)
	}
	if len(pub.got) != 1 || pub.got[0] != events.NameSigningKeyCreated || pub.body[0] != (events.SigningKeyCreated{
		Kind: "android", CertificateSha256: a.Fingerprint, Source: "generated", CreatedBy: "admin"}) {
		t.Fatalf("events: %v %+v", pub.got, pub.body)
	}
	s.Generate = func(string, time.Time) (signingkeys.Keystore, error) { return b, nil }
	var exists *signingkeys.ExistsError
	if _, err := s.Create(ctx, "admin"); !errors.As(err, &exists) || exists.Stored != a.Fingerprint {
		t.Fatalf("second create: %v", err)
	}
	keystore, password, fingerprint, err := s.Unseal(ctx)
	if err != nil || !bytes.Equal(keystore, a.PKCS12) || password != a.Password || fingerprint != a.Fingerprint {
		t.Fatalf("unseal: %v", err)
	}
	var sealed []byte
	if err := s.DB.QueryRow(ctx, "select keystore_sealed from signing_key").Scan(&sealed); err != nil ||
		bytes.Contains(sealed, a.PKCS12[:64]) {
		t.Fatalf("the keystore is stored in the clear, or not at all: %v", err)
	}

	if _, err := s.Export(ctx, b.Fingerprint, "admin"); !errors.Is(err, signingkeys.ErrConfirmMismatch) {
		t.Fatalf("export with another fingerprint: %v", err)
	}
	if len(pub.got) != 1 {
		t.Fatalf("a refused export was recorded: %v", pub.got)
	}
	for range 2 {
		e, err := s.Export(ctx, strings.ToLower(a.Fingerprint), "admin")
		if err != nil || e.Keystore != base64.StdEncoding.EncodeToString(a.PKCS12) || e.Password != a.Password ||
			e.Alias.String() != "qits-release" || e.CertificateSha256 != a.Fingerprint {
			t.Fatalf("export: %+v, %v", e, err)
		}
	}
	if len(pub.got) != 3 || pub.got[2] != events.NameSigningKeyExported {
		t.Fatalf("events: %v", pub.got)
	}
	if e := pub.body[2].(events.SigningKeyExported); e.ExportedBy != "admin" || e.CertificateSha256 != a.Fingerprint ||
		e.Kind != "android" || e.ExportedAt == "" {
		t.Fatalf("exported: %+v", e)
	}
	// An export that cannot be recorded is not handed out.
	pub.fail = errors.New("down")
	if _, err := s.Export(ctx, a.Fingerprint, "admin"); err == nil {
		t.Fatal("an unrecorded export was handed out")
	}
}

// An import stores the key once; the same key again changes nothing, and
// another is refused naming both fingerprints.
func TestImport(t *testing.T) {
	ctx := context.Background()
	s, pub := service(t)
	a, b := keys(t)
	k, created, err := s.Import(ctx, a.PKCS12, a.Password, "admin")
	if err != nil || !created || k.Source.String() != apigen.SigningKeyDtoSourceImported.String() || k.CertificateSha256 != a.Fingerprint {
		t.Fatalf("import: %+v %v %v", k, created, err)
	}
	if len(pub.got) != 1 || pub.body[0].(events.SigningKeyCreated).Source != "imported" {
		t.Fatalf("events: %+v", pub.body)
	}
	again, created, err := s.Import(ctx, a.PKCS12, a.Password, "someone else")
	if err != nil || created || !same(again, k) {
		t.Fatalf("same again: %+v %v %v", again, created, err)
	}
	var differs *signingkeys.DiffersError
	if _, _, err := s.Import(ctx, b.PKCS12, b.Password, "admin"); !errors.As(err, &differs) ||
		differs.Stored != a.Fingerprint || differs.Offered != b.Fingerprint ||
		!strings.Contains(err.Error(), a.Fingerprint) || !strings.Contains(err.Error(), b.Fingerprint) {
		t.Fatalf("another: %v", err)
	}
	if _, _, err := s.Import(ctx, a.PKCS12, "wrong", "admin"); !errors.Is(err, signingkeys.ErrInvalidKeystore) {
		t.Fatalf("a wrong password: %v", err)
	}
	if len(pub.got) != 1 {
		t.Fatalf("events: %v", pub.got)
	}
	// The stored keystore opens with the imported password.
	keystore, password, _, err := s.Unseal(ctx)
	if err != nil || password != a.Password {
		t.Fatal(err)
	}
	if _, cert, err := pkcs12.Decode(keystore, password); err != nil || signingkeys.Fingerprint(cert.Raw) != a.Fingerprint {
		t.Fatalf("stored keystore: %v", err)
	}
}

// Without a sealing key the key can be read about, and nothing else.
func TestNoSealingKey(t *testing.T) {
	ctx := context.Background()
	s, _ := service(t)
	a, _ := keys(t)
	if _, err := s.Create(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	s.Sealer = nil
	if err := s.CheckSealing(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	if _, err := s.Get(ctx); err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := s.Create(ctx, "admin"); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Errorf("create: %v", err)
	}
	if _, _, err := s.Import(ctx, a.PKCS12, a.Password, "admin"); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Errorf("import: %v", err)
	}
	if _, err := s.Export(ctx, a.Fingerprint, "admin"); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Errorf("export: %v", err)
	}
	if _, _, _, err := s.Unseal(ctx); !errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		t.Errorf("unseal: %v", err)
	}
}

// The check value is sealed with the first key; a sealing key that does not
// open it is refused at the check, and the stored key stays as it was.
func TestCheckSealing(t *testing.T) {
	ctx := context.Background()
	s, _ := service(t)
	if err := s.CheckSealing(ctx); err != nil {
		t.Fatalf("no check value yet: %v", err)
	}
	if _, err := s.Create(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSealing(ctx); err != nil {
		t.Fatalf("the same sealing key: %v", err)
	}
	right := s.Sealer
	s.Sealer = sealer(t, 8)
	if err := s.CheckSealing(ctx); err == nil || !strings.Contains(err.Error(), "QITS_RELEASE_SEALING_KEY does not open") {
		t.Fatalf("another sealing key: %v", err)
	}
	if _, _, _, err := s.Unseal(ctx); !errors.Is(err, signingkeys.ErrUnsealable) {
		t.Fatalf("unseal under another key: %v", err)
	}
	s.Sealer = right
	if _, _, _, err := s.Unseal(ctx); err != nil {
		t.Fatalf("the stored key changed: %v", err)
	}
}
