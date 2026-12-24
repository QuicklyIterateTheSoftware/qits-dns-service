package records

import (
	"net/netip"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

// SourceName is one name a name source gives (qits-4992), relative to its
// project's own domain, which is "@". Exactly one of Addresses, Service and
// CNAME is set.
type SourceName struct {
	Name string `json:"name"`
	// Exposure is a text here: a list in the database must load whatever it says.
	Exposure  string   `json:"exposure"`
	Addresses []string `json:"addresses,omitempty"`
	Service   string   `json:"service,omitempty"`
	CNAME     string   `json:"cname,omitempty"`
}

// SourceList is the last valid list of one source.
type SourceList struct {
	Application string
	Path        string
	Names       []SourceName
	// Held is a list of a source that the wrapper no longer states, kept
	// while a source it states has given none yet. What is left out of it is
	// no finding.
	Held bool
}

// ProjectSources are the lists of the sources a project's wrapper states, in
// its order.
type ProjectSources struct {
	Project string
	Lists   []SourceList
}

// Finding is one name of a source that is not used, and why.
type Finding struct {
	Project     string
	Application string
	Name        string
	Reason      string
}

// Findings are what FromSources left out.
type Findings struct {
	// Refused are names a source may not give.
	Refused []Finding
	// Clashes are names a source listed earlier gives already.
	Clashes []Finding
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ZoneName is n's name relative to the zone, or why project may not give n.
// A source names things under its own project only, and plain host names only:
// never a wildcard and never a label with an underscore, such as the
// _acme-challenge records of the certificates.
func ZoneName(domain, project string, n SourceName) (name, refused string) {
	switch {
	case strings.HasSuffix(n.Name, "."), n.Name == domain, strings.HasSuffix(n.Name, "."+domain):
		return "", "a full name: a source gives names relative to its own project"
	case n.Name == Apex && project == NodeLabel:
		return "", "node.<domain> is the node's own name"
	}
	name = project
	if n.Name != Apex {
		for _, l := range strings.Split(n.Name, ".") {
			if !hostLabel.MatchString(l) {
				return "", "not a host name"
			}
		}
		name = n.Name + "." + project
	}
	if len(name)+1+len(domain) > 253 {
		return "", "the full name is too long"
	}
	for _, v := range n.Addresses {
		a, err := netip.ParseAddr(v)
		if err != nil || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.IsLinkLocalUnicast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			return "", "no address another host can reach: " + v
		}
	}
	return name, ""
}

// FromSources is the model of the names the sources give, beside the node and
// the apex, whose origin is this service's own setting
// (QITS_DNS_NODE_ADDRESS). The source listed first wins a clash. environment
// is the prefix of the service names, which gives a name its application.
func FromSources(domain, environment string, projects []ProjectSources) (*Model, Findings) {
	names := map[string]Name{
		NodeLabel: {Name: NodeLabel, Kind: KindNode, Exposure: apigen.ExposurePublic, Target: apigen.RecordTargetNode, Source: apigen.RecordSourcePlatform},
		Apex:      {Name: Apex, Kind: KindApex, Exposure: apigen.ExposurePublic, Target: apigen.RecordTargetNode, Source: apigen.RecordSourcePlatform},
	}
	owner := map[string]string{}
	var out Findings
	for _, p := range projects {
		for _, l := range p.Lists {
			for _, s := range l.Names {
				finding := Finding{Project: p.Project, Application: l.Application, Name: s.Name}
				rel, refused := ZoneName(domain, p.Project, s)
				if refused != "" {
					if finding.Reason = refused; !l.Held {
						out.Refused = append(out.Refused, finding)
					}
					continue
				}
				if first, taken := owner[rel]; taken {
					if finding.Reason = "given by " + first + " already, which is listed first"; !l.Held {
						out.Clashes = append(out.Clashes, finding)
					}
					continue
				}
				owner[rel] = l.Application
				exposure, _ := apigen.ParseExposure(s.Exposure) // names.Parse has refused any other word
				n := Name{Name: rel, Kind: KindHost, Exposure: exposure, Source: apigen.RecordSourceSource}
				if s.Name == Apex {
					n.Kind = KindDoor
				}
				switch {
				case s.Service != "":
					n.Target, n.Alias = apigen.RecordTargetService, s.Service
					if app, ok := strings.CutPrefix(s.Service, environment+"-"); ok {
						n.Environment, n.Application = environment, app
					}
				case len(s.Addresses) > 0:
					n.Target, n.Addresses = apigen.RecordTargetAddresses, s.Addresses
				case s.CNAME == NodeLabel+"."+domain:
					// The node's own name: its addresses, without a lookup.
					n.Target = apigen.RecordTargetNode
				default:
					n.Target, n.CNAME = apigen.RecordTargetCname, s.CNAME
				}
				names[rel] = n
			}
		}
	}
	return index(domain, names), out
}
