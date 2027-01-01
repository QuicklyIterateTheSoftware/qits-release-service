package signingkeys

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

// Alias is the PKCS#12 friendlyName under which the stored Android signing key
// is kept (`--ks-key-alias qits-release`).
const Alias = "qits-release"

// KeyBits is the size of a generated RSA key.
const KeyBits = 4096

// ValidityYears is how long a generated certificate is valid: an Android
// app is signed with one key for its whole life.
const ValidityYears = 50

// Keystore is a PKCS#12 keystore, its password (the store's and the key's)
// and its certificate's fingerprint.
type Keystore struct {
	PKCS12      []byte
	Password    string
	Fingerprint string
}

// Generate makes a new key: RSA of bits, a self-signed SHA256withRSA
// certificate for CN=qits, O=<domain>, valid for ValidityYears from now, in a
// PKCS#12 keystore under Alias with a random password of 32 bytes,
// base64url.
func Generate(domain string, bits int, now time.Time) (Keystore, error) {
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return Keystore{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return Keystore{}, err
	}
	subject := pkix.Name{CommonName: "qits"}
	if domain != "" {
		subject.Organization = []string{domain}
	}
	from := now.UTC().Truncate(time.Second)
	tmpl := &x509.Certificate{
		SerialNumber:       serial.Add(serial, big.NewInt(1)),
		Subject:            subject,
		Issuer:             subject,
		NotBefore:          from,
		NotAfter:           from.AddDate(ValidityYears, 0, 0),
		SignatureAlgorithm: x509.SHA256WithRSA,
		KeyUsage:           x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return Keystore{}, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return Keystore{}, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Keystore{}, err
	}
	return encode(key, cert, base64.RawURLEncoding.EncodeToString(secret))
}

// ErrInvalidKeystore is a keystore that does not open with its password, or
// does not hold exactly one private key and its certificate.
var ErrInvalidKeystore = errors.New("invalid keystore")

// Canonical opens a keystore with its password and encodes its key and
// certificate anew under Alias, with the same password: whatever alias the
// keystore gave its key, the stored one names it Alias.
func Canonical(pfx []byte, password string) (Keystore, error) {
	if password == "" {
		return Keystore{}, fmt.Errorf("%w: it has no password", ErrInvalidKeystore)
	}
	key, cert, err := pkcs12.Decode(pfx, password)
	if err != nil {
		return Keystore{}, fmt.Errorf("%w: %v", ErrInvalidKeystore, err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok || cert == nil {
		return Keystore{}, fmt.Errorf("%w: it holds no private key and certificate", ErrInvalidKeystore)
	}
	if !publicKeysEqual(signer.Public(), cert.PublicKey) {
		return Keystore{}, fmt.Errorf("%w: its certificate is not its private key's", ErrInvalidKeystore)
	}
	return encode(key, cert, password)
}

// encode writes key and cert as a PKCS#12 keystore with go-pkcs12's Modern
// encoder (PBES2, AES-256-CBC, HMAC-SHA-256), its key named Alias.
func encode(key any, cert *x509.Certificate, password string) (Keystore, error) {
	pfx, err := pkcs12.Modern.Encode(key, cert, nil, password)
	if err != nil {
		return Keystore{}, err
	}
	// keytool and apksigner read this friendlyName as the alias (`--ks-key-alias qits-release`).
	if pfx, err = nameKey(pfx, password, Alias); err != nil {
		return Keystore{}, err
	}
	return Keystore{PKCS12: pfx, Password: password, Fingerprint: Fingerprint(cert.Raw)}, nil
}

// Fingerprint is the SHA-256 of a DER certificate, uppercase hex in pairs
// joined by colons, as `apksigner verify --print-certs` and `keytool -list`
// print it.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	pairs := make([]string, 0, len(sum))
	for i := 0; i < len(h); i += 2 {
		pairs = append(pairs, h[i:i+2])
	}
	return strings.Join(pairs, ":")
}

func publicKeysEqual(a, b crypto.PublicKey) bool {
	eq, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && eq.Equal(b)
}
