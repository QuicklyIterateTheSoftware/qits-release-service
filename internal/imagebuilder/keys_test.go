package imagebuilder_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

func (e *env) pem(v string) []byte {
	e.t.Helper()
	b, err := base64.StdEncoding.DecodeString(v)
	e.must(err)
	if len(b) == 0 {
		e.t.Fatal("there is no certificate or key")
	}
	return b
}

func (e *env) pool(ca string) *x509.CertPool {
	e.t.Helper()
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(e.pem(ca)) {
		e.t.Fatal("the authority cannot be read")
	}
	return p
}

func (e *env) pair(cert, key string) []tls.Certificate {
	e.t.Helper()
	c, err := tls.X509KeyPair(e.pem(cert), e.pem(key))
	e.must(err)
	return []tls.Certificate{c}
}

// letsIn says whether a buildkitd with the secrets of r takes a client: its configuration
// is the one of BuildKit's cmd/buildkitd (serverCredentials) and client/client.go.
func (e *env) letsIn(r nodescontrol.Request, client *tls.Config) error {
	e.t.Helper()
	s := r.Secrets
	l, err := net.Listen("tcp", "127.0.0.1:0")
	e.must(err)
	defer l.Close()
	failed := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			failed <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(time.Minute))
		failed <- tls.Server(c, &tls.Config{Certificates: e.pair(s["QITS_BUILDER_TLS_CERT"], s["QITS_BUILDER_TLS_PRIVATE_KEY"]),
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: e.pool(s["QITS_BUILDER_TLS_CA"]), Time: e.clock.now}).Handshake()
	}()
	c, err := net.Dial("tcp", l.Addr().String())
	e.must(err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	client.Time = e.clock.now
	if err := tls.Client(c, client).Handshake(); err != nil {
		return err
	}
	return <-failed
}

func (e *env) client(env map[string]string) *tls.Config {
	e.t.Helper()
	return &tls.Config{ServerName: target.SharedBuilderName, RootCAs: e.pool(env[target.EnvSharedBuildCA]),
		Certificates: e.pair(env[target.EnvSharedBuildCert], env[target.EnvSharedBuildKey])}
}

func (e *env) buildEnv(lease, build string) map[string]string {
	e.t.Helper()
	env, err := e.s.BuildEnv(e.t.Context(), lease, build)
	e.must(err)
	return env
}

func TestOnlyABuildWithItsCertificateGetsIn(t *testing.T) {
	e := setup(t)
	e.request("a1", "lease-1", node)
	e.request("a2", "lease-2", node)
	e.exec(`update release_request set project_id = 'another' where id = 'a2'`)
	e.up()
	r := e.nodes.last
	e.begin("lease-1", "b1", "x")
	e.begin("lease-2", "b1", "x")
	one, two := e.buildEnv("lease-1", "b1"), e.buildEnv("lease-2", "b1")
	for _, env := range []map[string]string{one, two, e.buildEnv("lease-1", "b1")} {
		if err := e.letsIn(r, e.client(env)); err != nil {
			t.Errorf("a build is not let in: %v", err)
		}
	}
	if one[target.EnvSharedBuildCaches] != "project" || two[target.EnvSharedBuildCaches] != "another" {
		t.Errorf("the caches are of %q and %q", one[target.EnvSharedBuildCaches], two[target.EnvSharedBuildCaches])
	}
	if one[target.EnvSharedBuildKey] == two[target.EnvSharedBuildKey] {
		t.Error("two builds have one key")
	}
	without := e.client(one)
	without.Certificates = nil
	if e.letsIn(r, without) == nil {
		t.Error("a client without a certificate is let in, as a RUN step has none")
	}
	server := e.client(one)
	server.Certificates = e.pair(r.Secrets["QITS_BUILDER_TLS_CERT"], r.Secrets["QITS_BUILDER_TLS_PRIVATE_KEY"])
	if e.letsIn(r, server) == nil {
		t.Error("the builder's own certificate lets one in")
	}
	// It ends with its day.
	e.clock.pass(25 * time.Hour)
	if e.letsIn(r, e.client(one)) == nil {
		t.Error("a certificate is good for more than a day")
	}
	if err := e.letsIn(r, e.client(e.buildEnv("lease-1", "b1"))); err != nil {
		t.Errorf("asked for again a day later it is not let in: %v", err)
	}
	// None for a build that ended, nor for one that has a builder of its own.
	e.end("lease-1", "b1")
	if env := e.buildEnv("lease-1", "b1"); env != nil {
		t.Error("a build that ended gets a certificate")
	}
	// The keys are made anew with each container, and go with it.
	stale := e.client(two)
	e.end("lease-2", "b1")
	e.disable()
	e.converge()
	var keys int
	e.must(e.s.DB.QueryRow(t.Context(), `select count(*) from release_image_builder_key`).Scan(&keys))
	if keys != 0 {
		t.Error("the keys of a builder that went stay")
	}
	if e.alone("lease-2", "b2"); e.buildEnv("lease-2", "b2") != nil {
		t.Error("a build in a builder of its own gets a certificate")
	}
	e.up()
	stale.InsecureSkipVerify = true // the client's own look is not what keeps it out
	if e.letsIn(e.nodes.last, stale) == nil {
		t.Error("a certificate for the builder before is let in")
	}
}

func TestTheKeysOfABuilderAreSecret(t *testing.T) {
	e := setup(t)
	e.up()
	r := e.nodes.last
	open := fmt.Sprint(r.Environment, r.Command) + fmt.Sprintf("%v %#v", r, r)
	for _, k := range []string{"QITS_BUILDER_TLS_CA", "QITS_BUILDER_TLS_CERT", "QITS_BUILDER_TLS_PRIVATE_KEY"} {
		if v := r.Secrets[k]; v == "" || strings.Contains(open, v) {
			t.Errorf("%s is missing among the secrets, or where anybody can read it", k)
		}
	}
	// The next look asks for the same container.
	for range 3 {
		e.clock.pass(3 * time.Minute)
		e.converge()
	}
	if n := e.nodes.count("put"); n != 1 {
		t.Errorf("the keys changed: it was requested %d times", n)
	}
}
