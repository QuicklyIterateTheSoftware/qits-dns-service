package responder

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// current is the answers' state of a small estate: one public host, one
// private host with target edge, one with target service, and qits-public's
// public name.
func current(authoritative bool) *Current {
	m := records.Build(records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev",
		Projects: map[string]bool{"qits": false},
		Deployments: []records.Deployment{
			{Environment: "dev", Application: "qits-landing", Host: "landing"},
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-mirror", Host: "mirror", Exposure: "private", Ingress: "direct"},
			{Environment: "dev", Application: "qits-docs", Host: "docs", Exposure: "private", Ingress: "direct"},
			{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private", PublicName: true},
		}}, nil)
	vips := map[string]string{"dev-qits-edge-private": "10.231.0.3", "dev-qits-mirror": "10.231.0.9"}
	return &Current{
		Model: m, Authoritative: authoritative,
		Node:   []netip.Addr{netip.MustParseAddr("46.224.171.33")},
		Tunnel: netip.MustParseAddr("100.96.0.1"),
		VIP: func(alias string) (string, bool) {
			v, ok := vips[alias]
			return v, ok
		},
		EdgeAliases: []string{"dev-qits-edge-overlay", "dev-qits-edge-private"},
	}
}

func a(ans Answer) string {
	if ans.Forward {
		return "forward"
	}
	if ans.Rcode != dns.RcodeSuccess {
		return dns.RcodeToString[ans.Rcode]
	}
	var out []string
	for _, ip := range ans.A {
		out = append(out, ip.String())
	}
	if len(out) == 0 {
		return "NOERROR"
	}
	return out[0]
}

// The D3 table, both views, as qits-3256 and its reconciliation state it.
func TestTheAnswersFollowTheRecordModel(t *testing.T) {
	c := current(true)
	for _, tc := range []struct {
		name, tunnel, overlay string
		ttl                   uint32
	}{
		{"wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		{"node.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		{"qits.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		{"idp.qits.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		{"public.qits.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		// target edge: the tunnel address; on the overlay the overlay edge's
		// VIP, else (as here, no overlay edge) the private edge's.
		{"CI.qits.wohlben.eu", "100.96.0.1", "10.231.0.3", TTL},
		// target service (ingress: direct): the service VIP in both views.
		{"mirror.qits.wohlben.eu.", "10.231.0.9", "10.231.0.9", ServiceTTL},
		// its VIP is not known: SERVFAIL rather than a guess.
		{"docs.qits.wohlben.eu.", "SERVFAIL", "SERVFAIL", 0},
		{"unknown.qits.wohlben.eu.", "forward", "REFUSED", 0},
		{"example.org.", "forward", "REFUSED", 0},
	} {
		tun, ov := c.Ask(Tunnel, tc.name, dns.TypeA), c.Ask(Overlay, tc.name, dns.TypeA)
		if a(tun) != tc.tunnel || a(ov) != tc.overlay {
			t.Errorf("%s: tunnel %s overlay %s, want %s and %s", tc.name, a(tun), a(ov), tc.tunnel, tc.overlay)
		}
		if tc.ttl != 0 && (tun.TTL != tc.ttl || ov.TTL != tc.ttl) {
			t.Errorf("%s: ttl %d/%d, want %d", tc.name, tun.TTL, ov.TTL, tc.ttl)
		}
	}
	if got := a(c.Ask(Overlay, "ci.qits.wohlben.eu.", dns.TypeAAAA)); got != "NOERROR" {
		t.Errorf("AAAA: %s", got)
	}
}

func TestEveryNameInTheZoneIsSERVFAILUntilTheProjectionIsAuthoritative(t *testing.T) {
	c := current(false)
	for _, view := range []View{Tunnel, Overlay} {
		if got := a(c.Ask(view, "qits.wohlben.eu.", dns.TypeA)); got != "SERVFAIL" {
			t.Errorf("%s: %s", view, got)
		}
	}
	if got := a(c.Ask(Tunnel, "example.org.", dns.TypeA)); got != "forward" {
		t.Errorf("a name outside the zone is still forwarded: %s", got)
	}
	if got := a((*Current)(nil).Ask(Overlay, "qits.wohlben.eu.", dns.TypeA)); got != "SERVFAIL" {
		t.Errorf("before the first load: %s", got)
	}
}

// upstream is a resolver that answers example.org with NXDOMAIN and an SOA,
// so a relayed answer is recognisable.
func upstream(t *testing.T) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeNameError)
		soa, _ := dns.NewRR("example.org. 300 IN SOA ns.example.org. host.example.org. 1 2 3 4 5")
		m.Ns = append(m.Ns, soa)
		_ = w.WriteMsg(m)
	})
	udp, tcp := &dns.Server{PacketConn: pc, Handler: h}, &dns.Server{Listener: ln, Handler: h}
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()
	t.Cleanup(func() { _ = udp.Shutdown(); _ = tcp.Shutdown() })
	return pc.LocalAddr().String()
}

func TestBothViewsAnswerOnUDPAndTCPAndTheTunnelForwards(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := current(true)
	up := upstream(t)
	views := map[View]*Server{
		Overlay: {View: Overlay, Addr: "127.0.0.1:0", Current: func() *Current { return c }, Log: log},
		Tunnel: {View: Tunnel, Addr: "127.0.0.1:0", Current: func() *Current { return c }, Upstreams: []string{up},
			Timeout: time.Second, Log: log},
	}
	for _, s := range views {
		if err := s.Listen(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Shutdown(context.Background()) })
	}
	ask := func(network, addr, name string) *dns.Msg {
		t.Helper()
		q := new(dns.Msg)
		q.SetQuestion(name, dns.TypeA)
		r, _, err := (&dns.Client{Net: network, Timeout: 2 * time.Second}).Exchange(q, addr)
		if err != nil {
			t.Fatal(err)
		}
		if r.Id != q.Id {
			t.Fatalf("id %d, asked %d", r.Id, q.Id)
		}
		return r
	}
	for _, network := range []string{"udp", "tcp"} {
		addr := views[Tunnel].UDPAddr()
		if network == "tcp" {
			addr = views[Tunnel].TCPAddr()
		}
		r := ask(network, addr, "ci.qits.wohlben.eu.")
		if r.Rcode != dns.RcodeSuccess || !r.Authoritative || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "100.96.0.1" {
			t.Fatalf("%s tunnel: %v", network, r)
		}
		r = ask(network, addr, "example.org.")
		if r.Rcode != dns.RcodeNameError || len(r.Ns) != 1 || r.Ns[0].Header().Rrtype != dns.TypeSOA {
			t.Fatalf("%s tunnel forward: the upstream's answer is relayed as it came: %v", network, r)
		}
		addr = views[Overlay].UDPAddr()
		if network == "tcp" {
			addr = views[Overlay].TCPAddr()
		}
		r = ask(network, addr, "ci.qits.wohlben.eu.")
		if len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "10.231.0.3" {
			t.Fatalf("%s overlay: %v", network, r)
		}
		if r = ask(network, addr, "example.org."); r.Rcode != dns.RcodeRefused {
			t.Fatalf("%s overlay outside the zone: %v", network, r)
		}
	}
}

func TestAnUpstreamThatDoesNotAnswerIsSERVFAIL(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0") // bound, never read
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	s := &Server{View: Tunnel, Addr: "127.0.0.1:0", Current: func() *Current { return current(true) },
		Upstreams: []string{pc.LocalAddr().String()}, Timeout: 200 * time.Millisecond}
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	q := new(dns.Msg)
	q.SetQuestion("example.org.", dns.TypeA)
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, s.UDPAddr())
	if err != nil || r.Rcode != dns.RcodeServerFailure {
		t.Fatal(r, err)
	}
}

func TestTheShadowComparisonListsTheNamesThatDiffer(t *testing.T) {
	c := current(true)
	// The edge: answers every name as this service does, but ci differently.
	edge := &Server{View: Overlay, Addr: "127.0.0.1:0", Current: func() *Current {
		e := current(true)
		e.EdgeAliases = []string{"nothing"}
		return e
	}}
	if err := edge.Listen(); err != nil {
		t.Fatal(err)
	}
	defer edge.Shutdown(context.Background())
	got := Compare(context.Background(), c, Overlay, edge.UDPAddr(), time.Second)
	var names []string
	for _, m := range got {
		names = append(names, m.Name)
	}
	if !slices.Equal(names, []string{"ci.qits.wohlben.eu"}) || got[0].DNS != "A 10.231.0.3" || got[0].Edge != "SERVFAIL" || got[0].Expected != "" {
		t.Fatalf("%+v", got)
	}
}

// The live difference of 2026-12-07: the edges serve qits-public's host as a
// private name (their own VIP on the overlay, the tunnel address on the
// tunnel); qits-dns serves it as public. Both views mark it expected.
func TestAPublicNameDifferenceIsMarkedExpected(t *testing.T) {
	c := current(true)
	edgeAnswers := func() *Current {
		e := current(true)
		m := records.Build(records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev",
			Projects: map[string]bool{"qits": false},
			Deployments: []records.Deployment{
				{Environment: "dev", Application: "qits-landing", Host: "landing"},
				{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
				{Environment: "dev", Application: "qits-mirror", Host: "mirror", Exposure: "private", Ingress: "direct"},
				{Environment: "dev", Application: "qits-docs", Host: "docs", Exposure: "private", Ingress: "direct"},
				{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private"},
			}}, nil)
		e.Model = m
		return e
	}
	for _, view := range []View{Overlay, Tunnel} {
		edge := &Server{View: view, Addr: "127.0.0.1:0", Current: edgeAnswers}
		if err := edge.Listen(); err != nil {
			t.Fatal(err)
		}
		got := Compare(context.Background(), c, view, edge.UDPAddr(), time.Second)
		edge.Shutdown(context.Background())
		if len(got) != 1 || got[0].Name != "public.qits.wohlben.eu" || got[0].View != view || got[0].Expected != records.ExpectedPublicName {
			t.Fatalf("%s: %+v", view, got)
		}
	}
}
