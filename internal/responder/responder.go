// Package responder answers DNS in two views (qits-3256 D1, D3): port 53 is
// the overlay view, for containers on qits-private; port 5300 the tunnel
// view, for WireGuard peers, behind a forwarder that hides the peer's
// address. The answer does not depend on the address a query arrived on, so
// both bind the wildcard.
//
//	class                     tunnel view (5300)      overlay view (53)
//	node, apex, public name   A node                  A node
//	private, target edge      A tunnel address        A VIP of the overlay edge, else the private edge
//	private, target service   A service VIP           A service VIP
//	unknown name in the zone  forwarded upstream      REFUSED
//	name outside the zone     forwarded upstream      REFUSED
//
// Until the projection has read to the head of the log once, every name in
// the zone is SERVFAIL, so docker falls through to the next resolver. An
// unknown name is never NXDOMAIN: the records the owner keeps by hand still
// answer as public DNS answers them. A record type other than A is NOERROR
// with no answer.
package responder

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// The answer TTLs: 30 s, as the edge's; at most 10 s for a name that
// answers a service VIP, so a recreated service is followed quickly.
const (
	TTL        = 30
	ServiceTTL = 10
)

// View is which of the two views a socket answers.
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
	// Tunnel is the private names' tunnel-view address.
	Tunnel netip.Addr
	// VIP is a wire alias's service VIP.
	VIP func(alias string) (string, bool)
	// EdgeAliases are the overlay view's answer for a private name with
	// target edge, in preference order: <env>-qits-edge-overlay, then
	// <env>-qits-edge-private.
	EdgeAliases []string
}

// Answer is the outcome of one question.
type Answer struct {
	Rcode int
	A     []netip.Addr
	TTL   uint32
	// Forward is true when the query goes upstream as it came.
	Forward bool
	// Authoritative is true for an answer from the zone.
	Authoritative bool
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
	addrs, ttl := c.addresses(view, n)
	if addrs == nil {
		return Answer{Rcode: dns.RcodeServerFailure}
	}
	if qtype != dns.TypeA {
		return Answer{Rcode: dns.RcodeSuccess, Authoritative: true}
	}
	return Answer{Rcode: dns.RcodeSuccess, A: addrs, TTL: ttl, Authoritative: true}
}

// addresses are n's A answers in view and their TTL; nil when not known.
func (c *Current) addresses(view View, n records.Name) ([]netip.Addr, uint32) {
	if n.Exposure != records.Private {
		if len(c.Node) == 0 {
			return nil, 0
		}
		return c.Node, TTL
	}
	if n.Target == records.TargetService {
		if a, ok := c.vip(n.Alias); ok {
			return []netip.Addr{a}, ServiceTTL
		}
		return nil, 0
	}
	if view == Tunnel {
		if !c.Tunnel.IsValid() {
			return nil, 0
		}
		return []netip.Addr{c.Tunnel}, TTL
	}
	for _, alias := range c.EdgeAliases {
		if a, ok := c.vip(alias); ok {
			return []netip.Addr{a}, TTL
		}
	}
	return nil, 0
}

func (c *Current) vip(alias string) (netip.Addr, bool) {
	if c.VIP == nil || alias == "" {
		return netip.Addr{}, false
	}
	s, ok := c.VIP(alias)
	if !ok {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(s)
	return a, err == nil && a.Is4()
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
	go func() {
		if err := s.udp.ActivateAndServe(); err != nil && s.Log != nil {
			s.Log.Error("DNS socket stopped", "view", s.View, "net", "udp", "error", err)
		}
	}()
	go func() {
		if err := s.tcp.ActivateAndServe(); err != nil && s.Log != nil {
			s.Log.Error("DNS socket stopped", "view", s.View, "net", "tcp", "error", err)
		}
	}()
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
		resp.Answer = append(resp.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ans.TTL},
			A:   a.AsSlice(),
		})
	}
	if s.Log != nil && s.Log.Enabled(context.Background(), slog.LevelDebug) {
		s.Log.Debug("DNS query", "view", s.View, "name", q.Name, "type", dns.TypeToString[q.Qtype], "from", w.RemoteAddr().String(),
			"rcode", dns.RcodeToString[ans.Rcode], "answers", len(ans.A))
	}
	_ = w.WriteMsg(resp)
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
	network := "udp"
	if _, ok := w.RemoteAddr().(*net.TCPAddr); ok {
		network = "tcp"
	}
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
		s.Log.Debug("DNS query: SERVFAIL, the upstream did not answer", "view", s.View, "name", req.Question[0].Name, "error", last)
	}
	resp := new(dns.Msg)
	resp.SetRcode(req, dns.RcodeServerFailure)
	_ = w.WriteMsg(resp)
}
