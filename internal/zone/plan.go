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

// Plan is what one pass converges on, in write order: the node first, the
// private hosts, the CNAMEs once the node is in place, the apex.
type Plan struct {
	Node     []Want
	Privates []Want
	CNAMEs   []Want
	// Others are the CNAMEs a name source gave to another name than the node.
	Others []Want
	Apex   []Want
	// Reserved are names that are neither written nor deleted: what they
	// answer is not known now.
	Reserved map[string]bool
	// PublicActive is false without a node address: no record that leads to
	// the node is written, and no public one deleted.
	PublicActive bool
}

// Wants are every want, in write order.
func (p Plan) Wants() []Want {
	return slices.Concat(p.Node, p.Privates, p.CNAMEs, p.Others, p.Apex)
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
	// Node are the parsed node addresses (NodeAddresses); empty, the public
	// half is inactive.
	Node []string
	// VIP is a wire alias's service VIP, false while unknown.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a CNAME's target outside the model.
	Host func(name string) ([]netip.Addr, bool)
}

// MakePlan is the whole desired state of model: the node and the apex with
// the node's addresses, a CNAME to node.<domain>. per name that leads to the
// node, an A per service with its VIP, the addresses and the CNAMEs the name
// sources state. A name whose answer is not known now is reserved.
func MakePlan(model *records.Model, in Inputs) Plan {
	p := Plan{Reserved: map[string]bool{}, PublicActive: len(in.Node) > 0}
	if p.PublicActive {
		p.Node = addressWants(records.NodeLabel, in.Node, apigen.ExposurePublic)
		p.Apex = addressWants(records.Apex, in.Node, apigen.ExposurePublic)
	}
	lookups := records.Lookups{VIP: in.VIP, Host: in.Host}
	for _, a := range in.Node {
		if ip, err := netip.ParseAddr(a); err == nil {
			lookups.Node = append(lookups.Node, ip)
		}
	}
	for _, n := range model.Names {
		if n.Kind == records.KindNode || n.Kind == records.KindApex {
			continue
		}
		addresses, _, err := model.Resolve(n, lookups)
		if err != nil {
			p.Reserved[n.Name] = true
			continue
		}
		switch n.Target {
		case apigen.RecordTargetAddresses:
			p.Privates = append(p.Privates, addressWants(n.Name, n.Addresses, n.Exposure)...)
		case apigen.RecordTargetService:
			p.Privates = append(p.Privates, Want{n.Name, "A", []string{addresses[0].String()}, n.Exposure})
		case apigen.RecordTargetCname:
			p.Others = append(p.Others, Want{n.Name, "CNAME", []string{n.CNAME + "."}, n.Exposure})
		default:
			p.CNAMEs = append(p.CNAMEs, Want{n.Name, "CNAME", []string{records.NodeLabel + "." + model.Domain + "."}, n.Exposure})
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

// NodeAddresses reads the node address setting: trimmed, lower case,
// de-duplicated, each kept only when it is an IPv4 or IPv6 literal. Nothing
// is looked up. invalid, when not nil, is told each value that is neither.
func NodeAddresses(stated []string, invalid func(string)) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range stated {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" || seen[v] {
			continue
		}
		a, err := netip.ParseAddr(v)
		if err != nil || a.Zone() != "" {
			if invalid != nil {
				invalid(v)
			}
			continue
		}
		seen[v] = true
		out = append(out, v)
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
