// Package records is the record model (qits-3256 D3): one row per composed
// name, built from the projection, with the class that decides every answer
// in the zone and in both views. The composition is the edge's, ported
// unchanged (HostRecords.publicNames and privateHosts, EnvironmentAuthority,
// PlatformApps): <host>.[<env>.]<project>.<domain>, `landing` being the
// project's door itself.
package records

import (
	"cmp"
	"slices"
	"sort"
	"strings"
)

// The exposures a name carries; they are also the zone's ownership label
// values (qits-exposure=public|private).
const (
	Public  = "public"
	Private = "private"
)

// The targets of a private name.
const (
	// TargetEdge answers the edge: the tunnel address on the tunnel, the
	// overlay edge's VIP on the overlay. The default.
	TargetEdge = "edge"
	// TargetService answers the service's own VIP in both views
	// (ingress: direct, or an override).
	TargetService = "service"
)

// Where a name's row comes from.
const (
	SourcePlatform   = "platform"
	SourceDeployment = "deployment"
	SourceOverride   = "override"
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

// Landing is the reserved host label that means a project's root, served at
// its door itself.
const Landing = "landing"

// PlatformProject is the platform's own project, composed even before the
// projection knows it, env-less (the edge's HostEnvironments.PLATFORM_PROJECT).
const PlatformProject = "qits"

// IngressDirect is the deployments.yml `ingress:` value that makes a private
// name answer the service's own VIP.
const IngressDirect = "direct"

// edgeApplications are the three edges, which no name is ever composed for.
var edgeApplications = map[string]bool{"qits-edge": true, "qits-edge-private": true, "qits-edge-overlay": true}

// platformApps are the platform's own app labels and the application behind
// each (the edge's PlatformApps): they get their public names from code, on
// every tier, whether or not a deployment names them.
var platformApps = map[string]string{"registry": "qits-artifacts", "idp": "qits-idp"}

// PlatformLabels are the platform app labels, sorted.
func PlatformLabels() []string {
	out := make([]string, 0, len(platformApps))
	for l := range platformApps {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// IsEdgeApplication reports whether application is one of the edges.
func IsEdgeApplication(application string) bool { return edgeApplications[application] }

// Deployment is one routed deployment: the newest DeploymentActive of its
// (environment, application) with a host and a non-empty endpoint snapshot.
type Deployment struct {
	Environment string
	Application string
	Host        string
	// Exposure is public, private or both; "" reads as public.
	Exposure string
	// Ingress is edge or direct; "" reads as edge.
	Ingress string
	// PublicName makes the host a public name whatever the exposure
	// (qits-public's `public_name: true`).
	PublicName bool
}

// Class is the exposure the deployment's host gets: private only for
// exposure private without public_name; public, both and none are public.
func (d Deployment) Class() string {
	if strings.EqualFold(d.Exposure, Private) && !d.PublicName {
		return Private
	}
	return Public
}

// Target is a break-glass override: Environment "" is every environment.
type Target struct {
	Application string
	Environment string
	Target      string
}

// State is everything a model is built from.
type State struct {
	// Domain is the zone, normalised.
	Domain string
	// Environments are the served environments; Default is added to them.
	Environments []string
	Default      string
	// Projects is every present project: slug to whether it has
	// environments.
	Projects map[string]bool
	// Deployments are the routed deployments.
	Deployments []Deployment
	// Targets are the overrides.
	Targets []Target
}

// Name is one composed name: a row of GET /dns/api/records.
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
	// Target is edge or service; edge for every public name.
	Target string
	Source string
	// PublicName is true for the host of a deployment that declares
	// public_name: true (qits-public). The edges do not know the key and
	// serve it as a private name, so a difference from them is expected.
	PublicName bool
}

// ExpectedPublicName is why a difference at a public_name host is expected:
// the shadow report says it beside the entry.
const ExpectedPublicName = "public_name: the edges do not know the key and serve this host as a private name; qits-dns serves it as public, as the reconciliation of 2026-12-06 decides"

// Expected is why a difference from the edges at n is expected; "" when it
// is not.
func (n Name) Expected() string {
	if n.PublicName {
		return ExpectedPublicName
	}
	return ""
}

// Model is every composed name of one state.
type Model struct {
	Domain string
	// Names are sorted by Name.
	Names []Name
	// Projects are every project slug the model was composed for.
	Projects []string
	// Doors are the project doors: every slug, or none in a seed model.
	Doors  []string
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

// Build composes every name of s: the node, the apex, each project door and
// environment door, each platform label and each deployment's host, per
// served environment and project. A private name wins over a public one at
// the same name. outside, when not nil, is told each composed name that is
// not inside the zone; it gets no row.
func Build(s State, outside func(string)) *Model {
	return build(s, true, s.Deployments, outside)
}

// Seed is the seed pass's model (qits-2293): the node, the apex and every
// platform label, composed for the known projects and the platform project
// (env-less while the projection does not know it). No door, no deployment.
func Seed(s State, outside func(string)) *Model {
	projects := map[string]bool{}
	for k, v := range s.Projects {
		projects[k] = v
	}
	if _, ok := projects[PlatformProject]; !ok {
		projects[PlatformProject] = false
	}
	s.Projects = projects
	return build(s, false, nil, outside)
}

func build(s State, doors bool, deployments []Deployment, outside func(string)) *Model {
	m := &Model{Domain: s.Domain, byFQDN: map[string]int{}}
	names := map[string]Name{}
	reported := map[string]bool{}
	add := func(n Name) {
		if old, ok := names[n.Name]; ok {
			// A private name wins over a public one; otherwise the first stays.
			if !(old.Exposure == Public && n.Exposure == Private) {
				return
			}
		}
		names[n.Name] = n
	}
	add(Name{Name: NodeLabel, Kind: KindNode, Exposure: Public, Target: TargetEdge, Source: SourcePlatform})
	add(Name{Name: Apex, Kind: KindApex, Exposure: Public, Target: TargetEdge, Source: SourcePlatform})

	sorted := slices.Clone(deployments)
	slices.SortFunc(sorted, func(a, b Deployment) int {
		return cmp.Or(cmp.Compare(a.Environment, b.Environment), cmp.Compare(a.Application, b.Application))
	})
	projects := sortedKeys(s.Projects)
	for _, env := range served(s.Environments, s.Default) {
		for _, project := range projects {
			auth, ok := authority(s.Domain, env, s.Default, project, s.Projects[project])
			if !ok {
				continue
			}
			if doors {
				add(Name{Name: project, Kind: KindDoor, Exposure: Public, Target: TargetEdge, Source: SourcePlatform})
				add(Name{Name: strings.TrimSuffix(auth, "."+s.Domain), Kind: KindDoor, Exposure: Public, Environment: env, Target: TargetEdge, Source: SourcePlatform})
			}
			for _, label := range PlatformLabels() {
				app := platformApps[label]
				if rel, ok := compose(auth, label, s.Domain, reported, outside); ok {
					add(Name{Name: rel, Kind: KindHost, Exposure: Public, Environment: env, Application: app,
						Alias: env + "-" + app, Target: TargetEdge, Source: SourcePlatform})
				}
			}
			for _, d := range sorted {
				if d.Environment != env || d.Host == "" || IsEdgeApplication(d.Application) {
					continue
				}
				rel, ok := compose(auth, d.Host, s.Domain, reported, outside)
				if !ok {
					continue
				}
				n := Name{Name: rel, Kind: KindHost, Exposure: d.Class(), Environment: env, Application: d.Application,
					Alias: env + "-" + d.Application, Target: TargetEdge, Source: SourceDeployment, PublicName: d.PublicName}
				if n.Exposure == Private {
					n.Target, n.Source = target(s.Targets, d)
				}
				add(n)
			}
		}
	}
	for _, n := range names {
		n.FQDN = s.Domain
		if n.Name != Apex {
			n.FQDN = n.Name + "." + s.Domain
		}
		m.Names = append(m.Names, n)
	}
	slices.SortFunc(m.Names, func(a, b Name) int { return cmp.Compare(a.Name, b.Name) })
	for i, n := range m.Names {
		m.byFQDN[n.FQDN] = i
	}
	m.Projects = projects
	if doors {
		m.Doors = projects
	}
	return m
}

// target is a private deployment's target and where it comes from: an
// override for its exact environment, else one for every environment, else
// its declaration (ingress: direct is service).
func target(overrides []Target, d Deployment) (string, string) {
	var any *Target
	for i, t := range overrides {
		if t.Application != d.Application {
			continue
		}
		if t.Environment == d.Environment {
			return t.Target, SourceOverride
		}
		if t.Environment == "" {
			any = &overrides[i]
		}
	}
	if any != nil {
		return any.Target, SourceOverride
	}
	if strings.EqualFold(d.Ingress, IngressDirect) {
		return TargetService, SourceDeployment
	}
	return TargetEdge, SourceDeployment
}

func served(environments []string, def string) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range append(slices.Clone(environments), def) {
		if e != "" && !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out
}

// authority is the innermost door of project in env, or false where the
// project is not served there: the env label is there unless the project
// has no environments, and then its applications live in the default
// environment only.
func authority(domain, env, def, project string, tiered bool) (string, bool) {
	if !tiered && env != def {
		return "", false
	}
	if tiered {
		return env + "." + project + "." + domain, true
	}
	return project + "." + domain, true
}

// compose puts one host label onto a door; the name relative to the zone,
// false when it is outside it.
func compose(authority, host, domain string, reported map[string]bool, outside func(string)) (string, bool) {
	fqdn := host + "." + authority
	if host == Landing {
		fqdn = authority
	}
	fqdn = strings.TrimRight(strings.ToLower(strings.TrimSpace(fqdn)), ".")
	suffix := "." + domain
	if !strings.HasSuffix(fqdn, suffix) || strings.ContainsAny(strings.TrimSuffix(fqdn, suffix), " /:") {
		if !reported[fqdn] && outside != nil {
			reported[fqdn] = true
			outside(fqdn)
		}
		return "", false
	}
	return strings.TrimSuffix(fqdn, suffix), true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
