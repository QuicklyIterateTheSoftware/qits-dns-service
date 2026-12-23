package compare_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/compare"
	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The names of the live platform on 2026-12-23: host and application, all
// private but public.
var platform = [][2]string{{"certificates", "qits-certificates-goservice"}, {"database", "qits-database-service"}, {"deployments", "qits-deployments-goservice"},
	{"dns", "qits-dns"}, {"egress", "qits-egress-goservice"}, {"events", "qits-events-goservice"}, {"githost", "qits-githost-goservice"}, {"idp", "qits-idp-goservice"},
	{"maintenance", "qits-maintenance-goservice"}, {"mcp", "qits-platform-access-mcp-service"}, {"network-access", "qits-network-access-goservice"},
	{"observability", "qits-observability-goservice"}, {"onboarding", "qits-onboarding"}, {"orchestrator", "qits-orchestrator-goservice"},
	{"projects", "qits-projects-goservice"}, {"public", "qits-public"}, {"landing", "qits-landing"}, {"registry", "qits-artifacts-goservice"},
	{"release", "qits-release"}, {"stt", "qits-stt-goservice"}, {"system", "qits-system-go"}, {"toggles", "qits-toggles-goservice"}, {"workspaces", "qits-workspaces-goservice"}}

var deployer = projection.Source{Application: "qits-deployments-goservice", Path: "/deployments/api/names"}

func frame(t *testing.T, p *projection.Projection, id, name, payload string) {
	t.Helper()
	for _, l := range p.Listeners() {
		for _, n := range l.Names {
			if n == name {
				if err := l.Handle(context.Background(), nil, eventstream.Frame{ID: id, Name: name, OccurredAt: time.Now(), Payload: payload}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// live is the platform as it is served today, and the list the deployer gives
// for it in docs/name-sources.md's format.
func live(t *testing.T) (*testkit.Env, []map[string]any) {
	env := testkit.Start(t, testkit.NewZone())
	frame(t, env.Projection, "p", "ProjectChanged", `{"projectId":"p-qits","slug":"qits","supportsEnvironments":false,"names":[{"application":"qits-deployments-goservice","path":"/deployments/api/names"}]}`)
	var list []map[string]any
	for i, a := range platform {
		name, exposure, public, target := a[0], "private", false, map[string]string{"service": "dev-" + a[1]}
		switch a[0] {
		case "landing":
			name = "@"
		case "public":
			exposure, public, target = "public", true, map[string]string{"cname": "node.wohlben.eu"}
		}
		list = append(list, map[string]any{"name": name, "exposure": exposure, "target": target})
		frame(t, env.Projection, fmt.Sprintf("d%02d", i), "DeploymentActive", fmt.Sprintf(
			`{"applicationName":%q,"environmentName":"dev","browserHost":%q,"exposure":"private","publicName":%v,"endpoints":[{"path":"/"}]}`, a[1], a[0], public))
		env.VIPs["dev-"+a[1]] = fmt.Sprintf("10.231.0.%d", i+10)
	}
	if err := env.Projection.MarkReachedHead(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := env.Engine.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	return env, list
}

func give(t *testing.T, env *testkit.Env, list []map[string]any, failure error) *compare.Report {
	t.Helper()
	a := projection.Attempt{Project: "qits", Source: deployer, Asked: time.Now(), Err: failure}
	if failure == nil {
		raw, err := json.Marshal(map[string]any{"project": "qits", "names": list})
		if err != nil {
			t.Fatal(err)
		}
		if a.Names, err = names.Parse(raw, "qits"); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.Projection.StoreAttempt(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := env.Comparer.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	return env.Comparer.Last()
}

func served(t *testing.T, env *testkit.Env) string {
	t.Helper()
	if err := env.Engine.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, body := env.Request(t, "GET", "/dns/api/records", env.Idp.Mint(t, "qits:agent"), "")
	if err := env.Reconciler.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	last := env.Reconciler.Last()
	return fmt.Sprintf("%s %+v %+v %+v", body, last.Create, last.Set, last.Delete)
}

// The deployer's list of the live platform gives exactly today's names, with
// the same exposure, target and answers in the zone and both views. Whatever
// a source says or fails to say, nothing that is served changes.
func TestTheLivePlatformHasNoDifferenceAndNothingServedChanges(t *testing.T) {
	env, list := live(t)
	before := served(t, env)
	if !strings.Contains(before, "10.231.0.17") {
		t.Fatal(before)
	}
	rep := give(t, env, nil, errors.New("HTTP 503 unavailable"))
	if rep.Ready || len(rep.Differences) != len(platform) || rep.Compared != 2 {
		t.Fatalf("before the first list: %+v", rep)
	}
	rep = give(t, env, list, nil)
	if !rep.Ready || len(rep.Differences) != 0 || rep.Compared != len(platform)+2 {
		t.Fatalf("%+v", rep)
	}
	// Away: the last list stands, but the comparison is not one to act on.
	if rep = give(t, env, nil, errors.New("HTTP 503 unavailable")); rep.Ready || len(rep.Differences) != 0 {
		t.Fatalf("away: %+v", rep)
	}
	// Wrong in each way.
	list[0]["name"] = "certs"
	list[1]["target"] = map[string]string{"service": "dev-qits-idp-goservice"}
	list[2]["exposure"] = "public"
	list[3]["target"] = map[string]any{"addresses": []string{env.VIPs["dev-qits-dns"]}}
	rep = give(t, env, list, nil)
	got := ""
	for _, d := range rep.Differences {
		got += d.Difference + " " + d.Name + "\n"
	}
	if got != "missing certificates.qits\nnew certs.qits\nchanged database.qits\nchanged deployments.qits\nchanged dns.qits\n" || rep.Ready {
		t.Fatalf("%s%+v", got, rep)
	}
	since := rep.Differences[0].Since
	if rep = give(t, env, list, nil); !rep.Differences[0].Since.Equal(since) {
		t.Fatal("a lasting difference begins again with every pass")
	}
	give(t, env, []map[string]any{}, nil)
	if after := served(t, env); after != before {
		t.Fatalf("what is served changed\n%s\n%s", before, after)
	}
}
