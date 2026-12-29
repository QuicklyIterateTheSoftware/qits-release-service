package imagebuilder

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Who may use a builder over its network. The RUN steps of every build are on that
// network too, and whoever reaches buildkitd controls it: all stores, all caches, all
// builds. So buildkitd takes only a client with a certificate of the builder's own
// authority, which is made with the container and ends with it. The step that starts a
// build gets a certificate for that build in its environment; BuildKit gives a RUN step
// nothing of that.

const (
	// serverKeyLife is longer than any container is kept.
	serverKeyLife = 10 * 365 * 24 * time.Hour
	// clientKeyLife is longer than any build with its repeats takes.
	clientKeyLife = 24 * time.Hour
	// clockSkew is how far a node's clock may be behind this service's.
	clockSkew = 24 * time.Hour
)

// The variables of Script with the keys, each a PEM in base64. The last one is a secret
// by its name for everything that hides secrets.
const (
	envCA   = "QITS_BUILDER_TLS_CA"
	envCert = "QITS_BUILDER_TLS_CERT"
	envKey  = "QITS_BUILDER_TLS_PRIVATE_KEY"
)

func certificate(name string, usage []x509.ExtKeyUsage, from time.Time, life time.Duration) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: from.Add(-clockSkew), NotAfter: from.Add(life),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usage, BasicConstraintsValid: true}, nil
}

// sign makes a key for c and has parent sign it; without a parent c signs itself.
func sign(c, parent *x509.Certificate, by any) (cert, key string, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	if parent == nil {
		parent, by = c, k
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, k.Public(), by)
	if err != nil {
		return "", "", err
	}
	raw, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), nil
}

// newKeys are the authority of the builder containerID and the builder's certificate.
func newKeys(containerID string, now time.Time) (k store.AddImageBuilderKeyParams, err error) {
	k.ContainerID = containerID
	ca, err := certificate("image builder "+containerID, nil, now, serverKeyLife)
	if err != nil {
		return k, err
	}
	ca.IsCA, ca.KeyUsage, ca.MaxPathLenZero = true, x509.KeyUsageCertSign, true
	if k.CaCert, k.CaKey, err = sign(ca, nil, nil); err != nil {
		return k, err
	}
	server, err := certificate(target.SharedBuilderName, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now, serverKeyLife)
	if err != nil {
		return k, err
	}
	server.DNSNames = []string{target.SharedBuilderName}
	k.Cert, k.Key, err = signWith(server, k.CaCert, k.CaKey)
	return k, err
}

func signWith(c *x509.Certificate, caCert, caKey string) (cert, key string, err error) {
	ca, err := tls.X509KeyPair([]byte(caCert), []byte(caKey))
	if err != nil {
		return "", "", fmt.Errorf("the keys of an image builder cannot be read: %w", err)
	}
	return sign(c, ca.Leaf, ca.PrivateKey)
}

// keyEnv is what Script gets of the keys of a builder. They are made at the first ask,
// and are the same from then on: other ones would be another container.
func (s *Service) keyEnv(ctx context.Context, containerID string) (map[string]string, error) {
	q := s.q()
	k, err := q.GetImageBuilderKey(ctx, containerID)
	if errors.Is(err, pgx.ErrNoRows) {
		made, merr := newKeys(containerID, s.now())
		if merr != nil {
			return nil, merr
		}
		if err := q.AddImageBuilderKey(ctx, made); err != nil {
			return nil, err
		}
		k, err = q.GetImageBuilderKey(ctx, containerID)
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{envCA: encode(k.CaCert), envCert: encode(k.Cert), envKey: encode(k.Key)}, nil
}

// BuildEnv is what a build that BeginImageBuild gave a builder of this service needs
// beside the address: a certificate of its own, and its project as the name space of its
// cache mounts. Nothing for a build in the runner's builder, which knows neither.
func (s *Service) BuildEnv(ctx context.Context, lease, build string) (map[string]string, error) {
	k, err := s.q().OpenSharedBuildKey(ctx, store.OpenSharedBuildKeyParams{LeaseID: lease, BuildID: build})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	in, err := s.placeOf(ctx, lease)
	if err != nil {
		return nil, err
	}
	if in.ofNodes { // the socket has no TLS
		return map[string]string{target.EnvSharedBuildCaches: k.ProjectID}, nil
	}
	c, err := certificate("image build", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, s.now(), clientKeyLife)
	if err != nil {
		return nil, err
	}
	cert, key, err := signWith(c, k.CaCert, k.CaKey)
	if err != nil {
		return nil, err
	}
	return map[string]string{target.EnvSharedBuildCA: encode(k.CaCert), target.EnvSharedBuildCert: encode(cert), target.EnvSharedBuildKey: encode(key),
		target.EnvSharedBuildCaches: k.ProjectID}, nil
}

func encode(pem string) string { return base64.StdEncoding.EncodeToString([]byte(pem)) }
