package records

import (
	"errors"
	"net/netip"
	"slices"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

// Lookups are what answers need besides the model.
type Lookups struct {
	// Node are the node's addresses.
	Node []netip.Addr
	// VIP is a service's address on the private network, by its wire alias.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a name this model does not hold: a CNAME's
	// target outside it.
	Host func(name string) ([]netip.Addr, bool)
}

// maxHops bounds a chain of CNAMEs.
const maxHops = 8

// Why a name has no address.
var (
	ErrLoop    = errors.New("its CNAMEs form a loop or a chain that is too long")
	ErrUnknown = errors.New("the address of its target is not known")
)

// Resolve is every address n answers, following CNAMEs. service is true when
// a service's address stands at the end, which can move at any time.
func (m *Model) Resolve(n Name, l Lookups) (addresses []netip.Addr, service bool, err error) {
	for range maxHops {
		switch n.Target {
		case apigen.RecordTargetService:
			if l.VIP != nil && n.Alias != "" {
				if v, ok := l.VIP(n.Alias); ok {
					if a, err := netip.ParseAddr(v); err == nil && a.Is4() {
						return []netip.Addr{a}, true, nil
					}
				}
			}
			return nil, true, ErrUnknown
		case apigen.RecordTargetAddresses:
			for _, v := range n.Addresses {
				if a, err := netip.ParseAddr(v); err == nil {
					addresses = append(addresses, a)
				}
			}
		case apigen.RecordTargetCname:
			if next, ok := m.Lookup(n.CNAME); ok {
				n = next
				continue
			}
			if l.Host != nil {
				addresses, _ = l.Host(n.CNAME)
			}
		default:
			addresses = l.Node
		}
		if len(addresses) == 0 {
			return nil, false, ErrUnknown
		}
		return addresses, false, nil
	}
	return nil, false, ErrLoop
}

// Needs are what must be looked up to answer m: the wire aliases of its
// services, and the CNAME targets it does not hold itself.
func (m *Model) Needs() (aliases, hosts []string) {
	for _, n := range m.Names {
		switch n.Target {
		case apigen.RecordTargetService:
			aliases = append(aliases, n.Alias)
		case apigen.RecordTargetCname:
			if _, ok := m.Lookup(n.CNAME); !ok {
				hosts = append(hosts, n.CNAME)
			}
		}
	}
	slices.Sort(aliases)
	slices.Sort(hosts)
	return slices.Compact(aliases), slices.Compact(hosts)
}
