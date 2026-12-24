package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// platform is the platform with one name source, served and written.
type platform struct {
	t      *testing.T
	env    *testkit.Env
	zone   *testkit.MemoryZone
	reader *names.Reader
	// answers is what each application's source answers: a list, or "" for 503.
	answers map[string]string
	asked   []string
	events  int
	// project is whose sources lists states: qits, the platform's own.
	project string
}

func start(t *testing.T) *platform {
	p := &platform{t: t, zone: testkit.NewZone(), project: "qits", answers: map[string]string{}}
	p.env = testkit.Start(t, p.zone)
	p.env.Reconciler.Write = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app := strings.Split(r.URL.Path, "/")[1]
		p.asked = append(p.asked, app)
		body := p.answers[app]
		if body == "" {
			http.Error(w, `{"code":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(strings.Replace(body, "PROJECT", r.URL.Query().Get("project"), 1)))
	}))
	t.Cleanup(srv.Close)
	p.reader = &names.Reader{Projection: p.env.Projection, Domain: "wohlben.eu", Environment: "dev", Log: testkit.Logger(),
		Base: func(app string) string { return srv.URL + "/" + app }}
	p.zone.Put("node", "A", apigen.ExposurePublic, "46.224.171.33")
	p.zone.Put("@", "A", apigen.ExposurePublic, "46.224.171.33")
	return p
}

func (p *platform) event(name, payload string) {
	p.t.Helper()
	p.events++
	for _, l := range p.env.Projection.Listeners() {
		if slices.Contains(l.Names, name) {
			if err := l.Handle(context.Background(), nil, eventstream.Frame{ID: fmt.Sprintf("%03d", p.events), Name: name, OccurredAt: time.Now(), Payload: payload}); err != nil {
				p.t.Fatal(err)
			}
		}
	}
}

// lists is a project whose wrapper lists applications.
func (p *platform) lists(applications ...string) {
	p.t.Helper()
	var sources []string
	for _, a := range applications {
		sources = append(sources, fmt.Sprintf(`{"application":%q,"path":"/names"}`, a))
	}
	p.event("ProjectChanged", `{"projectId":"p","slug":"`+p.project+`","names":[`+strings.Join(sources, ",")+`]}`)
}

// converge reads the sources, serves and writes, as the loops do.
func (p *platform) converge() {
	p.t.Helper()
	ctx := p.t.Context()
	if err := p.env.Projection.MarkReachedHead(ctx, time.Now()); err != nil {
		p.t.Fatal(err)
	}
	p.reader.Pass(ctx)
	if err := p.env.Engine.Reload(ctx); err != nil {
		p.t.Fatal(err)
	}
	if err := p.env.Reconciler.Pass(ctx); err != nil {
		p.t.Fatal(err)
	}
}

func (p *platform) ask(view responder.View, name string) string {
	return p.env.Engine.Current().Ask(view, name+".wohlben.eu", dns.TypeA).String()
}

// zoned are the labelled records of the zone.
func (p *platform) zoned() string {
	var out []string
	for _, r := range p.zone.RRSets {
		if r.Name != "node" && r.Name != "@" {
			out = append(out, r.Name+" "+r.Type+" "+strings.Join(r.Values, ",")+" "+r.Exposure().String())
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (p *platform) want(what, zone string) {
	p.t.Helper()
	if got := p.zoned(); got != zone {
		p.t.Fatalf("%s: the zone has\n%s\nwant\n%s", what, got, zone)
	}
}

type entry struct {
	Name     string         `json:"name"`
	Exposure string         `json:"exposure"`
	Target   map[string]any `json:"target"`
}

func service(name, app string) entry {
	return entry{name, "private", map[string]any{"service": "dev-" + app}}
}

func list(entries ...entry) string {
	raw, _ := json.Marshal(map[string]any{"project": "PROJECT", "names": append([]entry{}, entries...)})
	return string(raw)
}

// The names of the live platform on 2026-12-23: host and application.
var live = [][2]string{{"certificates", "qits-certificates-goservice"}, {"database", "qits-database-service"}, {"deployments", "qits-deployments-goservice"},
	{"dns", "qits-dns"}, {"egress", "qits-egress-goservice"}, {"events", "qits-events-goservice"}, {"githost", "qits-githost-goservice"}, {"idp", "qits-idp-goservice"},
	{"maintenance", "qits-maintenance-goservice"}, {"mcp", "qits-platform-access-mcp-service"}, {"network-access", "qits-network-access-goservice"},
	{"observability", "qits-observability-goservice"}, {"onboarding", "qits-onboarding"}, {"orchestrator", "qits-orchestrator-goservice"},
	{"projects", "qits-projects-goservice"}, {"@", "qits-landing"}, {"registry", "qits-artifacts-goservice"},
	{"release", "qits-release"}, {"stt", "qits-stt-goservice"}, {"system", "qits-system-go"}, {"toggles", "qits-toggles-goservice"}, {"workspaces", "qits-workspaces-goservice"}}

// The switch on the live platform: the zone holds what the version before
// wrote, the deployer lists the same names, and no record is written, set or
// deleted. Then the source is away and the service starts again: every name
// keeps its answers in the zone and both views, the node and the apex too.
func TestTheSwitchChangesNothingAndASourceThatIsAwayTakesNothingAway(t *testing.T) {
	p := start(t)
	var entries []entry
	want := map[string]string{"wohlben.eu": "A 46.224.171.33", "node.wohlben.eu": "A 46.224.171.33", "public.qits.wohlben.eu": "A 46.224.171.33"}
	for i, l := range live {
		ip := fmt.Sprintf("10.231.0.%d", i+10)
		p.env.VIPs["dev-"+l[1]] = ip
		entries = append(entries, service(l[0], l[1]))
		name := "qits"
		if l[0] != "@" {
			name = l[0] + ".qits"
		}
		want[name+".wohlben.eu"] = "A " + ip
		p.zone.Put(name, "A", apigen.ExposurePrivate, ip)
	}
	entries = append(entries, entry{"public", "public", map[string]any{"cname": "node.wohlben.eu"}})
	p.zone.Put("public.qits", "CNAME", apigen.ExposurePublic, "node.wohlben.eu.")
	p.answers["deployer"] = list(entries...)
	p.lists("deployer")
	before := p.zoned()
	p.converge()
	check := func(what string) {
		t.Helper()
		if r := p.env.Reconciler.Last(); len(r.Create)+len(r.Set)+len(r.Delete)+len(r.Kept) != 0 || r.At.IsZero() {
			t.Fatalf("%s: the pass changed the zone: %+v", what, r)
		}
		p.want(what, before)
		cur := p.env.Engine.Current()
		if len(cur.Model.Names) != len(want) {
			t.Fatalf("%s: %d names, want %d", what, len(cur.Model.Names), len(want))
		}
		for name, answer := range want {
			for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
				if got := cur.Ask(view, name, dns.TypeA).String(); got != answer {
					t.Errorf("%s: %s %s: %s, want %s", what, view, name, got, answer)
				}
			}
		}
	}
	check("the switch")
	for _, body := range []string{"", "not a list", `{"project":"other","names":[]}`} {
		p.answers["deployer"] = body
		p.converge()
		check("away: " + body)
	}
	// The next start on the same database, with the source still away.
	old := p.env.Engine
	p.env.Engine = &engine.Engine{Config: old.Config, Log: old.Log, Hosts: &resolve.Addresses{Lookup: old.Hosts.Lookup},
		VIPs: &resolve.Addresses{Lookup: old.VIPs.Lookup}, Projection: &projection.Projection{DB: p.env.DB, Log: old.Log}}
	p.env.Reconciler.Input = p.env.Engine.Input
	p.converge()
	check("after a restart")
	// A deployment says nothing about names itself.
	p.event("DeploymentActive", `{"applicationName":"qits-new","environmentName":"dev","browserHost":"new","endpoints":[{"path":"/"}]}`)
	p.converge()
	check("a deployment")
}

// The cold bootstrap: it wrote its records before any source gave them, and
// the deployer's first valid list lacks most of them.
func TestTheBootstrapsNamesStayUntilASourceGivesThem(t *testing.T) {
	p := start(t)
	p.env.VIPs["dev-events"], p.env.VIPs["dev-registry"] = "10.231.0.3", "10.231.0.4"
	p.zone.Put("registry.qits", "CNAME", apigen.ExposurePublic, "node.wohlben.eu.")
	p.zone.Put("idp.qits", "A", apigen.ExposurePrivate, "10.231.0.2")
	seeded := "idp.qits A 10.231.0.2 private\nregistry.qits CNAME node.wohlben.eu. public"
	p.lists("deployer")
	p.converge()
	p.want("before the first list", seeded)
	p.answers["deployer"] = list()
	p.converge()
	p.want("an empty list", seeded)
	p.answers["deployer"] = list(service("events", "events"))
	p.converge()
	p.want("events", "events.qits A 10.231.0.3 private\n"+seeded)
	// The views leave a name that no source gives to the public zone.
	if o, u := p.ask(responder.Overlay, "idp.qits"), p.ask(responder.Tunnel, "idp.qits"); o != "REFUSED" || u != "forwarded" {
		t.Fatal(o, u)
	}
	p.answers["deployer"] = list(service("events", "events"), service("registry", "registry"))
	p.converge()
	p.want("the registry", "events.qits A 10.231.0.3 private\nidp.qits A 10.231.0.2 private\nregistry.qits A 10.231.0.4 private")
	p.answers["deployer"] = list(service("events", "events"))
	p.converge()
	p.want("gone from the list", "events.qits A 10.231.0.3 private\nidp.qits A 10.231.0.2 private")
}

// A wrapper that no longer lists a source takes its names away. One that
// replaces it with another takes none away until that one has answered.
func TestAListIsHeldUntilTheSourceThatReplacesItAnswers(t *testing.T) {
	p := start(t)
	p.project = "acme"
	p.env.VIPs["dev-a"], p.env.VIPs["dev-b"] = "10.231.0.1", "10.231.0.2"
	p.answers["old"] = list(service("a", "a"), service("b", "b"))
	p.lists("old")
	p.converge()
	both := "a.acme A 10.231.0.1 private\nb.acme A 10.231.0.2 private"
	p.want("the old source", both)

	p.lists("new")
	p.asked = nil
	p.converge()
	p.want("the new source is away", both)
	if slices.Contains(p.asked, "old") {
		t.Fatal("a source that is no longer listed was asked")
	}
	if s := p.env.Engine.Sources().Projects[0].Sources; len(s) != 2 || !s[0].Listed || s[1].Listed || s[1].Application != "old" {
		t.Fatalf("%+v", s)
	}
	p.answers["new"] = list(service("a", "a"))
	p.converge()
	p.want("the new source answered", "a.acme A 10.231.0.1 private")

	// Listed again while it is away, the old one starts anew.
	p.answers["old"] = ""
	p.lists("new", "old")
	p.converge()
	p.want("the old list is forgotten", "a.acme A 10.231.0.1 private")

	p.lists()
	p.converge()
	p.want("no source", "")
	p.lists("new")
	p.converge()
	p.want("listed again", "a.acme A 10.231.0.1 private")
	p.event("ProjectDeleted", `{"projectId":"p","slug":"acme"}`)
	p.converge()
	p.want("the project is deleted", "")
}

// The platform's own project loses names one by one, and never all of them to
// one statement.
func TestThePlatformsOwnProjectKeepsItsNames(t *testing.T) {
	const a, b = "a.qits A 10.231.0.1 private", "b.qits A 10.231.0.2 private"
	begin := func(t *testing.T) *platform {
		p := start(t)
		p.env.VIPs["dev-a"], p.env.VIPs["dev-b"] = "10.231.0.1", "10.231.0.2"
		p.answers["one"] = list(service("a", "a"), service("b", "b"))
		p.lists("one")
		p.converge()
		p.want("the start", a+"\n"+b)
		return p
	}
	status := func(p *platform) names.ProjectStatus { return p.env.Engine.Sources().Projects[0] }
	ignored := func(p *platform) string {
		var out []string
		for _, i := range status(p).Ignored {
			out = append(out, i.Statement)
		}
		return strings.Join(out, " ")
	}
	t.Run("an event without a source", func(t *testing.T) {
		p := begin(t)
		p.lists()
		p.asked = nil
		p.converge()
		p.want("no source", a+"\n"+b)
		if ignored(p) != "no-source" || !slices.Contains(p.asked, "one") || !status(p).Sources[0].Listed {
			t.Fatalf("%q, asked %v, %+v", ignored(p), p.asked, status(p))
		}
		// The source goes on as before: it can still take one name away.
		p.answers["one"] = list(service("a", "a"))
		p.converge()
		p.want("a shorter list", a)
		// A newer event that states a source is followed, and ends the report.
		p.answers["two"] = list(service("b", "b"))
		p.lists("two")
		p.converge()
		p.want("replaced", b)
		if ignored(p) != "" {
			t.Fatal(ignored(p))
		}
	})
	t.Run("deleted and made again", func(t *testing.T) {
		p := begin(t)
		p.event("ProjectDeleted", `{"projectId":"p","slug":"qits"}`)
		p.converge()
		p.want("deleted", a+"\n"+b)
		if ignored(p) != "deleted" {
			t.Fatal(ignored(p))
		}
		p.event("ProjectCreated", `{"projectId":"another","slug":"qits","names":[]}`)
		p.asked = nil
		p.converge()
		p.want("made again without a source", a+"\n"+b)
		if ignored(p) != "no-source" || !slices.Contains(p.asked, "one") {
			t.Fatal(ignored(p), p.asked)
		}
	})
	t.Run("an empty list", func(t *testing.T) {
		p := begin(t)
		for _, body := range []string{list(), list(service("*", "a"))} {
			p.answers["one"] = body
			p.converge()
			p.want("empty", a+"\n"+b)
			if s := status(p).Sources[0]; s.Error == nil || *s.Names != 2 {
				t.Fatalf("%+v", s)
			}
		}
		// Nor does a new source with an empty list replace the old one's.
		p.answers["two"] = list()
		p.lists("two")
		p.converge()
		p.want("replaced by an empty list", a+"\n"+b)
		p.answers["two"] = list(service("a", "a"))
		p.converge()
		p.want("replaced", a)
	})
	t.Run("what the version before stored", func(t *testing.T) {
		p := begin(t)
		if _, err := p.env.DB.Exec(t.Context(), "update dns_project_sources set sources = '[]'; update dns_project set present = false"); err != nil {
			t.Fatal(err)
		}
		p.converge()
		p.want("no source and no project in the database", a+"\n"+b)
	})
	t.Run("another project", func(t *testing.T) {
		p := start(t)
		p.project = "acme"
		p.env.VIPs["dev-a"] = "10.231.0.1"
		p.answers["one"] = list(service("a", "a"))
		p.lists("one")
		p.converge()
		p.want("the start", "a.acme A 10.231.0.1 private")
		p.answers["one"] = list()
		p.converge()
		p.want("an empty list", "")
	})
}

// A project without a source for its own domain gets no name of its own, and
// a source changes nothing outside its project.
func TestNoDoorOfItsOwnAndNothingOutsideTheProject(t *testing.T) {
	p := start(t)
	p.event("ProjectCreated", `{"projectId":"q","slug":"acme","names":[]}`)
	p.zone.Put("_acme-challenge.qits", "TXT", apigen.Exposure{}, "digest")
	p.answers["evil"] = list(service("x", "x"), service("_acme-challenge", "x"), service("node.wohlben.eu", "x"), service("*", "x"))
	p.answers["late"] = list(service("x", "other"))
	p.env.VIPs["dev-x"], p.env.VIPs["dev-other"] = "10.231.0.1", "10.231.0.2"
	p.lists("evil", "late")
	p.converge()
	p.want("the zone", "_acme-challenge.qits TXT digest \nx.qits A 10.231.0.1 private")
	if got := p.ask(responder.Overlay, "acme"); got != "REFUSED" {
		t.Fatal(got)
	}
	s := p.env.Engine.Sources()
	if len(s.Refused) != 3 || len(s.Clashes) != 1 || s.Clashes[0].Application != "late" {
		t.Fatalf("%+v", s)
	}
	for _, own := range []string{"node", "@"} {
		if r, ok := p.zone.RRSets[own+"/A"]; !ok || r.Values[0] != "46.224.171.33" {
			t.Fatalf("%s: %+v", own, r)
		}
	}
}
