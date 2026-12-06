package responder

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// Mismatch is one name whose answer here differs from the edge's.
type Mismatch struct {
	Name string `json:"name"`
	View View   `json:"view"`
	// DNS is this service's answer, Edge the edge's: "A <address>[,...]",
	// "NOERROR" with no address, or the rcode.
	DNS  string `json:"dns"`
	Edge string `json:"edge"`
}

// Compare asks edge (host:port, the overlay edge's VIP on 53) for the A
// record of every name of cur and returns the names whose answer differs
// from this service's overlay view (qits-3256 D8). A name the edge does not
// answer at all is a mismatch too.
func Compare(ctx context.Context, cur *Current, edge string, timeout time.Duration) []Mismatch {
	out := []Mismatch{}
	if cur == nil || cur.Model == nil || edge == "" {
		return out
	}
	client := &dns.Client{Net: "udp", Timeout: timeout}
	for _, n := range cur.Model.Names {
		if ctx.Err() != nil {
			break
		}
		mine := describe(cur.Ask(Overlay, n.FQDN, dns.TypeA))
		q := new(dns.Msg)
		q.SetQuestion(dns.Fqdn(n.FQDN), dns.TypeA)
		theirs := "no answer"
		if reply, _, err := client.ExchangeContext(ctx, q, edge); err == nil && reply != nil {
			var addrs []string
			for _, rr := range reply.Answer {
				if a, ok := rr.(*dns.A); ok {
					addrs = append(addrs, a.A.String())
				}
			}
			theirs = format(reply.Rcode, addrs)
		}
		if mine != theirs {
			out = append(out, Mismatch{Name: n.FQDN, View: Overlay, DNS: mine, Edge: theirs})
		}
	}
	return out
}

func describe(a Answer) string {
	if a.Forward {
		return "forwarded"
	}
	var addrs []string
	for _, ip := range a.A {
		addrs = append(addrs, ip.String())
	}
	return format(a.Rcode, addrs)
}

func format(rcode int, addrs []string) string {
	if rcode != dns.RcodeSuccess {
		return dns.RcodeToString[rcode]
	}
	if len(addrs) == 0 {
		return "NOERROR"
	}
	slices.Sort(addrs)
	return fmt.Sprintf("A %s", strings.Join(addrs, ","))
}
