// Package responder answers DNS in two views (qits-3256 D1, D3): port 53 is
// the overlay view, for containers on qits-private; port 5300 the tunnel
// view, for WireGuard peers, behind a forwarder that hides the peer's
// address. The answer does not depend on the address a query arrived on, so
// both bind the wildcard.
//
//	class                     tunnel view (5300)      overlay view (53)
//	node, apex, public name   A node                  A node
//	private name              A service VIP           A service VIP
//	unknown name in the zone  forwarded upstream      REFUSED
//	name outside the zone     forwarded upstream      REFUSED
//
// Until the projection has read to the head of the log once, every name in
// the zone is SERVFAIL, so docker falls through to the next resolver. An
// unknown name is never NXDOMAIN: the records the owner keeps by hand still
// answer as public DNS answers them. A record type other than A is NOERROR
// with no answer, but for the IPv6 addresses a name source stated, which
// AAAA answers.
package responder

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// The answer TTLs: 30 s; at most 10 s for a name that
// answers a service VIP, so a recreated service is followed quickly.
const (
	TTL        = 30
	ServiceTTL = 10
)

// View is which of the two views a socket answers. A log record gets it as
// string(view): the bridge to OpenTelemetry writes a named type as
// "unhandled: (responder.View) tunnel".
type View string

// The views.
const (
	Overlay View = "overlay"
	Tunnel  View = "tunnel"
)

// Current is what the answers are made of, swapped whole on every reload.
type Current struct {
	Model *records.Model
	// Authoritative is true once the projection has read to the head of the
	// log.
	Authoritative bool
	// Node are the node's IPv4 addresses.
	Node []netip.Addr
	// VIP is a wire alias's service VIP.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a CNAME's target that Model does not hold.
	Host func(name string) ([]netip.Addr, bool)
}

// Answer is the outcome of one question.
type Answer struct {
	Rcode int
	// A are the addresses of the asked type: IPv4 for A, IPv6 for AAAA.
	A   []netip.Addr
	TTL uint32
	// Forward is true when the query goes upstream as it came.
	Forward bool
	// Authoritative is true for an answer from the zone.
	Authoritative bool
}

// String is the answer to an A question: "A <address>[,...]", "forwarded",
// or the rcode.
func (a Answer) String() string {
	switch {
	case a.Forward:
		return "forwarded"
	case a.Rcode != dns.RcodeSuccess:
		return dns.RcodeToString[a.Rcode]
	case len(a.A) == 0:
		return "NOERROR"
	}
	var s []string
	for _, ip := range a.A {
		s = append(s, ip.String())
	}
	return "A " + strings.Join(s, ",")
}

// Ask answers one question in view.
func (c *Current) Ask(view View, qname string, qtype uint16) Answer {
	name := strings.TrimRight(strings.ToLower(strings.TrimSpace(qname)), ".")
	unknown := Answer{Rcode: dns.RcodeRefused}
	if view == Tunnel {
		unknown = Answer{Forward: true}
	}
	if c == nil || c.Model == nil {
		if view == Tunnel {
			return unknown
		}
		return Answer{Rcode: dns.RcodeServerFailure}
	}
	if !c.Model.InZone(name) {
		return unknown
	}
	if !c.Authoritative {
		return Answer{Rcode: dns.RcodeServerFailure}
	}
	n, ok := c.Model.Lookup(name)
	if !ok {
		return unknown
	}
	all, service, err := c.Model.Resolve(n, records.Lookups{Node: c.Node, VIP: c.VIP, Host: c.Host})
	if err != nil {
		return Answer{Rcode: dns.RcodeServerFailure}
	}
	ans := Answer{Rcode: dns.RcodeSuccess, Authoritative: true}
	for _, a := range all {
		if qtype == dns.TypeA && a.Is4() || qtype == dns.TypeAAAA && a.Is6() {
			ans.A = append(ans.A, a)
		}
	}
	if len(ans.A) > 0 {
		ans.TTL = TTL
		if service {
			ans.TTL = ServiceTTL
		}
	}
	return ans
}

// Server answers one view on UDP and TCP.
type Server struct {
	View View
	// Addr is host:port; ":53" binds every address.
	Addr string
	// Current gives the answers' state.
	Current func() *Current
	// Upstreams are host:port resolvers the tunnel view forwards to; none
	// makes a forwarded name REFUSED.
	Upstreams []string
	// Timeout bounds one upstream exchange.
	Timeout time.Duration
	Log     *slog.Logger

	udp, tcp *dns.Server
	serving  sync.WaitGroup // the two serve loops
}

// Listen binds UDP and TCP and serves until Shutdown. It returns once both
// sockets are bound, or the first bind error.
func (s *Server) Listen() error {
	h := dns.HandlerFunc(s.serve)
	pc, err := net.ListenPacket("udp", s.Addr)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		_ = pc.Close()
		return err
	}
	s.udp = &dns.Server{PacketConn: pc, Handler: h}
	s.tcp = &dns.Server{Listener: ln, Handler: h}
	s.serving.Go(func() {
		if err := s.udp.ActivateAndServe(); err != nil && s.Log != nil {
			s.Log.Error("DNS socket stopped", "view", string(s.View), "network.transport", "udp", "error", err)
		}
	})
	s.serving.Go(func() {
		if err := s.tcp.ActivateAndServe(); err != nil && s.Log != nil {
			s.Log.Error("DNS socket stopped", "view", string(s.View), "network.transport", "tcp", "error", err)
		}
	})
	return nil
}

// UDPAddr is the bound UDP address (for a test that binds port 0).
func (s *Server) UDPAddr() string { return s.udp.PacketConn.LocalAddr().String() }

// TCPAddr is the bound TCP address.
func (s *Server) TCPAddr() string { return s.tcp.Listener.Addr().String() }

// Shutdown closes both sockets.
func (s *Server) Shutdown(ctx context.Context) {
	if s.udp != nil {
		_ = s.udp.ShutdownContext(ctx)
	}
	if s.tcp != nil {
		_ = s.tcp.ShutdownContext(ctx)
	}
}

func (s *Server) serve(w dns.ResponseWriter, req *dns.Msg) {
	resp := new(dns.Msg)
	if len(req.Question) != 1 {
		resp.SetRcodeFormatError(req)
		_ = w.WriteMsg(resp)
		return
	}
	if req.Opcode != dns.OpcodeQuery {
		resp.SetRcode(req, dns.RcodeNotImplemented)
		_ = w.WriteMsg(resp)
		return
	}
	q := req.Question[0]
	ans := s.Current().Ask(s.View, q.Name, q.Qtype)
	if ans.Forward {
		s.forward(w, req)
		return
	}
	resp.SetRcode(req, ans.Rcode)
	resp.Authoritative = ans.Authoritative
	for _, a := range ans.A {
		hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: ans.TTL}
		if a.Is4() {
			resp.Answer = append(resp.Answer, &dns.A{Hdr: hdr, A: a.AsSlice()})
		} else {
			resp.Answer = append(resp.Answer, &dns.AAAA{Hdr: hdr, AAAA: a.AsSlice()})
		}
	}
	if s.Log != nil && s.Log.Enabled(context.Background(), slog.LevelDebug) {
		s.Log.Debug("DNS query", "view", string(s.View), "network.transport", transport(w), "name", q.Name, "type", dns.TypeToString[q.Qtype], "from", w.RemoteAddr().String(),
			"rcode", dns.RcodeToString[ans.Rcode], "answers", len(ans.A))
	}
	_ = w.WriteMsg(resp)
}

// transport is what a query came over, "udp" or "tcp": the values of
// OpenTelemetry's network.transport.
func transport(w dns.ResponseWriter) string {
	if _, ok := w.RemoteAddr().(*net.TCPAddr); ok {
		return "tcp"
	}
	return "udp"
}

// forward relays a query to the upstreams in order and the first answer
// back as it came, rcode included, over the transport it arrived on. No
// upstream: REFUSED. Every upstream failing: SERVFAIL.
func (s *Server) forward(w dns.ResponseWriter, req *dns.Msg) {
	if len(s.Upstreams) == 0 {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = w.WriteMsg(resp)
		return
	}
	network := transport(w)
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	client := &dns.Client{Net: network, Timeout: timeout}
	var last error
	for _, upstream := range s.Upstreams {
		reply, _, err := client.Exchange(req, upstream)
		if err == nil && reply != nil {
			reply.Id = req.Id
			_ = w.WriteMsg(reply)
			return
		}
		last = err
	}
	if last == nil {
		last = errors.New("no answer")
	}
	if s.Log != nil {
		s.Log.Debug("DNS query: SERVFAIL, the upstream did not answer", "view", string(s.View), "network.transport", network, "name", req.Question[0].Name, "error", last)
	}
	resp := new(dns.Msg)
	resp.SetRcode(req, dns.RcodeServerFailure)
	_ = w.WriteMsg(resp)
}
