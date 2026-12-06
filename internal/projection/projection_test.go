package projection_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func frames(t *testing.T) []eventstream.Frame {
	raw, err := os.ReadFile("testdata/frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []eventstream.Frame
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// replay offers every frame to the listener that selects it, as the bus does.
func replay(t *testing.T, p *projection.Projection, fs []eventstream.Frame) {
	listeners := p.Listeners()
	for _, f := range fs {
		for _, l := range listeners {
			if slices.Contains(l.Names, f.Name) {
				if err := l.Handle(context.Background(), nil, f); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

type host struct{ Environment, Application, Exposure, Host string }

// The golden master of qits-3256 A2: a replay on a fresh database yields the
// host set the deployer's public route table holds (its applications with a
// host and its withdrawn), from the same deployments. A replay offered twice,
// and frames offered out of order, change nothing.
func TestAReplayYieldsTheHostSetOfThePublicRouteTable(t *testing.T) {
	var table struct {
		Applications []struct {
			Environment, Application, Exposure string
			BrowserHost                        *string
		}
		Withdrawn []struct{ Environment, Application, Host, Exposure string }
	}
	raw, err := os.ReadFile("testdata/edge-routes-public.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	var want []host
	for _, a := range table.Applications {
		if a.BrowserHost != nil {
			want = append(want, host{a.Environment, a.Application, a.Exposure, *a.BrowserHost})
		}
	}
	for _, w := range table.Withdrawn {
		want = append(want, host{w.Environment, w.Application, w.Exposure, w.Host})
	}

	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	fs := frames(t)
	replay(t, p, fs)
	replay(t, p, fs)
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []host
	for _, d := range snap.Deployments {
		if records.IsEdgeApplication(d.Application) {
			continue
		}
		got = append(got, host{d.Environment, d.Application, d.Class(), d.Host})
	}
	cmp := func(a, b host) int {
		if a.Application < b.Application {
			return -1
		}
		if a.Application > b.Application {
			return 1
		}
		return 0
	}
	slices.SortFunc(want, cmp)
	slices.SortFunc(got, cmp)
	if !slices.Equal(want, got) {
		t.Fatalf("the replay's hosts differ from the route table's\nwant %v\n got %v", want, got)
	}
	if !maps(snap.Projects, map[string]bool{"qits": false}) {
		t.Fatalf("projects %v", snap.Projects)
	}
	if snap.Tunnel != "100.96.0.1" {
		t.Fatalf("tunnel %q", snap.Tunnel)
	}
	if !snap.ReachedHead.IsZero() {
		t.Fatal("not marked yet")
	}
	var mirror records.Deployment
	for _, d := range snap.Deployments {
		if d.Application == "qits-mirror" {
			mirror = d
		}
	}
	if mirror.Ingress != "direct" {
		t.Fatalf("%+v", mirror)
	}
}

func TestAnUnusableFrameIsSettledNotThrown(t *testing.T) {
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	replay(t, p, []eventstream.Frame{
		{ID: "1", Name: "DeploymentActive", Payload: "not json"},
		{ID: "2", Name: "DeploymentActive", Payload: `{"environmentName":"dev"}`},
		{ID: "3", Name: "ProjectCreated", Payload: `{"slug":"Not A Label"}`},
		{ID: "4", Name: "PrivateEdgeAnnounced", Payload: `{"application":"qits-edge-private","tunnelAddress":"fd00::1"}`},
	})
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Deployments) != 0 || len(snap.Projects) != 0 || snap.Tunnel != "" {
		t.Fatalf("%+v", snap)
	}
}

func maps(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
