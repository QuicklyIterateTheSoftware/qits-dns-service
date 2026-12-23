package zone

import (
	"net/netip"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// Want is one RRSet the plan wants. Name is relative to the zone.
type Want struct {
	Name     string
	Type     string
	Values   []string
	Exposure string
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
	// Reserved are names that are neither written nor deleted: node while a
	// project claims it, and a private name whose service VIP is not known.
	Reserved map[string]bool
	// PublicActive is false without a node address: no public record is
	// written or deleted.
	PublicActive bool
	// PrivateActive is false without VIPs (the seed pass): no private
	// record is written or deleted.
	PrivateActive bool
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
	// VIP is a wire alias's service VIP, false while unknown: what a private
	// name is written with. nil (the seed pass): the private half is
	// inactive.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a CNAME's target outside the model.
	Host func(name string) ([]netip.Addr, bool)
}

// MakePlan is the whole desired state of model: the node and the apex with
// the node's addresses, one CNAME to node.<domain>. per public name, and one
// A per private name with its service VIP; a private name whose VIP is not
// known is reserved. A project with the slug node makes its door a CNAME to itself,
// so then no node record and no CNAME at node is written.
func MakePlan(model *records.Model, in Inputs) Plan {
	publicActive := len(in.Node) > 0
	privateActive := in.VIP != nil
	reserveNode := publicActive && slices.Contains(model.Projects, records.NodeLabel)
	p := Plan{Reserved: map[string]bool{}, PublicActive: publicActive, PrivateActive: privateActive}
	if reserveNode {
		p.Reserved[records.NodeLabel] = true
	}
	if publicActive {
		if !reserveNode {
			p.Node = addressWants(records.NodeLabel, in.Node, Public)
		}
		p.Apex = addressWants(records.Apex, in.Node, Public)
	}
	target := records.NodeLabel + "." + model.Domain + "."
	for _, n := range model.Names {
		switch {
		case n.Kind == records.KindNode || n.Kind == records.KindApex:
		case n.Target == records.TargetAddresses:
			p.Privates = append(p.Privates, addressWants(n.Name, n.Addresses, n.Exposure)...)
		case n.Target == records.TargetCNAME:
			// One in a loop, or whose target has no address now, stays as it is.
			var node []netip.Addr
			for _, a := range in.Node {
				if ip, err := netip.ParseAddr(a); err == nil {
					node = append(node, ip)
				}
			}
			if _, _, err := model.Resolve(n, records.Lookups{Node: node, VIP: in.VIP, Host: in.Host}); err != nil {
				p.Reserved[n.Name] = true
				continue
			}
			p.Others = append(p.Others, Want{n.Name, "CNAME", []string{n.CNAME + "."}, n.Exposure})
		case n.Target == records.TargetService:
			if !privateActive {
				continue
			}
			vip, ok := in.VIP(n.Alias)
			if !ok {
				p.Reserved[n.Name] = true
				continue
			}
			p.Privates = append(p.Privates, Want{n.Name, "A", []string{vip}, n.Exposure})
		case publicActive && !(reserveNode && n.Name == records.NodeLabel):
			p.CNAMEs = append(p.CNAMEs, Want{n.Name, "CNAME", []string{target}, n.Exposure})
		}
	}
	return p
}

// addressWants are the A and the AAAA RRSet of name.
func addressWants(name string, addresses []string, exposure string) []Want {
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
