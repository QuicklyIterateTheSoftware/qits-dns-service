// Package records is the record model (qits-3256 D3): one row per name, with
// the class that decides every answer in the zone and in both views. The
// names come from the name sources that each project's wrapper lists
// (qits-4994), beside the node and the apex, which are this service's own.
package records

import (
	"cmp"
	"slices"
	"strings"
)

// The exposures a name carries; they are also the zone's ownership label
// values (qits-exposure=public|private).
const (
	Public  = "public"
	Private = "private"
)

// The targets: what a name answers.
const (
	// TargetNode answers the node's public addresses.
	TargetNode = "node"
	// TargetService answers the service's own VIP.
	TargetService = "service"
	// TargetAddresses answers the addresses the source stated.
	TargetAddresses = "addresses"
	// TargetCNAME answers whatever another name answers.
	TargetCNAME = "cname"
)

// Where a name's row comes from.
const (
	// SourcePlatform is this service's own setting: the node and the apex.
	SourcePlatform = "platform"
	// SourceNames is a name source that the project's wrapper lists.
	SourceNames = "source"
)

// The kinds of name.
const (
	KindNode = "node"
	KindApex = "apex"
	KindDoor = "door"
	KindHost = "host"
)

// NodeLabel is the node's fixed label, node.<domain>: what every public
// CNAME points at.
const NodeLabel = "node"

// Apex is the zone apex as Hetzner spells it.
const Apex = "@"

// PlatformProject is the platform's own project. Its names reach everything
// that could put a wrong statement about it right, the git host, idp and the
// deployer among them, so no single statement takes all of them away.
const PlatformProject = "qits"

// Name is one name: a row of GET /dns/api/records.
type Name struct {
	// Name is relative to the zone; "@" for the apex.
	Name string
	// FQDN is the absolute name without the trailing dot.
	FQDN string
	Kind string
	// Exposure is public or private.
	Exposure    string
	Environment string
	Application string
	// Alias is <env>-<application>, the service's wire alias; "" for a name
	// no application stands behind.
	Alias string
	// Target is one of the targets above.
	Target string
	// Addresses are the literals of a TargetAddresses.
	Addresses []string
	// CNAME is the full name of a TargetCNAME, without the trailing dot.
	CNAME  string
	Source string
}

// Model is every name of one state.
type Model struct {
	Domain string
	// Names are sorted by Name.
	Names  []Name
	byFQDN map[string]int
}

// Lookup returns the row of fqdn (lower case, no trailing dot).
func (m *Model) Lookup(fqdn string) (Name, bool) {
	i, ok := m.byFQDN[fqdn]
	if !ok {
		return Name{}, false
	}
	return m.Names[i], true
}

// InZone reports whether a normalised name is the zone or under it.
func (m *Model) InZone(fqdn string) bool {
	return fqdn == m.Domain || strings.HasSuffix(fqdn, "."+m.Domain)
}

// index is the model of names, sorted and with each one's absolute name.
func index(domain string, names map[string]Name) *Model {
	m := &Model{Domain: domain, byFQDN: map[string]int{}}
	for _, n := range names {
		n.FQDN = domain
		if n.Name != Apex {
			n.FQDN = n.Name + "." + domain
		}
		m.Names = append(m.Names, n)
	}
	slices.SortFunc(m.Names, func(a, b Name) int { return cmp.Compare(a.Name, b.Name) })
	for i, n := range m.Names {
		m.byFQDN[n.FQDN] = i
	}
	return m
}
