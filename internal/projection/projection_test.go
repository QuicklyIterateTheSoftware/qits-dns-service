package projection_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"slices"
	"testing"

	"github.com/miekg/dns"

	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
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
		if records.IsRetiredEdge(d.Application) {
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
	if !snap.ReachedHead.IsZero() {
		t.Fatal("not marked yet")
	}
}

func TestAnUnusableFrameIsSettledNotThrown(t *testing.T) {
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	replay(t, p, []eventstream.Frame{
		{ID: "1", Name: "DeploymentActive", Payload: "not json"},
		{ID: "2", Name: "DeploymentActive", Payload: `{"environmentName":"dev"}`},
		{ID: "3", Name: "ProjectCreated", Payload: `{"slug":"Not A Label"}`},
	})
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Deployments) != 0 || len(snap.Projects) != 0 {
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

// qits-3523: an isolated qits-public declares public_name and no route, so
// its DeploymentActive has no endpoint. Its host keeps its name in the
// public zone and answers the node in both views; another deployment with
// no endpoint still gets no name.
func TestAPublicNameWithNoEndpointKeepsItsName(t *testing.T) {
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	replay(t, p, []eventstream.Frame{
		{ID: "1", Name: "DeploymentActive", Payload: `{"applicationName":"qits-public","environmentName":"dev","browserHost":"public","exposure":"isolated","publicName":true,"finishedAt":"2026-12-08T00:00:00Z","endpoints":[]}`},
		{ID: "2", Name: "DeploymentActive", Payload: `{"applicationName":"qits-quiet","environmentName":"dev","browserHost":"quiet","exposure":"private","finishedAt":"2026-12-08T00:00:00Z","endpoints":[]}`},
	})
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Deployments) != 1 || snap.Deployments[0].Application != "qits-public" || snap.Deployments[0].Class() != records.Public {
		t.Fatalf("%+v", snap.Deployments)
	}
	m := records.Build(records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev",
		Projects: map[string]bool{"qits": false}, Deployments: snap.Deployments}, nil)
	n, ok := m.Lookup("public.qits.wohlben.eu")
	if !ok || n.Exposure != records.Public {
		t.Fatalf("public.qits: %+v %v", n, ok)
	}
	if _, ok := m.Lookup("quiet.qits.wohlben.eu"); ok {
		t.Fatal("a deployment with no endpoint and no public name got a name")
	}
	c := &responder.Current{Model: m, Authoritative: true,
		Node: []netip.Addr{netip.MustParseAddr("46.224.171.33")},
		VIP:  func(string) (string, bool) { return "", false }}
	for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
		ans := c.Ask(view, "public.qits.wohlben.eu.", dns.TypeA)
		if ans.Rcode != dns.RcodeSuccess || len(ans.A) != 1 || ans.A[0].String() != "46.224.171.33" {
			t.Errorf("%s view: %+v", view, ans)
		}
	}
}

// A retirement (qits deployments retire) needs no step here: the deployer
// sends a DeploymentActive with an empty snapshot (no browserHost, no
// version, no endpoints), newer than the last one, and the name goes. The
// two frames are qits-artifacts' last deployment and its retirement, as the
// deployer sent them on 2026-12-10.
func TestARetirementRemovesTheName(t *testing.T) {
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	replay(t, p, []eventstream.Frame{
		{ID: "01a260cd-66bf-751d-a1d6-4b5f488338de", Name: "DeploymentActive", Payload: `{"apiDocsPath":"/artifacts/q/swagger-ui","applicationName":"qits-artifacts","browserHost":"registry-java","commitSha":"0b7d1d16580b74372b99b1ee01f6108d44576eea","containerName":"dev-qits-artifacts","deploymentId":"01a260cc-43fb-74b8-8bc9-74b51eef91ae","endpoints":[{"path":"/artifacts","upstreamHost":"dev-qits-artifacts","upstreamPort":8080},{"path":"/v2","upstreamHost":"dev-qits-artifacts","upstreamPort":8080}],"environmentId":"5a0a10fc-f971-4497-9e05-35a9893ee994","environmentName":"dev","exposure":"private","finishedAt":"2026-12-10T16:33:23.644289376Z","ingress":"direct","navigation":[],"projectId":"qits","version":"2026.1210.161942"}`},
	})
	build := func() *records.Model {
		snap, err := p.Load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return records.Build(records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev",
			Projects: map[string]bool{"qits": false}, Deployments: snap.Deployments}, nil)
	}
	if _, ok := build().Lookup("registry-java.qits.wohlben.eu"); !ok {
		t.Fatal("the deployed application has no name")
	}
	retire := eventstream.Frame{ID: "01a260ce-8840-728d-b126-0ff1c7ea6674", Name: "DeploymentActive", Payload: `{"applicationName":"qits-artifacts","deploymentId":"01a260cc-43fb-74b8-8bc9-74b51eef91ae","endpoints":[],"environmentId":"5a0a10fc-f971-4497-9e05-35a9893ee994","environmentName":"dev","exposure":"private","finishedAt":"2026-12-10T16:34:37.428584361Z","navigation":[],"projectId":"qits"}`}
	replay(t, p, []eventstream.Frame{retire})
	if n, ok := build().Lookup("registry-java.qits.wohlben.eu"); ok {
		t.Fatalf("the retired application keeps its name: %+v", n)
	}
	// A replay of the older frame after the retirement brings nothing back.
	replay(t, p, []eventstream.Frame{{ID: "01a260cd-66bf-751d-a1d6-4b5f488338de", Name: "DeploymentActive", Payload: `{"applicationName":"qits-artifacts","browserHost":"registry-java","environmentName":"dev","exposure":"private","finishedAt":"2026-12-10T16:33:23.644289376Z","endpoints":[{"path":"/v2"}]}`}})
	if _, ok := build().Lookup("registry-java.qits.wohlben.eu"); ok {
		t.Fatal("an older frame brought the retired name back")
	}
}

// The private edge is gone (qits-3261): no listener reads its
// PrivateEdgeAnnounced any more.
func TestNoListenerReadsThePrivateEdge(t *testing.T) {
	for _, l := range (&projection.Projection{}).Listeners() {
		for _, n := range l.Names {
			if n == "PrivateEdgeAnnounced" {
				t.Fatalf("%s still reads %s", l.ConsumerID, n)
			}
		}
	}
}
