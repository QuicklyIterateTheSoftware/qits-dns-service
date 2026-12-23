// Package testkit runs the service in a test: a fake idp that mints real
// RS256 bearers, a fresh schema of the package's embedded Postgres, and the
// HTTP surface over the real engine. A test package that uses a database
// calls Main from its TestMain. No auth bypass: every call carries a bearer
// the fake idp signed.
package testkit

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/compare"
	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/server"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
	"qits.wohlben.eu/qits-dns-service/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// Main runs a test binary with the package's embedded Postgres.
func Main(m *testing.M) { os.Exit(pgtest.Run(m)) }

// Logger discards unless the test runs verbose.
func Logger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Idp is a fake qits-idp: discovery and JWKS, and Mint for bearers. For
// the gate (qits-3260) it also has the client-credentials grant, which
// accepts only GrantClient, and token introspection, which answers only the
// service's own client (OwnClient) and knows only LiveToken. Every
// credential is judged here: there is no bypass.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	// Grants and Introspections count the calls to those two APIs; Grants
	// leaves out the service's own client.
	Grants, Introspections atomic.Int32
	srv                    *httptest.Server
}

// Close stops the fake idp before the test ends: idp out of reach.
func (i *Idp) Close() { i.srv.Close() }

// The credentials the fake idp knows for the gate.
const (
	// GrantClientID and GrantClientSecret are a client pair: the grant
	// answers a qits:system JWT for them.
	GrantClientID, GrantClientSecret = "ci-client", "ci-secret"
	// OwnClientID and OwnClientSecret are the service's own idp client, the
	// only one allowed to introspect.
	OwnClientID, OwnClientSecret = "dev-qits-dns", "secret"
	// LiveToken is the one qits_tok_ value introspection knows. It stands
	// for a qits:agent JWT, as an agent container's QITS_TOKEN does.
	LiveToken = "qits_tok_live"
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
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if id == OwnClientID && secret == OwnClientSecret {
			// The service's own bearer (the zone calls): not a caller's grant.
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": idp.mint(auth.RoleSystem), "token_type": "Bearer", "expires_in": 3600})
			return
		}
		idp.Grants.Add(1)
		if r.FormValue("grant_type") != "client_credentials" || id != GrantClientID || secret != GrantClientSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": idp.mint(auth.RoleSystem), "token_type": "Bearer", "expires_in": 3600})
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
		if in.Token != LiveToken {
			http.Error(w, "unknown token", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": idp.mint(auth.RoleAgent), "expiresIn": 3600})
	})
	return idp
}

// Mint returns a bearer with roles.
func (i *Idp) Mint(t testing.TB, roles ...string) string {
	t.Helper()
	s, err := i.sign(roles)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// mint signs a bearer with roles; the idp's own handlers use it.
func (i *Idp) mint(roles ...string) string {
	s, _ := i.sign(roles)
	return s
}

func (i *Idp) sign(roles []string) (string, error) {
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"groups": roles,
	})
	tok.Header["kid"] = "k1"
	return tok.SignedString(i.key)
}

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Config is a test service's configuration.
func Config() config.Config {
	return config.Config{Domain: "wohlben.eu", Environment: "dev", ZoneMode: config.Shadow,
		NodeAddress: []string{"46.224.171.33"}, NodeAddressSetting: config.NodeAddressKey}
}

// Env is a running service.
type Env struct {
	URL        string
	Idp        *Idp
	DB         *db.Pool
	Engine     *engine.Engine
	Projection *projection.Projection
	Reconciler *zone.Reconciler
	Comparer   *compare.Comparer
	// VIPs is what the fake container resolver answers: alias to address.
	VIPs map[string]string
	// Register registers the routes on another mux: the OpenAPI check's
	// recorder.
	Register func(mux api.Mux)
}

// Start runs the service for the test, with zone as its Hetzner zone.
func Start(t testing.TB, records zone.Records) *Env {
	t.Helper()
	pool := Database(t)
	idp := NewIdp(t)
	log := Logger()
	env := &Env{Idp: idp, DB: pool, VIPs: map[string]string{}}
	lookup := func(_ context.Context, name string) ([]netip.Addr, error) {
		if v, ok := env.VIPs[name]; ok {
			return []netip.Addr{netip.MustParseAddr(v)}, nil
		}
		return nil, nil
	}
	vips := &resolve.VIPs{Log: log, Lookup: lookup}
	eng := &engine.Engine{Config: Config(), VIPs: vips, Log: log}
	proj := &projection.Projection{DB: pool, Log: log, Changed: eng.Poke}
	eng.Projection = proj
	rec := &zone.Reconciler{Input: eng.Input, Zone: func(context.Context) (zone.Records, error) { return records, nil }, Log: log}
	eng.Reconciler = rec
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	comparer := &compare.Comparer{Engine: eng, Projection: proj, Log: log,
		VIPs: &resolve.Addresses{Lookup: lookup}, Hosts: &resolve.Addresses{Lookup: lookup, Network: "ip"}}
	deps := &api.Deps{Engine: eng, Reconciler: rec, Comparer: comparer, Middleware: (&auth.Validator{IdpURL: idp.URL}).Middleware,
		ZoneMode: config.Shadow, Log: log}
	var probes health.Registry
	srv := httptest.NewServer(server.New(deps, &probes))
	t.Cleanup(srv.Close)
	env.URL, env.Engine, env.Projection, env.Reconciler, env.Comparer = srv.URL, eng, proj, rec, comparer
	env.Register = func(mux api.Mux) { server.Register(mux, deps, &probes) }
	return env
}

// Request sends a request with bearer (none when empty) and returns the
// response and its body.
func (e *Env) Request(t testing.TB, method, path, bearer, body string) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// Reset empties the projection and forgets the VIPs, for
// the next provider state.
func (e *Env) Reset(t testing.TB) {
	t.Helper()
	_, err := e.DB.Exec(context.Background(),
		"truncate dns_deployment, dns_project, dns_project_sources, dns_source_list, dns_given_name; update dns_state set reached_head_at = null")
	if err != nil {
		t.Fatal(err)
	}
	clear(e.VIPs)
	e.Comparer.Forget()
	if err := e.Engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// MemoryZone is a zone held in memory.
type MemoryZone struct {
	RRSets map[string]zone.RRSet
}

// NewZone is an empty zone.
func NewZone() *MemoryZone { return &MemoryZone{RRSets: map[string]zone.RRSet{}} }

// Put stores an owned RRSet.
func (z *MemoryZone) Put(name, typ, exposure string, values ...string) {
	z.RRSets[name+"/"+typ] = zone.RRSet{Name: name, Type: typ, TTL: zone.TTL, Labels: map[string]string{zone.OwnerLabel: exposure}, Values: values}
}

// Owned implements zone.Records.
func (z *MemoryZone) Owned(context.Context) ([]zone.RRSet, error) {
	var out []zone.RRSet
	for _, r := range z.RRSets {
		if r.Owned() {
			out = append(out, r)
		}
	}
	return out, nil
}

// Get implements zone.Records.
func (z *MemoryZone) Get(_ context.Context, name, typ string) (*zone.RRSet, error) {
	if r, ok := z.RRSets[name+"/"+typ]; ok {
		return &r, nil
	}
	return nil, nil
}

// Create implements zone.Records.
func (z *MemoryZone) Create(_ context.Context, name, typ string, values []string, exposure string) error {
	z.Put(name, typ, exposure, values...)
	return nil
}

// SetRecords implements zone.Records.
func (z *MemoryZone) SetRecords(_ context.Context, name, typ string, values []string) error {
	r := z.RRSets[name+"/"+typ]
	r.Values = values
	z.RRSets[name+"/"+typ] = r
	return nil
}

// ChangeTTL implements zone.Records.
func (z *MemoryZone) ChangeTTL(_ context.Context, name, typ string) error {
	r := z.RRSets[name+"/"+typ]
	r.TTL = zone.TTL
	z.RRSets[name+"/"+typ] = r
	return nil
}

// SetLabels implements zone.Records.
func (z *MemoryZone) SetLabels(_ context.Context, name, typ string, labels map[string]string) error {
	r := z.RRSets[name+"/"+typ]
	r.Labels = labels
	z.RRSets[name+"/"+typ] = r
	return nil
}

// Delete implements zone.Records.
func (z *MemoryZone) Delete(_ context.Context, name, typ string) error {
	delete(z.RRSets, name+"/"+typ)
	return nil
}
