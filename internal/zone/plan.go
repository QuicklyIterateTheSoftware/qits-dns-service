package zone

import (
	"net/netip"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// Want is one RRSet the plan wants. Name is relative to the zone.
type Want struct {
	Name     string
	Type     string
	Values   []string
	Exposure apigen.Exposure
}

// Plan is what one pass converges on, in write order: the addresses first
// (services and stated addresses, so any CNAME target is in place), then the
// CNAMEs (deepest name first).
type Plan struct {
	// Domain is the zone.
	Domain string
	// Addresses are the A and AAAA wants (services and stated addresses).
	Addresses []Want
	// CNAMEs are the CNAME wants.
	CNAMEs []Want
	// Reserved are names that are neither written nor deleted: what they
	// answer is not known now.
	Reserved map[string]bool
}

// Wants are every want, in write order.
func (p Plan) Wants() []Want {
	return slices.Concat(p.Addresses, p.CNAMEs)
}

// Names are every wanted or reserved name.
func (p Plan) Names() map[string]bool {
	out := map[string]bool{}
	for n := range p.Reserved {
		out[n] = true
	}
	for _, w := range p.Wants() {
		out[w.Name] = true
	}
	return out
}

// Inputs are what a plan is made of besides the model.
type Inputs struct {
	// VIP is a wire alias's service VIP, false while unknown.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a CNAME's target outside the model.
	Host func(name string) ([]netip.Addr, bool)
}

// MakePlan is the whole desired state of model: an A per service with its VIP,
// the addresses and the CNAMEs the name sources state. A name whose answer is
// not known now is reserved.
func MakePlan(model *records.Model, in Inputs) Plan {
	p := Plan{Domain: model.Domain, Reserved: map[string]bool{}}
	lookups := records.Lookups{VIP: in.VIP, Host: in.Host}
	for _, n := range model.Names {
		addresses, _, err := model.Resolve(n, lookups)
		if err != nil {
			p.Reserved[n.Name] = true
			continue
		}
		switch n.Target {
		case apigen.RecordTargetAddresses:
			p.Addresses = append(p.Addresses, addressWants(n.Name, n.Addresses, n.Exposure)...)
		case apigen.RecordTargetService:
			p.Addresses = append(p.Addresses, Want{n.Name, "A", []string{addresses[0].String()}, n.Exposure})
		case apigen.RecordTargetCname:
			p.CNAMEs = append(p.CNAMEs, Want{n.Name, "CNAME", []string{n.CNAME + "."}, n.Exposure})
		}
	}
	return p
}

// addressWants are the A and the AAAA RRSet of name.
func addressWants(name string, addresses []string, exposure apigen.Exposure) []Want {
	var v4, v6 []string
	for _, a := range addresses {
		if strings.Contains(a, ":") {
			v6 = append(v6, a)
		} else {
			v4 = append(v4, a)
		}
	}
	var out []Want
	if len(v4) > 0 {
		out = append(out, Want{name, "A", v4, exposure})
	}
	if len(v6) > 0 {
		out = append(out, Want{name, "AAAA", v6, exposure})
	}
	return out
}

// privateRecord reports whether an owned RRSet holds a private name's
// address: its label says so (every writer of a private record sets it), or a
// value is an address nobody reaches from the internet, unless it is the
// wanted one.
func privateRecord(rr RRSet, wanted []string) bool {
	if rr.Exposure() == apigen.ExposurePrivate {
		return true
	}
	for _, v := range rr.Values {
		a, err := netip.ParseAddr(strings.TrimSpace(v))
		if err == nil && (a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || sharedRange.Contains(a)) && !slices.Contains(wanted, a.String()) {
			return true
		}
	}
	return false
}

// sharedRange is RFC 6598's, which the tunnel addresses come from.
var sharedRange = netip.MustParsePrefix("100.64.0.0/10")

// cnameTargets are the names of the zone, spelled relative to it, that the
// owned CNAMEs point at.
func cnameTargets(owned []RRSet, domain string) map[string]bool {
	out := map[string]bool{}
	for _, rr := range owned {
		if !rr.Owned() || !strings.EqualFold(rr.Type, "CNAME") {
			continue
		}
		for v := range normalised("CNAME", rr.Values) {
			if v == domain {
				v = records.Apex
			}
			out[strings.TrimSuffix(v, "."+domain)] = true
		}
	}
	return out
}

// conflicting are the types that cannot stand beside typ at one name:
// everything for a CNAME, a CNAME for an address. withSelf adds typ itself:
// the collision lookup's list.
func conflicting(typ string, withSelf bool) []string {
	var out []string
	for _, other := range []string{"A", "AAAA", "CNAME"} {
		clash := typ == "CNAME" || other == "CNAME"
		if other == typ {
			if withSelf {
				out = append(out, other)
			}
		} else if clash {
			out = append(out, other)
		}
	}
	return out
}

// same reports whether two value lists say the same, as a set, read the way
// the zone reads them.
func same(typ string, a, b []string) bool {
	na, nb := normalised(typ, a), normalised(typ, b)
	if len(na) != len(nb) {
		return false
	}
	for v := range na {
		if !nb[v] {
			return false
		}
	}
	return true
}

func normalised(typ string, values []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		switch typ {
		case "CNAME":
			v = strings.TrimSuffix(v, ".")
		case "AAAA":
			if a, err := netip.ParseAddr(v); err == nil && a.Is6() {
				v = a.String()
			}
		}
		out[v] = true
	}
	return out
}
