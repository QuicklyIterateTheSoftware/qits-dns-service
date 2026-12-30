package nodescontrol

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func TestListServicesAndShares(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/nodes/api/services":
			_, _ = w.Write([]byte(`[{"id":"1","swarm":"s1","name":"dev-api","wanted":"running","state":"running","requestedAt":"2026-01-01T00:00:00Z","live":{"networks":[{"name":"qits-private","address":"10.231.0.7"}],"updatedAt":"2026-01-01T00:00:00Z"}}]`))
		case "/nodes/api/shares":
			_, _ = w.Write([]byte(`{"shares":[{"network":"qits-private","subnet":"10.231.0.0/20","state":"working"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "", staticToken("tok-1"))
	svcs, err := c.ListServices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok-1" {
		t.Fatalf("auth header = %q", gotAuth)
	}
	if len(svcs) != 1 || svcs[0].Name == nil || *svcs[0].Name != "dev-api" || svcs[0].Live == nil || len(svcs[0].Live.Networks) != 1 || svcs[0].Live.Networks[0].Address != "10.231.0.7" {
		t.Fatalf("unexpected services: %+v", svcs)
	}

	shares, err := c.ListShares(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(shares) != 1 || shares[0].Network != "qits-private" || shares[0].Subnet == nil || *shares[0].Subnet != "10.231.0.0/20" {
		t.Fatalf("unexpected shares: %+v", shares)
	}
}

// TestNameWaits reads the label as nodes-control sends it: only "true" means
// that the copy waits, and no labels at all never do.
func TestNameWaits(t *testing.T) {
	for live, want := range map[string]bool{
		`{"labels":{"qits.platform.deployments.name-waits":"true"}}`:         true,
		`{"labels":{"qits.platform.deployments.name-waits":"false"}}`:        false,
		`{"labels":{"qits.platform.deployments.application":"dev:example"}}`: false,
		`{"labels":{}}`:   false,
		`{"labels":null}`: false,
		`{}`:              false,
		`null`:            false,
	} {
		var s Service
		if err := json.Unmarshal([]byte(`{"live":`+live+`}`), &s); err != nil {
			t.Fatal(err)
		}
		if got := s.NameWaits(); got != want {
			t.Errorf("live %s: waits = %v, want %v", live, got, want)
		}
	}
}

func TestProblemDecoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"unavailable","message":"database down"}`))
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "", staticToken("tok-1"))
	_, err := c.ListServices(t.Context())
	var p *Problem
	if !errors.As(err, &p) || p.Status != http.StatusServiceUnavailable || p.Code != "unavailable" || p.Message != "database down" {
		t.Fatalf("got err = %v", err)
	}
}

// TestAliasDialerUsesTLSServerName verifies that dialing via the Docker wire
// alias still presents and verifies TLS for nodes.<domain>, avoiding a circular
// DNS dependency on qits-dns itself.
func TestAliasDialerUsesTLSServerName(t *testing.T) {
	cert, pool := selfSignedCert(t, "nodes.example.test")
	var gotSNI string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// BaseURL uses the unresolvable nodes.example.test host; alias points to the
	// local TLS test server's address.
	c := New("https://nodes.example.test", srv.Listener.Addr().String(), staticToken("tok-1"))
	ht := c.HTTP.Transport.(*httpx.Transport).Base.(*http.Transport)
	ht.TLSClientConfig = &tls.Config{RootCAs: pool}

	svcs, err := c.ListServices(t.Context())
	if err != nil {
		t.Fatalf("ListServices via alias failed: %v", err)
	}
	if len(svcs) != 0 {
		t.Fatalf("expected empty list, got %+v", svcs)
	}
	if gotSNI != "nodes.example.test" {
		t.Fatalf("TLS ServerName = %q, want nodes.example.test", gotSNI)
	}
}

func selfSignedCert(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}
