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
	if !ok || ci.Alias != "prod-qits-ci" || ci.Environment != "prod" || ci.Target != TargetService || ci.Source != SourceDeployment {
		t.Fatalf("%+v", ci)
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

// With the edges gone (qits-3261) a public name answers the node and a
// private name its service.
func TestAPublicNameAnswersTheNodeAndAPrivateNameItsService(t *testing.T) {
	m := Build(State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []Deployment{
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-docs", Host: "docs", Exposure: "private"},
			{Environment: "dev", Application: "qits-stt", Host: "stt", Exposure: "public"},
		}}, nil)
	for _, n := range m.Names {
		want := "node"
		if n.Exposure == Private {
			want = "service"
		}
		if n.Target != want {
			t.Errorf("%s (%s): target %q, want %q", n.Name, n.Exposure, n.Target, want)
		}
	}
	if docs, _ := m.Lookup("docs.qits.wohlben.eu"); docs.Source != SourceDeployment {
		t.Errorf("docs: source %q", docs.Source)
	}
}

func TestArtifactsGoserviceDoesNotAliasMirrorAfterCutover(t *testing.T) {
	// With qits-mirror retired and Phase 5 cutover complete, qits-artifacts-goservice no longer
	// emits a mirror.<domain> alias when deployed on registry.
	m := Build(State{
		Domain:       "wohlben.eu",
		Environments: []string{"dev"},
		Default:      "dev",
		Projects:     map[string]bool{"qits": false},
		Deployments: []Deployment{
			{Environment: "dev", Application: "qits-artifacts-goservice", Host: "registry", Exposure: "private"},
		},
	}, nil)
	if _, ok := m.Lookup("mirror.qits.wohlben.eu"); ok {
		t.Fatalf("unexpected mirror.qits.wohlben.eu alias after Phase 5 removal")
	}
	if n, ok := m.Lookup("registry.qits.wohlben.eu"); !ok || n.Alias != "dev-qits-artifacts-goservice" || n.Target != TargetService {
		t.Fatalf("registry.qits.wohlben.eu: got %+v (ok=%v)", n, ok)
	}
}
