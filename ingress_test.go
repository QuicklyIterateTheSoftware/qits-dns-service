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
	"encoding/hex"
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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-dns-service/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

// Direct ingress (qits-3260): with the deployer's certificate the service
// serves TLS and checks every caller of its HTTP API itself, on the TLS port
// and on 8080, where the edge still proxies. The DNS ports are not HTTP and
// stay as they are. These tests run the whole service from its environment,
// as the binary does, with a fake idp that judges every credential (no
// bypass).

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	domain = "example.test"
	host   = "dns.qits." + domain
	node   = "46.224.171.33"
)

// schema makes a fresh schema on the package's Postgres and returns a
// database URL that uses it. With migrate, the service's migrations are
// applied and the projection counts as read to the head of the log, so the
// DNS views answer the names in the zone.
func schema(t *testing.T, migrate bool) string {
	t.Helper()
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+name+" cascade")
		admin.Close()
	})
	if _, err := admin.Exec(ctx, "create schema "+name); err != nil {
		t.Fatal(err)
	}
	url := dsn + "&currentSchema=" + name
	if migrate {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = name
		pool, err := db.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "update dns_state set reached_head_at = now()"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into dns_project (slug, project_id, present, supports_environments, event_id, occurred_at)
			values ('nodes', 'p-nodes', true, false, 'e-1', now())`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into dns_project_sources (slug, project_id, sources, event_id, occurred_at)
			values ('nodes', 'p-nodes', '[{"application":"nodes-control","path":"/nodes/api/names"}]', 'e-1', now())`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into dns_source_list (project, application, path, names, asked_at, tried_at)
			values ('nodes', 'nodes-control', '/nodes/api/names', '[{"name":"public.box","exposure":"public","addresses":["`+node+`"]}]', now(), now())`); err != nil {
			t.Fatal(err)
		}
	}
	return url
}

// environment sets everything run reads for a working service, behind the
// edge: no certificate. Every listener takes port 0, so a DNS view has one
// port for UDP and another for TCP. It returns the fake idp.
func environment(t *testing.T) *testkit.Idp {
	t.Helper()
	mainDB, esDB := schema(t, true), schema(t, false) // before QITS_DOMAIN changes: pgtest may read it
	idp := testkit.NewIdp(t)
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     domain,
		"QITS_ENVIRONMENT":                "dev",
		"QITS_TELEMETRY_ENDPOINT":         "",
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     testkit.OwnClientID,
		"QITS_RESOURCE_IDP_CLIENT_SECRET": testkit.OwnClientSecret,
		"QITS_RESOURCE_DB_URL":            mainDB,
		"QITS_RESOURCE_EVENTSTREAM_URL":   esDB,
		"QITS_EVENTSTREAM_ENABLED":        "false",
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_DNS_OVERLAY_LISTEN":         "127.0.0.1:0",
		"QITS_DNS_TUNNEL_LISTEN":          "127.0.0.1:0",
		"QITS_DNS_UPSTREAM":               "127.0.0.1:1",
		"QITS_DNS_HETZNER_API_URL":        "http://127.0.0.1:1/hetzner/v1/",
		"QITS_DNS_NODES_CONTROL_URL":      "",
		"QITS_TLS_CERT_FILE":              "",
		"QITS_TLS_KEY_FILE":               "",
		"QITS_SERVED_HOSTS":               "",
		"QITS_INGRESS_TLS_ENABLED":        "",
		"QITS_INGRESS_AUTH_ENABLED":       "",
		"QITS_INGRESS_CORS_ENABLED":       "",
	} {
		t.Setenv(k, v)
	}
	return idp
}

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
	idp := environment(t)
	crt, key := certificate(t)
	for k, v := range map[string]string{
		"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key,
		"QITS_SERVED_HOSTS": host + ",127.0.0.1",
		"QITS_HTTPS_ADDR":   "127.0.0.1:0",
	} {
		t.Setenv(k, v)
	}
	// qits-certificates is at an address that may not get the bearer, so
	// its fetch fails before a grant at the fake idp: the counts below are
	// the gate's.
	t.Setenv(tlscert.EnvURL, "https://127.0.0.1:1/certificates/api/public-certificate")
	t.Setenv(tlscert.EnvAllowedHosts, "")
	return idp
}

// serveBoth runs the service until the test ends and returns its plain and
// TLS base URLs ("" without TLS).
func serveBoth(t *testing.T) (string, string) {
	t.Helper()
	plain, secure, _ := serveAll(t)
	return plain, secure
}

// serveAll is serveBoth, and also returns the bound DNS views.
func serveAll(t *testing.T) (string, string, []*responder.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	type addrs struct {
		plain, secure net.Addr
		views         []*responder.Server
	}
	got := make(chan addrs, 1)
	done := make(chan error, 1)
	go func() {
		// Closed, so that the cleanup does not wait for an end the select
		// below has already read.
		defer close(done)
		done <- run(ctx, func(p, s net.Addr, v []*responder.Server) { got <- addrs{p, s, v} })
	}()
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
		return "http://" + a.plain.String(), secure, a.views
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("run did not start")
	}
	return "", "", nil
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

// Every caller of the HTTP API, in the credential form it sends, on both
// ports, with the gate on.
func TestDirectIngressAdmitsEveryCaller(t *testing.T) {
	idp := deployer(t)
	plain, secure := serveBoth(t)
	if secure == "" {
		t.Fatal("no TLS listener with the deployer's certificate")
	}
	system := idp.Mint(t, auth.RoleSystem)
	admin := idp.Mint(t, auth.RoleAdmin)
	agent := idp.Mint(t, auth.RoleAgent)
	target := `{"target":"service","reason":"test"}`

	for _, base := range []string{plain, secure} {
		// Open today, open after, each on its own: the deployer's probes
		// (health_path is /dns/q/health/live), the readiness probe, and the
		// API document.
		for _, p := range []string{"/dns/q/health", "/dns/q/health/live", "/dns/q/health/ready", "/dns/q/openapi"} {
			if r := send(t, "GET", base+p, nil); r.code != http.StatusOK {
				t.Fatalf("%s anonymous %s: %d %s", base, p, r.code, r.body)
			}
		}

		// No credential on a protected path: 401 at the gate, with both
		// challenges. Every /dns/api route needs a bearer, as before.
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/dns/api/records", ""}, {"GET", "/dns/api/shadow", ""},
			{"PUT", "/dns/api/targets/qits-ci", target},
		} {
			h := map[string]string{}
			if c.body != "" {
				h["body"] = c.body
			}
			r := send(t, c.method, base+c.path, h)
			ch := strings.Join(r.header.Values("WWW-Authenticate"), " | ")
			if r.code != http.StatusUnauthorized || !strings.Contains(ch, "Bearer") || !strings.Contains(ch, "Basic") {
				t.Fatalf("%s anonymous %s %s: %d %q", base, c.method, c.path, r.code, ch)
			}
		}

		// The qits CLI (`qits dns records|shadow`): a person's JWT on a
		// workstation, an agent container's QITS_TOKEN (a JWT or a
		// qits_tok_).
		for name, authorization := range map[string]string{
			"person JWT":       "Bearer " + admin,
			"agent JWT":        "Bearer " + agent,
			"Bearer qits_tok_": "Bearer " + testkit.LiveToken,
			"system JWT":       "Bearer " + system,
			"client pair":      basic(testkit.GrantClientID, testkit.GrantClientSecret),
		} {
			for _, p := range []string{"/dns/api/records", "/dns/api/shadow"} {
				if r := send(t, "GET", base+p, map[string]string{"Authorization": authorization}); r.code != http.StatusOK {
					t.Fatalf("%s %s %s: %d %s", base, name, p, r.code, r.body)
				}
			}
		}
		// An old CLI's `qits dns targets set|delete` (qits-3261): the route
		// is gone, so a valid credential passes the gate and gets 404.
		for name, bearer := range map[string]string{"admin": admin, "system": system} {
			if r := send(t, "PUT", base+"/dns/api/targets/qits-ci", map[string]string{"Authorization": "Bearer " + bearer, "body": target}); r.code != http.StatusNotFound {
				t.Fatalf("%s %s set: %d %s", base, name, r.code, r.body)
			}
			if r := send(t, "DELETE", base+"/dns/api/targets/qits-ci", map[string]string{"Authorization": "Bearer " + bearer}); r.code != http.StatusNotFound {
				t.Fatalf("%s %s delete: %d %s", base, name, r.code, r.body)
			}
		}

		// A wrong credential: 401.
		for name, authorization := range map[string]string{
			"wrong client secret": basic(testkit.GrantClientID, "wrong"),
			"unknown qits_tok_":   "Bearer qits_tok_unknown",
			"forged JWT":          "Bearer a.b.c",
		} {
			if r := send(t, "GET", base+"/dns/api/records", map[string]string{"Authorization": authorization}); r.code != http.StatusUnauthorized {
				t.Fatalf("%s %s: %d", base, name, r.code)
			}
		}

		// CORS: preflight before the gate; a foreign page gets no CORS header.
		pre := send(t, "OPTIONS", base+"/dns/api/records", map[string]string{
			"Origin": "https://projects.qits." + domain, "Access-Control-Request-Method": "GET",
			"Access-Control-Request-Headers": "authorization"})
		if pre.code != http.StatusNoContent || pre.header.Get("Access-Control-Allow-Origin") != "https://projects.qits."+domain {
			t.Fatalf("%s preflight: %d %v", base, pre.code, pre.header)
		}
		foreign := send(t, "GET", base+"/dns/api/records", map[string]string{"Authorization": "Bearer " + admin, "Origin": "https://evil.example"})
		if foreign.code != http.StatusOK || foreign.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s foreign origin: %d %v", base, foreign.code, foreign.header)
		}
	}

	// TLS: HTTP/2 is offered, and a name this service does not serve gets 421.
	if r := send(t, "GET", secure+"/dns/q/health/live", map[string]string{"Host": host}); r.code != http.StatusOK || r.proto != "HTTP/2.0" {
		t.Fatalf("own name: %d %s", r.code, r.proto)
	}
	if r := send(t, "GET", secure+"/dns/q/health/live", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign name: %d", r.code)
	}
	// 421 is the TLS listener's only: on 8080 the edge proxies with any Host.
	if r := send(t, "GET", plain+"/dns/q/health/live", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusOK {
		t.Fatalf("foreign name on 8080: %d", r.code)
	}
}

// The DNS ports are not HTTP: the gate never sees them. With TLS and the
// gate on, both views answer on UDP and TCP with no credential of any kind,
// as before.
func TestTheDNSPortsAnswerWithoutACredential(t *testing.T) {
	deployer(t)
	_, secure, views := serveAll(t)
	if secure == "" {
		t.Fatal("no TLS listener with the deployer's certificate")
	}
	if len(views) != 2 || views[0].View != responder.Overlay || views[1].View != responder.Tunnel {
		t.Fatalf("not the overlay and the tunnel view: %v", views)
	}
	for _, v := range views {
		for network, addr := range map[string]string{"udp": v.UDPAddr(), "tcp": v.TCPAddr()} {
			q := new(dns.Msg)
			q.SetQuestion("public.box.nodes."+domain+".", dns.TypeA)
			res, _, err := (&dns.Client{Net: network, Timeout: 5 * time.Second}).Exchange(q, addr)
			if err != nil {
				t.Fatalf("%s %s: %v", v.View, network, err)
			}
			if res.Rcode != dns.RcodeSuccess || len(res.Answer) != 1 || res.Answer[0].(*dns.A).A.String() != node {
				t.Fatalf("%s %s: %v", v.View, network, res)
			}
		}
	}
}

// idp out of reach: a credential that needs idp is 503, never 401. Each
// waits out the gate's idp retry window, so the plain port only.
func TestDirectIngressAnswers503WhileIdpIsAway(t *testing.T) {
	idp := deployer(t)
	plain, _ := serveBoth(t)
	idp.Close()
	for _, h := range []string{basic(testkit.GrantClientID, testkit.GrantClientSecret), "Bearer " + testkit.LiveToken} {
		r := send(t, "GET", plain+"/dns/api/records", map[string]string{"Authorization": h})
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
				r := send(t, "GET", base+"/dns/api/records", map[string]string{"Authorization": basic(testkit.GrantClientID, testkit.GrantClientSecret)})
				if r.code != http.StatusUnauthorized || idp.Grants.Load() != 0 {
					t.Fatalf("%s client pair: %d, grants %d", base, r.code, idp.Grants.Load())
				}
				if r := send(t, "GET", base+"/dns/api/records", nil); r.code != http.StatusUnauthorized {
					t.Fatalf("%s anonymous: %d", base, r.code)
				}
				if r := send(t, "GET", base+"/dns/api/records", map[string]string{"Authorization": "Bearer " + idp.Mint(t, auth.RoleAgent)}); r.code != http.StatusOK {
					t.Fatalf("%s JWT: %d", base, r.code)
				}
				if r := send(t, "GET", base+"/dns/q/health/live", nil); r.code != http.StatusOK {
					t.Fatalf("%s live: %d", base, r.code)
				}
			}
			if c.tls {
				return
			}
			pre := send(t, "OPTIONS", plain+"/dns/api/records", map[string]string{
				"Origin": "https://projects.qits." + domain, "Access-Control-Request-Method": "GET"})
			if pre.header.Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("CORS without the certificate: %v", pre.header)
			}
		})
	}
}

// What run cannot have stops it at start, naming it: half a certificate
// pair, a pair that does not load, no idp client. There is no setting that
// lets it start without them.
func TestRunRefusesToStart(t *testing.T) {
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
		}, "not a usable certificate pair"},
		{"a certificate file that cannot be read", func(t *testing.T) map[string]string {
			_, key := certificate(t)
			return map[string]string{"QITS_TLS_CERT_FILE": filepath.Join(t.TempDir(), "none"), "QITS_TLS_KEY_FILE": key}
		}, "QITS_TLS_CERT_FILE"},
		{"no idp client", func(*testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_IDP_CLIENT_ID": ""}
		}, auth.ErrNotConfigured.Error()},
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
			err := run(context.Background(), func(_, _ net.Addr, _ []*responder.Server) { called.Store(true) })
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
	crt, key := certificate(t)
	resolve := func(env map[string]string) (bool, bool, bool, error) {
		for _, k := range []string{"QITS_TLS_CERT_FILE", "QITS_TLS_KEY_FILE", "QITS_INGRESS_TLS_ENABLED",
			"QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"} {
			t.Setenv(k, "")
		}
		t.Setenv("QITS_DOMAIN", domain)
		for k, v := range env {
			t.Setenv(k, v)
		}
		cfg, err := config.Load()
		if err != nil {
			return false, false, false, err
		}
		src, err := certificateFromEnv(cfg, fixedToken("t"))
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
