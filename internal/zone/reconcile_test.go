package zone

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// The zone reconciler against a fake zone and a hand-built input: the edge's
// HostRecordsTest (qits-2273, qits-2292), ported case by case. The cases of
// the qits-2292 migration of hand-made records are not ported, because the
// migration is not.

const (
	// vip is the service VIP every private deployment of an estate has,
	// unless its vips say otherwise.
	vip    = "10.231.0.50"
	nodeIP = "46.224.171.33"
	target = "node.wohlben.eu."
)

// fakeZone is a zone held in memory, every write recorded in order.
type fakeZone struct {
	rrsets map[string]RRSet
	writes []string
	// hooks let a case refuse a call.
	onOwned  func() error
	onGet    func(name, typ string) error
	onCreate func(name string) error
}

func newZone() *fakeZone { return &fakeZone{rrsets: map[string]RRSet{}} }

// put stores an RRSet; exposure "" is a hand-made record with another label.
func (z *fakeZone) put(name, typ string, ttl int, exposure string, values ...string) {
	labels := map[string]string{"someone": "by-hand"}
	if exposure != "" {
		labels = map[string]string{OwnerLabel: exposure}
	}
	z.rrsets[name+"/"+typ] = RRSet{Name: name, Type: typ, TTL: ttl, Labels: labels, Values: values}
}

func (z *fakeZone) at(name, typ string) (RRSet, bool) {
	r, ok := z.rrsets[name+"/"+typ]
	return r, ok
}

func (z *fakeZone) Owned(context.Context) ([]RRSet, error) {
	if z.onOwned != nil {
		if err := z.onOwned(); err != nil {
			return nil, err
		}
	}
	keys := slices.Sorted(maps.Keys(z.rrsets))
	var out []RRSet
	for _, k := range keys {
		if r := z.rrsets[k]; r.Owned() && isType(r.Type) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (z *fakeZone) Get(_ context.Context, name, typ string) (*RRSet, error) {
	if z.onGet != nil {
		if err := z.onGet(name, typ); err != nil {
			return nil, err
		}
	}
	if r, ok := z.at(name, typ); ok {
		return &r, nil
	}
	return nil, nil
}

func (z *fakeZone) Create(_ context.Context, name, typ string, values []string, exposure string) error {
	if z.onCreate != nil {
		if err := z.onCreate(name); err != nil {
			z.writes = append(z.writes, "refused "+name)
			return err
		}
	}
	z.writes = append(z.writes, "create "+name+" "+typ+" "+strings.Join(values, ","))
	_, cname := z.rrsets[name+"/CNAME"]
	for k := range z.rrsets {
		if strings.HasPrefix(k, name+"/") && (typ == "CNAME" || cname) {
			return errors.New("HTTP 422: a CNAME cannot stand beside another record")
		}
	}
	z.put(name, typ, TTL, exposure, values...)
	return nil
}

func (z *fakeZone) SetRecords(_ context.Context, name, typ string, values []string) error {
	z.writes = append(z.writes, "set "+name+" "+typ+" "+strings.Join(values, ","))
	r := z.rrsets[name+"/"+typ]
	r.Values = values
	z.rrsets[name+"/"+typ] = r
	return nil
}

func (z *fakeZone) ChangeTTL(_ context.Context, name, typ string) error {
	z.writes = append(z.writes, "ttl "+name+" "+typ)
	r := z.rrsets[name+"/"+typ]
	r.TTL = TTL
	z.rrsets[name+"/"+typ] = r
	return nil
}

func (z *fakeZone) SetLabels(_ context.Context, name, typ string, labels map[string]string) error {
	z.writes = append(z.writes, "label "+name+" "+typ+" "+labels[OwnerLabel])
	r := z.rrsets[name+"/"+typ]
	r.Labels = labels
	z.rrsets[name+"/"+typ] = r
	return nil
}

func (z *fakeZone) Delete(_ context.Context, name, typ string) error {
	z.writes = append(z.writes, "delete "+name+" "+typ)
	delete(z.rrsets, name+"/"+typ)
	return nil
}

// estate is the input a pass reads, every field settable by a case.
type estate struct {
	authoritative bool
	vip           string
	node          []string
	projects      map[string]bool
	environments  []string
	deployments   []records.Deployment
	vips          map[string]string
}

func newEstate() *estate {
	return &estate{authoritative: true, vip: vip, projects: map[string]bool{"qits": false}, environments: []string{"dev"}}
}

// withdraw is a private (or other) deployment with a host.
func (e *estate) withdraw(env, app, host, exposure string) *estate {
	e.deployments = append(e.deployments, records.Deployment{Environment: env, Application: app, Host: host, Exposure: exposure})
	return e
}

// serve is a public deployment per host.
func (e *estate) serve(env string, hosts ...string) *estate {
	for _, h := range hosts {
		e.deployments = append(e.deployments, records.Deployment{Environment: env, Application: "app-" + h, Host: h, Exposure: "public"})
	}
	return e
}

func (e *estate) input() Input {
	return Input{
		Authoritative: e.authoritative,
		State: records.State{Domain: "wohlben.eu", Environments: e.environments, Default: "dev",
			Projects: e.projects, Deployments: e.deployments},
		NodeAddress: e.node,
		VIP: func(alias string) (string, bool) {
			if v, ok := e.vips[alias]; ok {
				return v, ok
			}
			return e.vip, e.vip != ""
		},
	}
}

type harness struct {
	zone   *fakeZone
	estate *estate
	asked  int
	r      *Reconciler
}

func newHarness() *harness {
	h := &harness{zone: newZone(), estate: newEstate()}
	h.r = &Reconciler{
		Input: func(context.Context) (Input, error) { return h.estate.input(), nil },
		Zone: func(context.Context) (Records, error) {
			h.asked++
			return h.zone, nil
		},
		Write: true,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return h
}

func (h *harness) pass(t *testing.T) {
	t.Helper()
	if err := h.r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, want, got []string, msg ...string) {
	t.Helper()
	if !slices.Equal(want, got) {
		t.Fatalf("%s\nwant %q\n got %q", strings.Join(msg, " "), want, got)
	}
}

// converged puts the platform labels' CNAMEs of the qits project in place,
// which the edge's suite did not plan (its estate left PlatformApps out).
func converged(z *fakeZone) {
	z.put("idp.qits", "CNAME", 60, Public, target)
	z.put("registry.qits", "CNAME", 60, Public, target)
}

// ---- the private hosts (qits-2273) ----

func TestCreatesTheMissingRecordsForEveryPrivateHost(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private").withdraw("dev", "qits-mcp", "mcp", "private")
	h.pass(t)
	equal(t, []string{"create mcp.qits A " + vip, "create projects.qits A " + vip}, h.zone.writes)
	if h.asked != 1 {
		t.Fatalf("the zone was asked for %d times", h.asked)
	}
	for _, r := range h.zone.rrsets {
		if r.TTL != TTL {
			t.Fatalf("%s has ttl %d", r.Name, r.TTL)
		}
	}
	if r, _ := h.zone.at("mcp.qits", "A"); r.Exposure() != Private {
		t.Fatalf("mcp.qits is labelled %q", r.Exposure())
	}
	h.zone.writes = nil
	h.pass(t)
	equal(t, nil, h.zone.writes, "a converged zone is left alone")
}

func TestDeletesTheStaleLabelledOnes(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("projects.qits", "A", 60, Private, vip)
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{"delete retired.qits A"}, h.zone.writes)
}

func TestLeavesUnlabelledRRSetsAlone(t *testing.T) {
	h := newHarness()
	h.zone.put("status.qits", "A", 300, "", "203.0.113.7")
	h.zone.put("_acme-challenge.qits", "TXT", 300, "", `"digest"`)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if len(h.zone.rrsets) != 2 {
		t.Fatal("both are still there")
	}
}

func TestANameThatHoldsAnUnlabelledAOrCNAMEIsSkipped(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private").
		withdraw("dev", "qits-mcp", "mcp", "private").
		withdraw("dev", "qits-ci", "ci", "private")
	h.zone.put("projects.qits", "A", 300, "", "203.0.113.7")
	h.zone.put("mcp.qits", "CNAME", 300, "", "elsewhere.example.")
	h.zone.put("ci.qits", "TXT", 300, "", `"not an address"`)
	h.pass(t)
	equal(t, []string{"create ci.qits A " + vip}, h.zone.writes, "a TXT is no collision")
	if r, _ := h.zone.at("projects.qits", "A"); r.Values[0] != "203.0.113.7" {
		t.Fatal(r)
	}
}

func TestWithoutANodeAddressNothingIsWrittenBeforeTheProjectionIsAuthoritative(t *testing.T) {
	h := newHarness()
	h.estate.authoritative = false
	h.estate.withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if h.asked != 0 {
		t.Fatal("the zone is not even read")
	}
}

// Without a node address the private half still runs (qits-3261: it needs
// no vip address any more).
func TestWithoutANodeAddressThePrivateHalfStillRuns(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{"create projects.qits A " + vip, "delete retired.qits A"}, h.zone.writes)
}

// The edge's dormant-writer case: the process that does not hold the writer
// lock makes no Hetzner call (qits-3256 D6 replaces the qits-2784 gate).
func TestAProcessWithoutTheWriterLockMakesNoHetznerCall(t *testing.T) {
	h := newHarness()
	h.r.Lock = func(context.Context) (func(), bool, error) { return nil, false, nil }
	h.estate.node = []string{nodeIP}
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if h.asked != 0 {
		t.Fatal("the zone was read")
	}
}

func TestAZoneThatCannotBeReachedWritesNothing(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private")
	h.r.Zone = func(context.Context) (Records, error) { return nil, errors.New("the Hetzner token file is empty") }
	if err := h.r.Pass(context.Background()); err == nil {
		t.Fatal("the pass succeeded")
	}
	equal(t, nil, h.zone.writes)
}

func TestAChangedValueIsSetAndAWrongTTLChanged(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("dev", "qits-projects", "projects", "private").withdraw("dev", "qits-mcp", "mcp", "private")
	h.zone.put("projects.qits", "A", 60, Private, "10.231.0.9")
	h.zone.put("mcp.qits", "A", 300, Private, vip)
	h.pass(t)
	equal(t, []string{"ttl mcp.qits A", "set projects.qits A " + vip}, h.zone.writes)
	if r, _ := h.zone.at("mcp.qits", "A"); r.TTL != 60 {
		t.Fatal(r)
	}
}

func TestAFailedListAbortsThePassWithNoWrites(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.zone.onOwned = func() error { return errors.New("HTTP 503") }
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.r.Safely(context.Background())
	equal(t, nil, h.zone.writes)
}

func TestAFailedLookupAbortsThePassBeforeAnyWrite(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.zone.onGet = func(string, string) error { return errors.New("HTTP 503") }
	h.zone.put("stale.qits", "CNAME", 60, Public, target)
	h.r.Safely(context.Background())
	equal(t, nil, h.zone.writes)
}

// ---- the public names (qits-2292) ----

func names(ws []Want) []string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Name)
	}
	sort.Strings(out)
	return out
}

func TestTheDesiredSetIsTheNodeTheApexAndACNAMEPerHostAndDoor(t *testing.T) {
	s := records.State{Domain: "wohlben.eu", Environments: []string{"dev", "prod"}, Default: "dev",
		Projects: map[string]bool{"qits": false, "acme": true},
		Deployments: []records.Deployment{
			{Environment: "dev", Application: "qits-ci", Host: "ci"},
			{Environment: "dev", Application: "qits-landing", Host: "landing"},
			{Environment: "prod", Application: "qits-ci", Host: "ci"},
			{Environment: "dev", Application: "qits-projects", Host: "projects", Exposure: "private"},
		}}
	p := MakePlan(records.Build(s, nil), Inputs{Node: []string{nodeIP, "2a01:4f8:c17:1::1"}, VIP: everyVIP})
	wantNode := []Want{{"node", "A", []string{nodeIP}, Public}, {"node", "AAAA", []string{"2a01:4f8:c17:1::1"}, Public}}
	if !wantsEqual(wantNode, p.Node) {
		t.Fatalf("node %v", p.Node)
	}
	wantApex := []Want{{"@", "A", []string{nodeIP}, Public}, {"@", "AAAA", []string{"2a01:4f8:c17:1::1"}, Public}}
	if !wantsEqual(wantApex, p.Apex) {
		t.Fatalf("apex %v", p.Apex)
	}
	// qits is env-less: its apps in the default environment only, its door,
	// and `landing` IS the door. acme has environments: a door per
	// environment beside its own, and the apps under each.
	equal(t, []string{"acme", "ci.dev.acme", "ci.prod.acme", "ci.qits", "dev.acme", "idp.dev.acme", "idp.prod.acme",
		"idp.qits", "prod.acme", "qits", "registry.dev.acme", "registry.prod.acme", "registry.qits"}, names(p.CNAMEs))
	for _, w := range p.CNAMEs {
		if w.Type != "CNAME" || !slices.Equal(w.Values, []string{target}) || w.Exposure != Public {
			t.Fatal(w)
		}
	}
	if !wantsEqual([]Want{{"projects.dev.acme", "A", []string{vip}, Private}, {"projects.qits", "A", []string{vip}, Private}}, p.Privates) {
		t.Fatalf("privates %v", p.Privates)
	}
}

func wantsEqual(a, b []Want) bool {
	return slices.EqualFunc(a, b, func(x, y Want) bool {
		return x.Name == y.Name && x.Type == y.Type && x.Exposure == y.Exposure && slices.Equal(x.Values, y.Values)
	})
}

func TestAPlatformLabelWithdrawnAsPrivateGetsItsVIPNotACNAME(t *testing.T) {
	// qits-2747, qits-2829: a code label follows the deployer's exposure.
	s := records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []records.Deployment{
			{Environment: "dev", Application: "qits-idp", Host: "idp", Exposure: "private"},
			{Environment: "dev", Application: "qits-artifacts", Host: "registry", Exposure: "private"},
		}}
	p := MakePlan(records.Build(s, nil), Inputs{Node: []string{nodeIP}, VIP: everyVIP})
	cnames := names(p.CNAMEs)
	if slices.Contains(cnames, "idp.qits") || slices.Contains(cnames, "registry.qits") {
		t.Fatal(cnames)
	}
	equal(t, []string{"idp.qits", "registry.qits"}, names(p.Privates))
}

func TestTheDesiredSetHasACNAMEPerPlatformAppInEveryServedEnvironment(t *testing.T) {
	s := records.State{Domain: "wohlben.eu", Environments: []string{"dev", "prod"}, Default: "dev",
		Projects: map[string]bool{"qits": false, "acme": true},
		Deployments: []records.Deployment{
			{Environment: "dev", Application: "qits-ci", Host: "ci"},
			{Environment: "dev", Application: "qits-artifacts", Host: "registry"},
		}}
	got := names(MakePlan(records.Build(s, nil), Inputs{Node: []string{nodeIP}}).CNAMEs)
	for _, app := range []string{"registry", "idp"} {
		for _, n := range []string{app + ".qits", app + ".dev.acme", app + ".prod.acme"} {
			count := 0
			for _, g := range got {
				if g == n {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("%s %d times", n, count)
			}
		}
	}
	if !slices.Contains(got, "ci.qits") || slices.Contains(got, "ci.prod.acme") {
		t.Fatal("the deployments serve ci in dev only", got)
	}
}

func TestTheSeedPassWritesTheNodeTheApexAndThePlatformAppsAndDeletesNothing(t *testing.T) {
	h := newHarness()
	h.estate.authoritative = false
	h.estate.node = []string{nodeIP}
	h.estate.projects = map[string]bool{}
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("retired.qits", "CNAME", 60, Public, target)
	h.zone.put("stale.qits", "A", 60, Private, vip)
	h.pass(t)
	// No project yet: qits is composed anyway, the way the edge routes it.
	equal(t, []string{"create node A " + nodeIP, "create idp.qits CNAME " + target, "create registry.qits CNAME " + target,
		"create @ A " + nodeIP}, h.zone.writes)
	if _, ok := h.zone.at("retired.qits", "CNAME"); !ok {
		t.Fatal("deleted")
	}
	if _, ok := h.zone.at("stale.qits", "A"); !ok {
		t.Fatal("deleted")
	}
	h.zone.writes = nil
	h.pass(t)
	equal(t, nil, h.zone.writes, "a seeded zone is left alone")

	h.estate.authoritative = true
	h.estate.projects = map[string]bool{"qits": false}
	h.pass(t)
	if !slices.Contains(h.zone.writes, "delete retired.qits CNAME") {
		t.Fatal("the full pass takes over", h.zone.writes)
	}
}

func TestTheSeedPassSkipsACollidingUnlabelledRecordAndSwitchesNoType(t *testing.T) {
	h := newHarness()
	h.estate.authoritative = false
	h.estate.node = []string{nodeIP}
	h.zone.put("registry.qits", "A", 300, "", "203.0.113.7")
	h.zone.put("idp.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{"create node A " + nodeIP, "create @ A " + nodeIP}, h.zone.writes)
	if r, _ := h.zone.at("registry.qits", "A"); r.Values[0] != "203.0.113.7" {
		t.Fatal(r)
	}
	if r, _ := h.zone.at("idp.qits", "A"); r.Exposure() != Private {
		t.Fatal(r)
	}
}

func TestAProjectWithTheSlugNodeGetsNoNodeRecordAndNoCNAME(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.projects = map[string]bool{"qits": false, "node": false}
	h.estate.serve("dev", "ci")
	h.zone.put("node", "A", 60, Public, nodeIP)
	p := MakePlan(records.Build(h.estate.input().State, nil), Inputs{Node: h.estate.node})
	if len(p.Node) != 0 || slices.Contains(names(p.CNAMEs), "node") {
		t.Fatal(p)
	}
	converged(h.zone)
	h.zone.put("qits", "CNAME", 60, Public, target)
	h.zone.put("ci.qits", "CNAME", 60, Public, target)
	h.pass(t)
	equal(t, []string{"create @ A " + nodeIP}, h.zone.writes, "the apex, and nothing else")
	if _, ok := h.zone.at("node", "A"); !ok {
		t.Fatal("the reserved name is not deleted either")
	}
}

func TestAFreshZoneGetsTheNodeFirstThenTheCNAMEsThenTheApex(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci", "idp").withdraw("dev", "qits-projects", "projects", "private")
	h.pass(t)
	equal(t, []string{
		"create node A " + nodeIP,
		"create projects.qits A " + vip,
		"create ci.qits CNAME " + target,
		"create idp.qits CNAME " + target,
		"create registry.qits CNAME " + target,
		"create qits CNAME " + target,
		"create @ A " + nodeIP,
	}, h.zone.writes)
	if r, _ := h.zone.at("ci.qits", "CNAME"); r.Exposure() != Public {
		t.Fatal(r)
	}
	h.zone.writes = nil
	h.pass(t)
	equal(t, nil, h.zone.writes, "a converged zone is left alone")
}

func TestANodeThatCannotBeWrittenGetsNoCNAMEWritten(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci")
	h.zone.onCreate = func(name string) error {
		if name == "node" {
			return errors.New("HTTP 422")
		}
		return nil
	}
	h.pass(t)
	equal(t, []string{"refused node", "create @ A " + nodeIP}, h.zone.writes)
}

func TestDeletesComeAfterEveryCreate(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci")
	h.zone.put("retired.qits", "CNAME", 60, Public, target)
	h.zone.put("node", "AAAA", 60, Public, "2a01:4f8:c17:1::1")
	h.pass(t)
	equal(t, []string{
		"create node A " + nodeIP,
		"create ci.qits CNAME " + target,
		"create idp.qits CNAME " + target,
		"create registry.qits CNAME " + target,
		"create qits CNAME " + target,
		"create @ A " + nodeIP,
		"delete node AAAA",
		"delete retired.qits CNAME",
	}, h.zone.writes)
}

func TestAnApplicationTurningPublicSwitchesItsRecordInOnePass(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "stt")
	h.zone.put("node", "A", 60, Public, nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("qits", "CNAME", 60, Public, target)
	converged(h.zone)
	h.zone.put("stt.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{"delete stt.qits A", "create stt.qits CNAME " + target}, h.zone.writes)
}

func TestAnApplicationTurningPrivateSwitchesItsRecordInOnePass(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.withdraw("dev", "qits-stt", "stt", "private")
	h.zone.put("node", "A", 60, Public, nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("qits", "CNAME", 60, Public, target)
	converged(h.zone)
	h.zone.put("stt.qits", "CNAME", 60, Public, target)
	h.pass(t)
	equal(t, []string{"delete stt.qits CNAME", "create stt.qits A " + vip}, h.zone.writes)
}

func TestAnUnlabelledCNAMEAtAPublicNameIsSkipped(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "status")
	h.zone.put("status.qits", "CNAME", 300, "", "statuspage.example.")
	h.pass(t)
	for _, w := range h.zone.writes {
		if strings.Contains(w, "status.qits") {
			t.Fatal(w)
		}
	}
}

func TestWithoutANodeAddressNoPublicRecordIsWrittenOrDeleted(t *testing.T) {
	h := newHarness()
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("ci.qits", "CNAME", 60, Public, target)
	h.zone.put("retired.qits", "CNAME", 60, Public, target)
	h.zone.put("qits", "A", 300, "", nodeIP)
	h.zone.put("*.qits", "A", 300, "", nodeIP)
	h.pass(t)
	equal(t, []string{"create projects.qits A " + vip}, h.zone.writes)
	if _, ok := h.zone.at("retired.qits", "CNAME"); !ok {
		t.Fatal("deleted")
	}
}

// A private name whose service VIP is not known yet is neither written nor
// deleted; the public part runs.
func TestAPrivateNameWithoutAKnownVIPStays(t *testing.T) {
	h := newHarness()
	h.estate.vip = ""
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.zone.put("projects.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{
		"create node A " + nodeIP,
		"create ci.qits CNAME " + target,
		"create idp.qits CNAME " + target,
		"create registry.qits CNAME " + target,
		"create qits CNAME " + target,
		"create @ A " + nodeIP,
	}, h.zone.writes)
	if _, ok := h.zone.at("projects.qits", "A"); !ok {
		t.Fatal("deleted")
	}
}

func TestOwnedShadowsAreSwitchedOrDeleted(t *testing.T) {
	h := newHarness()
	h.zone.put("*", "A", 300, "", nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("projects.qits", "A", 60, Private, vip)
	h.zone.put("qits", "A", 60, Private, nodeIP)
	h.zone.put("*.qits", "A", 60, Private, nodeIP)
	h.zone.put("acme", "A", 60, Private, nodeIP)
	h.zone.put("*.acme", "A", 60, Private, nodeIP)
	h.estate.node = []string{nodeIP}
	h.estate.projects = map[string]bool{"qits": false, "acme": false}
	h.estate.serve("dev", "ci").withdraw("dev", "qits-projects", "projects", "private")
	h.pass(t)
	// The door switches A -> CNAME back to back; the wildcard shadows go last.
	w := h.zone.writes
	i := slices.Index(w, "delete qits A")
	if i < 0 || w[i+1] != "create qits CNAME "+target {
		t.Fatal(w)
	}
	i = slices.Index(w, "delete acme A")
	if i < 0 || w[i+1] != "create acme CNAME "+target {
		t.Fatal(w)
	}
	last := slices.Sorted(slices.Values(w[len(w)-2:]))
	equal(t, []string{"delete *.acme A", "delete *.qits A"}, last)
	if _, ok := h.zone.at("projects.qits", "A"); !ok {
		t.Fatal("deleted")
	}
	if r, _ := h.zone.at("*", "A"); r.Owned() {
		t.Fatal(r)
	}
}

func TestWithoutANodeAddressOwnedShadowsStay(t *testing.T) {
	h := newHarness()
	h.zone.put("projects.qits", "A", 60, Private, vip)
	h.zone.put("qits", "A", 60, Private, nodeIP)
	h.zone.put("*.qits", "A", 60, Private, nodeIP)
	h.estate.withdraw("dev", "qits-projects", "projects", "private")
	h.pass(t)
	equal(t, nil, h.zone.writes, "they may still be what answers below them")
}

func TestAHandMadeApexIsLeftAlone(t *testing.T) {
	h := newHarness()
	h.zone.put("@", "A", 300, "", "203.0.113.7")
	h.estate.node = []string{nodeIP}
	h.pass(t)
	for _, w := range h.zone.writes {
		if strings.Contains(w, " @ ") {
			t.Fatal(w)
		}
	}
	if r, _ := h.zone.at("@", "A"); r.Owned() || r.Values[0] != "203.0.113.7" {
		t.Fatal(r)
	}
}

// The edge adopted a hand-made apex whose value was the node's (qits-2292);
// that migration is finished and not ported, so the hand-made A is skipped
// and the AAAA beside it still created.
func TestAnIPv6NodeAddressAddsAnAAAABesideTheHandMadeApexA(t *testing.T) {
	h := newHarness()
	h.zone.put("@", "A", 60, "", nodeIP)
	h.estate.node = []string{nodeIP, "2a01:4f8:c17:1::1"}
	h.pass(t)
	if slices.Contains(h.zone.writes, "label @ A public") {
		t.Fatal("adopted", h.zone.writes)
	}
	for _, want := range []string{"create @ AAAA 2a01:4f8:c17:1::1", "create node AAAA 2a01:4f8:c17:1::1"} {
		if !slices.Contains(h.zone.writes, want) {
			t.Fatal(want, h.zone.writes)
		}
	}
}

func TestTheNodeAddressIsReadAsLiteralsOnly(t *testing.T) {
	var invalid []string
	got := NodeAddresses([]string{" 46.224.171.33", "2A01:4f8:c17:1::1", "node.example.com", "", "46.224.171.33"},
		func(v string) { invalid = append(invalid, v) })
	equal(t, []string{nodeIP, "2a01:4f8:c17:1::1"}, got)
	equal(t, []string{"node.example.com"}, invalid)
}

// ---- qits-3256: shadow mode, the service target and public names ----

func TestShadowModeWritesNothingAndReportsTheDiff(t *testing.T) {
	h := newHarness()
	h.r.Write = false
	h.r.Lock = func(context.Context) (func(), bool, error) { t.Fatal("shadow takes no lock"); return nil, false, nil }
	h.estate.node = []string{nodeIP}
	h.estate.serve("dev", "stt")
	h.zone.put("node", "A", 300, Public, nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("qits", "CNAME", 60, Public, target)
	converged(h.zone)
	h.zone.put("stt.qits", "A", 60, Private, vip)
	h.zone.put("retired.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes, "shadow never writes")
	rep := h.r.Last()
	if rep.Mode != "shadow" || len(rep.Create) != 1 || rep.Create[0].Name != "stt.qits" || rep.Create[0].Type != "CNAME" {
		t.Fatalf("%+v", rep)
	}
	if len(rep.Set) != 1 || rep.Set[0].Name != "node" {
		t.Fatalf("set %+v", rep.Set)
	}
	var deleted []string
	for _, c := range rep.Delete {
		deleted = append(deleted, c.Name+" "+c.Type)
	}
	equal(t, []string{"stt.qits A", "retired.qits A"}, deleted)
}

func TestAPrivateNameIsTheVIPAndWaitsWhileItIsUnknown(t *testing.T) {
	h := newHarness()
	h.estate.deployments = []records.Deployment{
		{Environment: "dev", Application: "qits-mirror", Host: "mirror", Exposure: "private"},
		{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
	}
	h.estate.vip = ""
	h.estate.vips = map[string]string{"dev-qits-mirror": "10.231.0.7"}
	h.zone.put("ci.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, []string{"create mirror.qits A 10.231.0.7"}, h.zone.writes, "ci's VIP is unknown: its record is neither moved nor deleted")
}

func TestAPublicNameOfAPrivateDeploymentIsACNAME(t *testing.T) {
	h := newHarness()
	h.estate.node = []string{nodeIP}
	h.estate.deployments = []records.Deployment{
		{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private", PublicName: true},
	}
	h.zone.put("node", "A", 60, Public, nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("qits", "CNAME", 60, Public, target)
	converged(h.zone)
	h.pass(t)
	equal(t, []string{"create public.qits CNAME " + target}, h.zone.writes)
}

// The live case of 2026-12-07: the edge holds public.qits as a private A,
// qits-dns wants the public CNAME. In shadow every log line says nothing was
// written.
func TestShadowNeverLogsAsIfItHadWritten(t *testing.T) {
	h := newHarness()
	var logs strings.Builder
	h.r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.r.Write = false
	h.estate.node = []string{nodeIP}
	h.estate.deployments = []records.Deployment{
		{Environment: "dev", Application: "qits-public", Host: "public", Exposure: "private", PublicName: true},
	}
	h.zone.put("node", "A", 60, Public, nodeIP)
	h.zone.put("@", "A", 60, Public, nodeIP)
	h.zone.put("qits", "CNAME", 60, Public, target)
	converged(h.zone)
	h.zone.put("public.qits", "A", 60, Private, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes, "shadow never writes")
	rep := h.r.Last()
	if len(rep.Create) != 1 || len(rep.Delete) != 1 {
		t.Fatalf("%+v", rep)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("one line for the switch, one per change:\n%s", logs.String())
	}
	for _, line := range lines {
		if !strings.Contains(line, "nothing written") || strings.Contains(line, "switched") || strings.Contains(line, "created") || strings.Contains(line, "deleted") {
			t.Fatalf("a shadow line reads like a write: %s", line)
		}
	}
}

// Two writers: the edge puts back what qits-dns changed. The second pass
// repeats the change, and says another process writes the zone.
func TestAChangePutBackBetweenTwoWritePassesIsAWARN(t *testing.T) {
	h := newHarness()
	var logs strings.Builder
	h.r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.estate.withdraw("dev", "qits-ci", "ci", "private")
	h.pass(t)
	h.pass(t)
	if strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("a converged zone is no contest:\n%s", logs.String())
	}
	delete(h.zone.rrsets, "ci.qits/A") // the other writer
	h.pass(t)
	if !strings.Contains(logs.String(), "level=WARN msg=\"zone record was changed back since this service last changed it") {
		t.Fatalf("no WARN:\n%s", logs.String())
	}
}

// With the edges gone (qits-3261) a private name's zone record is its
// service VIP, and a private name whose VIP is
// not known yet is neither written nor deleted.
func TestAPrivateNameIsWrittenWithItsServiceVIP(t *testing.T) {
	s := records.State{Domain: "wohlben.eu", Environments: []string{"dev"}, Default: "dev", Projects: map[string]bool{"qits": false},
		Deployments: []records.Deployment{
			{Environment: "dev", Application: "qits-ci", Host: "ci", Exposure: "private"},
			{Environment: "dev", Application: "qits-docs", Host: "docs", Exposure: "private"},
			{Environment: "dev", Application: "qits-stt", Host: "stt", Exposure: "private"},
		}}
	vips := map[string]string{"dev-qits-ci": "10.231.0.3", "dev-qits-docs": "10.231.0.4"}
	p := MakePlan(records.Build(s, nil), Inputs{Node: []string{nodeIP}, VIP: func(a string) (string, bool) { v, ok := vips[a]; return v, ok }})
	if !p.PrivateActive {
		t.Fatal("the private half is active")
	}
	if !wantsEqual([]Want{{"ci.qits", "A", []string{"10.231.0.3"}, Private}, {"docs.qits", "A", []string{"10.231.0.4"}, Private}}, p.Privates) {
		t.Fatalf("privates %v", p.Privates)
	}
	if !p.Reserved["stt.qits"] {
		t.Fatalf("reserved %v", p.Reserved)
	}
}

// everyVIP knows vip for every alias.
func everyVIP(string) (string, bool) { return vip, true }

// What a name source can state and a composed name cannot (qits-4994).
func TestThePlanOfTheTargetsASourceStates(t *testing.T) {
	name := func(n, exposure string) records.SourceName { return records.SourceName{Name: n, Exposure: exposure} }
	both, out, gone, loop, public := name("both", "private"), name("out", "public"), name("gone", "public"), name("loop", "private"), name("public", "public")
	both.Addresses, out.CNAME, gone.CNAME, loop.CNAME, public.CNAME = []string{"10.0.0.1", "fd00::1"}, "www.example.org", "gone.example.org", "loop.acme.wohlben.eu", "node.wohlben.eu"
	model, _ := records.FromSources("wohlben.eu", "dev", []records.ProjectSources{{Project: "acme", Lists: []records.SourceList{{Names: []records.SourceName{both, out, gone, loop, public}}}}})
	p := MakePlan(model, Inputs{Node: []string{"192.0.2.1"}, VIP: func(string) (string, bool) { return "", false },
		Host: func(n string) ([]netip.Addr, bool) {
			if n == "www.example.org" {
				return []netip.Addr{netip.MustParseAddr("192.0.2.9")}, true
			}
			return nil, false
		}})
	var got []string
	for _, w := range p.Wants() {
		got = append(got, w.Name+" "+w.Type+" "+strings.Join(w.Values, ",")+" "+w.Exposure)
	}
	want := []string{"node A 192.0.2.1 public", "both.acme A 10.0.0.1 private", "both.acme AAAA fd00::1 private",
		"public.acme CNAME node.wohlben.eu. public", "out.acme CNAME www.example.org. public", "@ A 192.0.2.1 public"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	if !p.Reserved["gone.acme"] || !p.Reserved["loop.acme"] || len(p.Reserved) != 2 {
		t.Fatalf("a CNAME without an address is neither written nor deleted: %v", p.Reserved)
	}
}
