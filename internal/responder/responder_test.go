package responder

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// current is the answers' state of a small estate: public ingress addresses,
// a CNAME to them, and three private hosts (two with a known VIP).
func current(authoritative bool) *Current {
	private := func(name, app string) records.SourceName {
		return records.SourceName{Name: name, Exposure: apigen.ExposurePrivate.String(), Service: "dev-" + app}
	}
	m, _ := records.FromSources("wohlben.eu", "dev", []records.ProjectSources{
		{Project: "nodes", Lists: []records.SourceList{{Names: []records.SourceName{
			{Name: "public.box", Exposure: apigen.ExposurePublic.String(), Addresses: []string{"46.224.171.33"}},
		}}}},
		{Project: "public", Lists: []records.SourceList{{Names: []records.SourceName{
			{Name: "qits", Exposure: apigen.ExposurePublic.String(), CNAME: "public.box.nodes.wohlben.eu"},
		}}}},
		{Project: "qits", Lists: []records.SourceList{{Names: []records.SourceName{
			private("ci", "qits-ci"), private("mirror", "qits-mirror"), private("docs", "qits-docs"),
		}}}},
	})
	vips := map[string]string{"dev-qits-ci": "10.231.0.3", "dev-qits-mirror": "10.231.0.9"}
	return &Current{
		Model: m, Authoritative: authoritative,
		VIP: func(alias string) (string, bool) {
			v, ok := vips[alias]
			return v, ok
		},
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
		// Neither apex nor node has a built-in record any more (qits-4989).
		{"wohlben.eu.", "forward", "REFUSED", 0},
		{"node.wohlben.eu.", "forward", "REFUSED", 0},
		{"public.box.nodes.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		{"qits.public.wohlben.eu.", "46.224.171.33", "46.224.171.33", TTL},
		// A private name: the service VIP in both views (qits-3261: no
		// edge, no tunnel address).
		{"CI.qits.wohlben.eu", "10.231.0.3", "10.231.0.3", ServiceTTL},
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
		if r.Rcode != dns.RcodeSuccess || !r.Authoritative || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "10.231.0.3" {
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

// A CNAME of a name source answers the addresses at its end, since the views
// answer addresses; AAAA answers the IPv6 addresses a source stated.
func TestTheTargetsOfANameSourceAreAnsweredWithAddresses(t *testing.T) {
	give := func(n string, s records.SourceName) records.SourceName {
		s.Name, s.Exposure = n, apigen.ExposurePrivate.String()
		return s
	}
	m, _ := records.FromSources("wohlben.eu", "dev", []records.ProjectSources{{Project: "acme", Lists: []records.SourceList{{Names: []records.SourceName{
		give("both", records.SourceName{Addresses: []string{"10.0.0.1", "10.0.0.2", "fd00::1"}}),
		give("six", records.SourceName{Addresses: []string{"fd00::2"}}),
		give("to-six", records.SourceName{CNAME: "six.acme.wohlben.eu"}),
		give("api", records.SourceName{Service: "dev-api"}),
		give("to-api", records.SourceName{CNAME: "api.acme.wohlben.eu"}),
		give("out", records.SourceName{CNAME: "www.example.org"}),
		give("gone", records.SourceName{CNAME: "gone.example.org"}),
		give("loop", records.SourceName{CNAME: "loop.acme.wohlben.eu"}),
	}}}}})
	c := &Current{Model: m, Authoritative: true,
		VIP: func(a string) (string, bool) { return "10.231.0.3", a == "dev-api" },
		Host: func(n string) ([]netip.Addr, bool) {
			if n == "www.example.org" {
				return []netip.Addr{netip.MustParseAddr("192.0.2.9")}, true
			}
			return nil, false
		}}
	s := &Server{View: Overlay, Addr: "127.0.0.1:0", Current: func() *Current { return c }}
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	for _, tc := range []struct{ name, a, aaaa string }{
		{"both", "10.0.0.1 10.0.0.2 30", "fd00::1 30"},
		{"six", "NOERROR", "fd00::2 30"},
		{"to-six", "NOERROR", "fd00::2 30"},
		{"to-api", "10.231.0.3 10", "NOERROR"},
		{"out", "192.0.2.9 30", "NOERROR"},
		{"gone", "SERVFAIL", "SERVFAIL"},
		{"loop", "SERVFAIL", "SERVFAIL"},
	} {
		for typ, want := range map[uint16]string{dns.TypeA: tc.a, dns.TypeAAAA: tc.aaaa} {
			q := new(dns.Msg)
			q.SetQuestion(tc.name+".acme.wohlben.eu.", typ)
			r, err := dns.Exchange(q, s.UDPAddr())
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, rr := range r.Answer {
				switch rr := rr.(type) {
				case *dns.A:
					got += rr.A.String() + " "
				case *dns.AAAA:
					got += rr.AAAA.String() + " "
				}
			}
			if len(r.Answer) > 0 {
				got += strconv.Itoa(int(r.Answer[0].Header().Ttl))
			} else {
				got = dns.RcodeToString[r.Rcode]
			}
			if got != want {
				t.Errorf("%s %s: %s, want %s", tc.name, dns.TypeToString[typ], got, want)
			}
		}
	}
}
