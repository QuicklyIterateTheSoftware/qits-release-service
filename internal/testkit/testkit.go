// Package testkit runs the service in a test: a fake idp that signs real
// RS256 bearers, a fresh schema on the package's embedded Postgres, and an
// in-memory event bus.
package testkit

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/feed"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
)

// Main runs the package's tests with its embedded Postgres (pgtest),
// stopped after the tests, then each of after.
func Main(m *testing.M, after ...func()) {
	code := pgtest.Run(m)
	for _, f := range after {
		f()
	}
	os.Exit(code)
}

// Idp is a fake qits-idp: discovery and JWKS, and Mint for bearers. For
// the gate (qits-3260) it also has the client-credentials grant, which
// accepts GrantClient (and the service's own client, for its own bearer),
// and token introspection, which answers only the service's own client
// (OwnClient) and knows only LiveToken and CIRunToken. Every credential is
// judged here: there is no bypass.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	// Grants and Introspections count the calls to those two APIs; Grants
	// leaves out the service's own client.
	Grants, Introspections atomic.Int32
	away                   atomic.Bool
}

// Close puts the fake idp out of reach before the test ends: every
// connection is dropped unanswered. It keeps its port: a port it gave back
// could be taken by any other test's server, whose answer (a 401) would
// read as idp's (qits-3976).
func (i *Idp) Close() { i.away.Store(true) }

// The credentials the fake idp knows for the gate.
const (
	// GrantClientID and GrantClientSecret are a client pair: the grant
	// answers a qits:system JWT for them.
	GrantClientID, GrantClientSecret = "tool-client", "tool-secret"
	// OwnClientID and OwnClientSecret are the service's own idp client, the
	// only one allowed to introspect.
	OwnClientID, OwnClientSecret = "dev-qits-release", "secret"
	// LiveToken is a qits_tok_ value introspection knows: an agent's or the
	// qits CLI's QITS_TOKEN. It stands for a qits:agent JWT with
	// LiveTokenSubject and the project claim "*".
	LiveToken        = "qits_tok_live"
	LiveTokenSubject = "live-token-subject"
	// CIRunToken is a CI run's token (qits-ci mints one per run): it stands
	// for a qits:ci-run JWT.
	CIRunToken = "qits_tok_cirun"
)

// NewIdp starts a fake idp for the test.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if idp.away.Load() {
			if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = c.Close()
			}
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		own := id == OwnClientID && secret == OwnClientSecret
		if !own {
			idp.Grants.Add(1)
		}
		if r.FormValue("grant_type") != "client_credentials" || !own && (id != GrantClientID || secret != GrantClientSecret) {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		tok, _ := idp.sign(nil, auth.RoleSystem)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.Introspections.Add(1)
		id, secret, _ := r.BasicAuth()
		if id != OwnClientID || secret != OwnClientSecret {
			http.Error(w, "not your API", http.StatusUnauthorized)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var tok string
		switch in.Token {
		case LiveToken:
			tok, _ = idp.sign(map[string]any{"sub": LiveTokenSubject, "project": "*"}, auth.RoleAgent)
		case CIRunToken:
			tok, _ = idp.sign(map[string]any{"sub": "ci-run-subject"}, "qits:ci-run")
		default:
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": tok, "expiresIn": 3600})
	})
	return idp
}

// Validator checks bearers against this idp.
func (i *Idp) Validator() *auth.Validator { return &auth.Validator{IdpURL: i.URL} }

// Mint returns a bearer with roles.
func (i *Idp) Mint(t testing.TB, roles ...string) string {
	t.Helper()
	return i.MintWith(t, nil, roles...)
}

// MintWith returns a bearer with roles and further claims: an agent's
// project and git_refs, a preferred_username.
func (i *Idp) MintWith(t testing.TB, claims map[string]any, roles ...string) string {
	t.Helper()
	s, err := i.sign(claims, roles...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (i *Idp) sign(claims map[string]any, roles ...string) (string, error) {
	c := jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"groups": roles,
	}
	for k, v := range claims {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	return tok.SignedString(i.key)
}

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied. A test without its
// database fails; it never skips.
func Database(t testing.TB) *db.Pool { return testdb.Database(t) }

// Bus records the events the service publishes.
type Bus struct {
	mu     sync.Mutex
	Events []eventstream.Event
}

// Publish records e.
func (b *Bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Events = append(b.Events, e)
	return e.ID, nil
}

// Names are the names of the events published so far.
func (b *Bus) Names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.Events))
	for i, e := range b.Events {
		out[i] = e.Name
	}
	return out
}

// Of are the events published so far under name.
func (b *Bus) Of(name string) []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []eventstream.Event
	for _, e := range b.Events {
		if e.Name == name {
			out = append(out, e)
		}
	}
	return out
}

// Reset forgets the events published so far.
func (b *Bus) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Events = nil
}

// Take returns the events published so far and forgets them, in one step.
func (b *Bus) Take() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.Events
	b.Events = nil
	return out
}

// Env is a running service.
type Env struct {
	URL     string
	Deps    *app.Deps
	Idp     *Idp
	Bus     *Bus
	Githost *Githost
	// StopStreams ends the live streams, as SIGTERM does.
	StopStreams context.CancelFunc
	// Register registers the service's routes, as the running server has
	// them, on another mux: the OpenAPI check's recorder.
	Register func(mux app.Mux)
}

// SealingKey is the tests' sealing key: 32 bytes.
var SealingKey = []byte("qits-release-tests-sealing-key-!")

func mustSealer(key []byte) *signingkeys.Sealer {
	s, err := signingkeys.NewSealer(key)
	if err != nil {
		panic(err)
	}
	return s
}

// BuilderNodeID is the id of the one node, workstation, that can be switched on for an
// image builder.
const BuilderNodeID = "00000000-0000-4000-8000-0000000000b1"

// Start runs the whole service for the test.
func Start(t testing.TB) *Env {
	t.Helper()
	idp := NewIdp(t)
	bus := &Bus{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	gh := NewGithost(t)
	pool := Database(t)
	pub := &events.Publisher{Bus: bus, Log: log}
	d := &app.Deps{
		Config: config.Config{Addr: "127.0.0.1:0", DBRetryDeadline: 15 * time.Second, GithostURL: gh.URL, FoldInterval: time.Hour},
		DB:     pool,
		Auth:   idp.Validator(),
		Bus:    bus,
		Log:    log,
		Requests: &requests.Service{
			DB: pool, Githost: githost.New(gh.URL, Tokens("service-bearer")), Log: log,
			Events: pub, GoModulePrefix: "qits.wohlben.eu", Projects: gh,
		},
		// The checkout's reads need its database only; the tests of
		// internal/checkout drive its steps.
		Checkout: &checkout.Service{DB: pool, Events: pub, Log: log},
		// The signing key (qits-4180), sealed under SealingKey.
		SigningKeys: &signingkeys.Service{DB: pool, Sealer: mustSealer(SealingKey), Events: pub, Domain: "wohlben.eu"},
	}
	// The nodes' image builders (qits-5760): the doors change the setting alone, as
	// nothing runs them here.
	d.Builders = &imagebuilder.Service{DB: pool, Logger: log, Names: func(context.Context) map[string]string {
		return map[string]string{BuilderNodeID: "workstation"}
	}}
	// The nodes at nodes-control (qits-5342): the list, for two nodes.
	nodes := nodehometest.New()
	nodes.Node("node-1", "workstation", 20000)
	nodes.Node("node-2", "ws-proof", 20000)
	d.Nodes = &nodehome.Service{DB: pool, Logger: log, API: nodes, Files: &nodehometest.Files{}}
	// The live streams, as main wires them.
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	d.Live = feed.New(ctx, pool, d.Requests, d.Checkout, log)
	d.Requests.OnChange, d.Checkout.OnChange = d.Live.Changed, d.Live.Changed
	go d.Live.Run(ctx)
	var probes health.Registry
	probes.AddReadiness("database", d.DB.Ping)
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)
	return &Env{
		StopStreams: stop,
		URL:         srv.URL, Deps: d, Idp: idp, Bus: bus, Githost: gh,
		Register: func(mux app.Mux) { server.Register(mux, d, &probes) },
	}
}
