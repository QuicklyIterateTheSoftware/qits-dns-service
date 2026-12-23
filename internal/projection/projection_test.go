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
	var got []host
	for _, d := range deployments(t, p) {
		if d.Application != "qits-edge-private" {
			got = append(got, d)
		}
	}
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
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
	if len(snap.Projects) != 1 || snap.Projects[0].Project != "qits" {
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
	if len(deployments(t, p)) != 0 || len(snap.Projects) != 0 {
		t.Fatalf("%+v", snap)
	}
}

// deployments are the rows that the version before the name sources serves
// names from: no name comes from them here, but going back to that version
// needs them kept.
func deployments(t *testing.T, p *projection.Projection) []host {
	t.Helper()
	rows, err := p.DB.Query(context.Background(), `select environment, application,
		case when exposure = 'private' and not public_name then 'private' else 'public' end, host
		from dns_deployment where routed and host is not null`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []host
	for rows.Next() {
		var h host
		if err := rows.Scan(&h.Environment, &h.Application, &h.Exposure, &h.Host); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A deployment gives no name, but every one says that the sources are worth
// reading again; an older frame says nothing new.
func TestADeploymentIsATriggerOnly(t *testing.T) {
	pokes := 0
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger(), Changed: func() { pokes++ }}
	fs := []eventstream.Frame{
		{ID: "1", Name: "ProjectCreated", Payload: `{"projectId":"p","slug":"qits","names":[]}`},
		{ID: "3", Name: "DeploymentActive", Payload: `{"applicationName":"qits-ci","environmentName":"dev","browserHost":"ci","finishedAt":"2026-12-08T00:00:00Z","endpoints":[{"path":"/"}]}`},
	}
	replay(t, p, fs)
	if pokes != 3 { // the project, its sources, the deployment
		t.Fatal(pokes)
	}
	replay(t, p, []eventstream.Frame{{ID: "2", Name: "DeploymentActive", Payload: `{"applicationName":"qits-ci","environmentName":"dev","finishedAt":"2026-12-07T00:00:00Z"}`}})
	if pokes != 3 {
		t.Fatal(pokes)
	}
	snap, err := p.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := records.FromSources("wohlben.eu", "dev", projection.Lists(snap.Projects)); len(m.Names) != 2 {
		t.Fatalf("%+v", m.Names)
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
