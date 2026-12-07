package records

import (
	"slices"
	"testing"
)

func names(m *Model, exposure string) []string {
	var out []string
	for _, n := range m.Names {
		if n.Exposure == exposure && n.Kind == KindHost {
			out = append(out, n.Name)
		}
	}
	return out
}

// The edge's thePrivateNamesAreComposedPerProjectTierAndEnvironment: an
// env-less project serves its apps in the default environment only, an
// env-supporting one in each environment under its env label; a public
// deployment gets a public name, a hostless one none.
func TestThePrivateNamesAreComposedPerProjectTierAndEnvironment(t *testing.T) {
	var outside []string
	m := Build(State{Domain: "wohlben.eu", Environments: []string{"dev", "prod"}, Default: "dev",
		Projects: map[string]bool{"qits": false, "acme": true},
		Deployments: []Deployment{
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-stt", Host: "stt", Exposure: "public"},
			{Environment: "dev", Application: "qits-hostless", Exposure: "private"},
			{Environment: "prod", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-edge-private", Host: "edge", Exposure: "private"},
		}}, func(n string) { outside = append(outside, n) })
	if got := names(m, Private); !slices.Equal(got, []string{"ci.dev.acme", "ci.prod.acme", "ci.qits"}) {
		t.Fatal(got)
	}
	if !slices.Contains(names(m, Public), "stt.qits") {
		t.Fatal(names(m, Public))
	}
	if len(outside) != 0 {
		t.Fatal(outside)
	}
	ci, ok := m.Lookup("ci.prod.acme.wohlben.eu")
	if !ok || ci.Alias != "prod-qits-ci" || ci.Environment != "prod" || ci.Target != TargetEdge || ci.Source != SourceDeployment {
		t.Fatalf("%+v", ci)
	}
}

func TestTheTargetIsTheDeclarationUnlessAnOverrideSaysOtherwise(t *testing.T) {
	s := State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []Deployment{
			{Environment: "dev", Application: "qits-mirror", Host: "mirror", Exposure: "private", Ingress: "direct"},
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-docs", Host: "docs", Exposure: "private"},
		},
		Targets: []Target{
			{Application: "qits-ci", Target: TargetService},
			{Application: "qits-docs", Target: TargetService},
			{Application: "qits-docs", Environment: "dev", Target: TargetEdge},
		}}
	m := Build(s, nil)
	for fqdn, want := range map[string][2]string{
		"mirror.qits.wohlben.eu": {TargetService, SourceDeployment},
		"ci.qits.wohlben.eu":     {TargetService, SourceOverride},
		"docs.qits.wohlben.eu":   {TargetEdge, SourceOverride},
	} {
		n, _ := m.Lookup(fqdn)
		if n.Target != want[0] || n.Source != want[1] {
			t.Fatalf("%s: %+v", fqdn, n)
		}
	}
}

func TestAPublicNameMakesAPrivateHostPublic(t *testing.T) {
	m := Build(State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []Deployment{{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private", PublicName: true}}}, nil)
	n, ok := m.Lookup("public.qits.wohlben.eu")
	if !ok || n.Exposure != Public {
		t.Fatalf("%+v", n)
	}
}

func TestOnlyAPublicNameHostIsAnExpectedDifference(t *testing.T) {
	m := Build(State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []Deployment{
			{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private", PublicName: true},
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
		}}, nil)
	public, _ := m.Lookup("public.qits.wohlben.eu")
	ci, _ := m.Lookup("ci.qits.wohlben.eu")
	if public.Expected() != ExpectedPublicName || ci.Expected() != "" {
		t.Fatalf("%q %q", public.Expected(), ci.Expected())
	}
}
