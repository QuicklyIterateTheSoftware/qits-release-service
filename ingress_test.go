package main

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
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// Direct ingress (qits-3260): with the deployer's certificate the service
// serves TLS and checks every caller itself, on the TLS port and on 8080,
// where the edge still proxies. These tests run the whole service from its
// environment, as the binary does, with a fake idp that judges every
// credential (no bypass).

const (
	domain = "example.test"
	host   = "release.qits." + domain
)

// certificate writes a self-signed pair for the served names, as the
// deployer's two files.
func certificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host, "*.qits." + domain}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	crt, kf := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k}), 0o600)
	return crt, kf
}

// deployer sets what the deployer sets for `tls: wildcard`, on top of the
// working environment.
func deployer(t *testing.T) *testkit.Idp {
	t.Helper()
	idp, _ := environment(t)
	crt, key := certificate(t)
	for k, v := range map[string]string{
		// The domain anchors CORS and the WebSocket origin check, as on the
		// platform.
		"QITS_DOMAIN":        domain,
		"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key,
		"QITS_SERVED_HOSTS": host + ",127.0.0.1", "QITS_HTTPS_ADDR": "127.0.0.1:0",
		"QITS_INGRESS_TLS_ENABLED": "", "QITS_INGRESS_AUTH_ENABLED": "", "QITS_INGRESS_CORS_ENABLED": "",
		"QITS_RESOURCE_IDP_CLIENT_ID": testkit.OwnClientID, "QITS_RESOURCE_IDP_CLIENT_SECRET": testkit.OwnClientSecret,
	} {
		t.Setenv(k, v)
	}
	return idp
}

// serveBoth runs the service until the test ends and returns its plain and
// TLS base URLs ("" without TLS).
func serveBoth(t *testing.T) (string, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	type addrs struct{ plain, secure net.Addr }
	got := make(chan addrs, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { got <- addrs{p, s} }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Error("run did not stop")
		}
	})
	select {
	case a := <-got:
		secure := ""
		if a.secure != nil {
			secure = "https://" + a.secure.String()
		}
		return "http://" + a.plain.String(), secure
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("run did not start")
	}
	return "", ""
}

var insecure = &http.Client{Transport: &http.Transport{
	TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
	ForceAttemptHTTP2: true,
}}

type reply struct {
	code   int
	header http.Header
	body   string
	proto  string
}

// send makes one request; header may hold "Host" and "body" as well.
func send(t *testing.T, method, url string, header map[string]string) reply {
	t.Helper()
	var body io.Reader
	if b, ok := header["body"]; ok {
		body = strings.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, body)
	for k, v := range header {
		switch k {
		case "body":
		case "Host":
			req.Host = v
		default:
			req.Header.Set(k, v)
		}
	}
	res, err := insecure.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, string(raw), res.Proto}
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// Every caller of the service, in the credential form its code sends, on
// both ports, with the gate on.
func TestDirectIngressAdmitsEveryCaller(t *testing.T) {
	idp := deployer(t)
	plain, secure := serveBoth(t)
	if secure == "" {
		t.Fatal("no TLS listener with the deployer's certificate")
	}
	system := idp.Mint(t, auth.RoleSystem)
	person := idp.Mint(t, "qits:admin")
	page := "https://qits." + domain
	list := "/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests"

	for _, base := range []string{plain, secure} {
		// Open today, open after, each on its own: the deployer's probes and
		// bootstrap's (health_path is /release/q/health/ready).
		for _, p := range []string{"/release/q/health", "/release/q/health/live",
			"/release/q/health/ready", "/release/q/health/started"} {
			if r := send(t, "GET", base+p, nil); r.code != http.StatusOK {
				t.Fatalf("%s anonymous %s: %d %s", base, p, r.code, r.body)
			}
		}

		// A build's report step has no token: the door itself refuses a
		// nonce of no running one, and so says that the gate let it through.
		for _, nonce := range []string{"", "x", strings.Repeat("0", 32)} {
			r := send(t, "PUT", base+reports.Path, map[string]string{reports.NonceHeader: nonce, "body": "{}"})
			if r.code != http.StatusForbidden || !strings.Contains(r.body, "Only the running report step") {
				t.Fatalf("%s step report: %d %s", base, r.code, r.body)
			}
		}

		// No credential on any other path: 401 at the gate, with both
		// challenges. The API document too: the edge gates it today.
		for _, p := range []string{"/release/q/openapi", list, "/release/api/branch-deliveries",
			"/release/api/projects/p1/release-requests"} {
			r := send(t, "GET", base+p, nil)
			ch := strings.Join(r.header.Values("WWW-Authenticate"), " | ")
			if r.code != http.StatusUnauthorized || !strings.Contains(ch, "Bearer") || !strings.Contains(ch, "Basic") {
				t.Fatalf("%s anonymous %s: %d %q", base, p, r.code, ch)
			}
		}
		if r := send(t, "POST", base+list, map[string]string{"body": "{}"}); r.code != http.StatusUnauthorized {
			t.Fatalf("%s anonymous create: %d", base, r.code)
		}

		// Services (qits-maintenance's bump requests, qits-projects' release
		// reads): a qits:system JWT. The landing app: a person's JWT from a
		// page under the domain. The qits CLI and agents: a JWT or a
		// qits_tok_. A CI step: its run's qits_tok_ (qits:ci-run). A tool: a
		// client pair.
		for name, h := range map[string]map[string]string{
			"system JWT":       {"Authorization": "Bearer " + system},
			"person JWT":       {"Authorization": "Bearer " + person, "Origin": page},
			"Bearer qits_tok_": {"Authorization": "Bearer " + testkit.LiveToken},
			"Basic qits_tok_":  {"Authorization": basic("anyone", testkit.LiveToken)},
			"CI run token":     {"Authorization": "Bearer " + testkit.CIRunToken},
			"client pair":      {"Authorization": basic(testkit.GrantClientID, testkit.GrantClientSecret)},
		} {
			if r := send(t, "GET", base+list, h); r.code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", base, name, r.code, r.body)
			}
		}
		if r := send(t, "GET", base+"/release/q/openapi", map[string]string{"Authorization": "Bearer " + person}); r.code != http.StatusOK {
			t.Fatalf("%s openapi with a bearer: %d", base, r.code)
		}
		if r := send(t, "GET", base+list, map[string]string{
			"Authorization": "Bearer " + person, "Origin": page}); r.code != http.StatusOK || r.header.Get("Access-Control-Allow-Origin") != page {
			t.Fatalf("%s person list: %d %v %s", base, r.code, r.header, r.body)
		}
		// The roles still apply behind the gate: a CI run's token may read
		// the list, not the branch deliveries.
		if r := send(t, "GET", base+"/release/api/branch-deliveries", map[string]string{"Authorization": "Bearer " + testkit.CIRunToken}); r.code != http.StatusForbidden {
			t.Fatalf("%s CI run deliveries: %d %s", base, r.code, r.body)
		}

		// A wrong credential: 401.
		for name, authorization := range map[string]string{
			"wrong client secret": basic(testkit.GrantClientID, "wrong"),
			"unknown qits_tok_":   "Bearer qits_tok_unknown",
			"forged JWT":          "Bearer a.b.c",
		} {
			if r := send(t, "GET", base+list, map[string]string{"Authorization": authorization}); r.code != http.StatusUnauthorized {
				t.Fatalf("%s %s: %d", base, name, r.code)
			}
		}

		// CORS: preflight before the gate; a foreign page gets no CORS header.
		pre := send(t, "OPTIONS", base+list, map[string]string{
			"Origin": page, "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "authorization"})
		if pre.code != http.StatusNoContent || pre.header.Get("Access-Control-Allow-Origin") != page ||
			pre.header.Get("Access-Control-Allow-Credentials") != "true" {
			t.Fatalf("%s preflight: %d %v", base, pre.code, pre.header)
		}
		foreign := send(t, "GET", base+list, map[string]string{"Authorization": "Bearer " + person, "Origin": "https://evil.example"})
		if foreign.code != http.StatusOK || foreign.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s foreign origin: %d %v", base, foreign.code, foreign.header)
		}
	}

	// TLS: HTTP/2 is offered, and a name this service does not serve gets 421.
	if r := send(t, "GET", secure+"/release/q/health/live", map[string]string{"Host": host}); r.code != http.StatusOK || r.proto != "HTTP/2.0" {
		t.Fatalf("own name: %d %s", r.code, r.proto)
	}
	if r := send(t, "GET", secure+"/release/q/health/live", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign name: %d", r.code)
	}
	// 421 is the TLS listener's only: on 8080 the edge proxies with any Host.
	if r := send(t, "GET", plain+"/release/q/health/live", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusOK {
		t.Fatalf("foreign name on 8080: %d", r.code)
	}
}

// idp out of reach: a credential that needs idp is 503, never 401. Each
// waits out the gate's idp retry window, so the plain port only.
func TestDirectIngressAnswers503WhileIdpIsAway(t *testing.T) {
	idp := deployer(t)
	plain, _ := serveBoth(t)
	idp.Close()
	for _, h := range []string{basic(testkit.GrantClientID, testkit.GrantClientSecret), "Bearer " + testkit.LiveToken} {
		r := send(t, "GET", plain+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", map[string]string{"Authorization": h})
		if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") == "" {
			t.Fatalf("%q: %d %s", h, r.code, r.body)
		}
	}
}

// Without the deployer's certificate nothing of direct ingress is on: no
// TLS listener, no gate (a client pair is never spent at idp), no CORS. The
// two settings turn parts off with the certificate present. The routes'
// own bearer check stays in every case.
func TestDirectIngressIsOffWithoutTheCertificateOrBySetting(t *testing.T) {
	for _, c := range []struct {
		name string
		set  map[string]string
		tls  bool
	}{
		{"no certificate", map[string]string{"QITS_TLS_CERT_FILE": "", "QITS_TLS_KEY_FILE": ""}, false},
		{"QITS_INGRESS_TLS_ENABLED=false", map[string]string{"QITS_INGRESS_TLS_ENABLED": "false"}, false},
		{"QITS_INGRESS_AUTH_ENABLED=false", map[string]string{"QITS_INGRESS_AUTH_ENABLED": "false"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			idp := deployer(t)
			for k, v := range c.set {
				t.Setenv(k, v)
			}
			plain, secure := serveBoth(t)
			if (secure != "") != c.tls {
				t.Fatalf("TLS listener: %q", secure)
			}
			for _, base := range []string{plain, secure} {
				if base == "" {
					continue
				}
				r := send(t, "GET", base+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", map[string]string{"Authorization": basic(testkit.GrantClientID, testkit.GrantClientSecret)})
				if r.code != http.StatusUnauthorized || idp.Grants.Load() != 0 {
					t.Fatalf("%s client pair: %d, grants %d", base, r.code, idp.Grants.Load())
				}
				if r := send(t, "GET", base+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", nil); r.code != http.StatusUnauthorized {
					t.Fatalf("%s anonymous: %d", base, r.code)
				}
				if r := send(t, "GET", base+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", map[string]string{"Authorization": "Bearer " + idp.Mint(t, auth.RoleSystem)}); r.code != http.StatusOK {
					t.Fatalf("%s JWT: %d", base, r.code)
				}
			}
			if c.tls {
				return
			}
			pre := send(t, "OPTIONS", plain+"/release/api/repositories/00000000-0000-4000-8000-000000000001/release-requests", map[string]string{
				"Origin": "https://projects.qits." + domain, "Access-Control-Request-Method": "GET"})
			if pre.header.Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("CORS without the certificate: %v", pre.header)
			}
		})
	}
}

// Half a certificate pair, or a pair that does not load, stops the start,
// naming it. There is no setting that lets it start without them.
func TestRunRefusesABrokenCertificate(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(t *testing.T) map[string]string
		want string
	}{
		{"half a certificate pair", func(t *testing.T) map[string]string {
			crt, _ := certificate(t)
			return map[string]string{"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": ""}
		}, "QITS_TLS_KEY_FILE"},
		{"a pair that does not load", func(t *testing.T) map[string]string {
			crt, _ := certificate(t)
			return map[string]string{"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": crt}
		}, "tlsserve"},
		{"a TLS address that cannot be listened on", func(*testing.T) map[string]string {
			return map[string]string{"QITS_HTTPS_ADDR": "127.0.0.1:not-a-port"}
		}, "not-a-port"},
	} {
		t.Run(c.name, func(t *testing.T) {
			deployer(t)
			for k, v := range c.set(t) {
				t.Setenv(k, v)
			}
			var called atomic.Bool
			err := run(context.Background(), func(_, _ net.Addr) { called.Store(true) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if called.Load() {
				t.Fatal("it listened")
			}
		})
	}
}

// The configuration as the binary resolves it from the deployer's
// environment. One binary serves behind the edge and directly; only the
// environment decides.
func TestTheDeployersEnvironmentDecidesDirectIngress(t *testing.T) {
	environment(t)
	crt, key := certificate(t)
	resolve := func(env map[string]string) (bool, bool, bool, error) {
		for _, k := range []string{"QITS_TLS_CERT_FILE", "QITS_TLS_KEY_FILE", "QITS_INGRESS_TLS_ENABLED",
			"QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"} {
			t.Setenv(k, "")
		}
		for k, v := range env {
			t.Setenv(k, v)
		}
		cfg, err := config.Load()
		if err != nil {
			return false, false, false, err
		}
		src, err := certificateFromEnv(cfg)
		if err != nil {
			return false, false, false, err
		}
		o := ingressOptions(cfg, src, &auth.Validator{IdpURL: "http://idp.invalid/idp"}, nil, nil)
		return src != nil, o.Gate != nil, o.CORS, nil
	}
	both := map[string]string{"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range both {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		name            string
		env             map[string]string
		tls, gate, cors bool
	}{
		{"behind the edge, as before", nil, false, false, false},
		{"tls: wildcard", both, true, true, true},
		{"gate off by setting", with(map[string]string{"QITS_INGRESS_AUTH_ENABLED": "false"}), true, false, true},
		{"CORS off by setting", with(map[string]string{"QITS_INGRESS_CORS_ENABLED": "false"}), true, true, false},
		{"all off by setting", with(map[string]string{"QITS_INGRESS_TLS_ENABLED": "false"}), false, false, false},
		{"settings without a certificate", map[string]string{"QITS_INGRESS_AUTH_ENABLED": "true"}, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tlsOn, gate, cors, err := resolve(c.env)
			if err != nil || tlsOn != c.tls || gate != c.gate || cors != c.cors {
				t.Fatalf("tls %v gate %v cors %v err %v", tlsOn, gate, cors, err)
			}
		})
	}
}

// A deployment (qits-5566, `update_order: start-first`): an open page's stream ends as soon as the service is
// told to stop, so that it takes none of the linger, and the page's next try is answered by the new process.
func TestALiveStreamDelaysNoDeployment(t *testing.T) {
	idp := deployer(t)
	client := insecure.Transport.(*http.Transport).Clone()

	// One address for both processes, as the service's name is, and HTTP/2, as at the direct ingress.
	var process atomic.Pointer[string]
	client.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, *process.Load())
	}
	defer client.CloseIdleConnections()
	bearer := idp.Mint(t, "qits:agent")

	deploy := func() (stop func() time.Duration) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		up, done := make(chan string, 1), make(chan error, 1)
		go func() { done <- run(ctx, func(_, secure net.Addr) { up <- secure.String() }) }()
		select {
		case address := <-up:
			process.Store(&address)
		case err := <-done:
			t.Fatalf("run stopped at start: %v", err)
		case <-time.After(time.Minute):
			t.Fatal("run did not start")
		}
		return func() time.Duration {
			began := time.Now()
			cancel()
			if err := within(t, done, "the end of run"); err != nil {
				t.Fatalf("stop: %v", err)
			}
			return time.Since(began)
		}
	}

	stopOld := deploy()
	ready, lost := make(chan int, 100), make(chan time.Time, 100)
	var protocol atomic.Int64
	following, leave := context.WithCancel(t.Context())
	followed := make(chan error, 1)
	go func() {
		followed <- live.Listen(following, live.ListenOptions{
			URL: "https://" + host + "/release/api/live?project=00000000-0000-4000-8000-000000000001",
			HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				r.Header.Set("Authorization", "Bearer "+bearer)
				res, err := client.RoundTrip(r)
				if err == nil {
					protocol.Store(int64(res.ProtoMajor))
				}
				return res, err
			})},
			Frame: func(live.Message) {},
			Ready: func(live.State) { ready <- int(protocol.Load()) },
			Lost:  func(error) { lost <- time.Now() },
		})
	}()
	if got := within(t, ready, "the stream of the old process"); got != 2 {
		t.Errorf("the stream runs over HTTP/%d, want 2", got)
	}

	stopNew := deploy()
	began := time.Now()
	// The old process answers for 5 s more (tlsserve), then waits for what is open.
	if took := stopOld(); took > tlsserve.DefaultShutdownDelay+3*time.Second {
		t.Errorf("the open stream held the stop up: %s", took)
	}
	if took := within(t, lost, "the end of the stream").Sub(began); took > 2*time.Second {
		t.Errorf("the stream ended %s after the stop began", took)
	}
	within(t, ready, "the stream of the new process")

	leave()
	if err := within(t, followed, "the client's return"); err != nil {
		t.Error(err)
	}
	stopNew()
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func within[T any](t *testing.T, c <-chan T, what string) (got T) {
	t.Helper()
	select {
	case got = <-c:
	case <-time.After(45 * time.Second):
		t.Fatalf("never: %s", what)
	}
	return got
}
