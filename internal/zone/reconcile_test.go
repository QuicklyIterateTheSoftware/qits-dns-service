package zone

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

const (
	// vip is the service VIP every private deployment of an estate has,
	// unless its vips say otherwise.
	vip    = "10.231.0.50"
	nodeIP = "46.224.171.33"
	nodeV6 = "2a01:4f8:c17:1::1"
	// target is what public names pointed at before qits-4989.
	target = "node.wohlben.eu."
	// ingressHost is a node's public ingress name from the nodes name source.
	ingressHost = "public.box.nodes.wohlben.eu"
)

// fakeZone is a zone held in memory, every write recorded in order.
type fakeZone struct {
	rrsets map[string]RRSet
	writes []string
	// hooks let a case refuse a call.
	onOwned  func() error
	onGet    func(name, typ string) error
	onCreate func(name, typ string) error
	onDelete func(name, typ string) error
}

func newZone() *fakeZone { return &fakeZone{rrsets: map[string]RRSet{}} }

// put stores an RRSet; exposure "" is a hand-made record with another label.
func (z *fakeZone) put(name, typ string, ttl int, exposure apigen.Exposure, values ...string) {
	labels := map[string]string{"someone": "by-hand"}
	if !exposure.IsZero() {
		labels = map[string]string{OwnerLabel: exposure.String()}
	}
	z.rrsets[name+"/"+typ] = RRSet{Name: name, Type: typ, TTL: ttl, Labels: labels, Values: values}
}

func (z *fakeZone) at(name, typ string) (RRSet, bool) {
	r, ok := z.rrsets[name+"/"+typ]
	return r, ok
}

// refusing refuses the first n creates of name/typ.
func (z *fakeZone) refusing(name, typ string, n int) {
	z.onCreate = func(gotName, gotTyp string) error {
		if gotName == name && gotTyp == typ && n > 0 {
			n--
			return errors.New("HTTP 503")
		}
		return nil
	}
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

func (z *fakeZone) Create(_ context.Context, name, typ string, values []string, exposure apigen.Exposure) error {
	if z.onCreate != nil {
		if err := z.onCreate(name, typ); err != nil {
			z.writes = append(z.writes, "refused "+name+" "+typ)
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
	if z.onDelete != nil {
		if err := z.onDelete(name, typ); err != nil {
			z.writes = append(z.writes, "refused delete "+name+" "+typ)
			return err
		}
	}
	z.writes = append(z.writes, "delete "+name+" "+typ)
	delete(z.rrsets, name+"/"+typ)
	return nil
}

// estate is the input a pass reads, every field settable by a case.
type estate struct {
	authoritative bool
	vip           string
	// ingress is the public addresses published at public.box.nodes.<domain>,
	// when non-empty.
	ingress []string
	// projects are the projects whose own domain is a CNAME to ingressHost.
	projects []string
	names    []records.SourceName
	vips     map[string]string
	// given, when not nil, are the names a source ever gave; nil is every
	// name, so that a case about something else needs no list.
	given map[string]bool
}

func newEstate() *estate {
	return &estate{authoritative: true, vip: vip}
}

// withdraw is a private service of the qits project.
func (e *estate) withdraw(app, host string) *estate {
	e.names = append(e.names, records.SourceName{Name: host, Exposure: apigen.ExposurePrivate.String(), Service: "dev-" + app})
	return e
}

// serve is a public CNAME of the qits project pointing at ingressHost.
func (e *estate) serve(hosts ...string) *estate {
	for _, h := range hosts {
		e.names = append(e.names, records.SourceName{Name: h, Exposure: apigen.ExposurePublic.String(), CNAME: ingressHost})
	}
	return e
}

// serveAddresses is a public addresses record of the qits project.
func (e *estate) serveAddresses(host string, addrs ...string) *estate {
	e.names = append(e.names, records.SourceName{Name: host, Exposure: apigen.ExposurePublic.String(), Addresses: addrs})
	return e
}

func (e *estate) model() *records.Model {
	var all []records.ProjectSources
	if len(e.ingress) > 0 {
		all = append(all, records.ProjectSources{Project: "nodes", Lists: []records.SourceList{{Application: "nodes-control",
			Names: []records.SourceName{{Name: "public.box", Exposure: apigen.ExposurePublic.String(), Addresses: e.ingress}}}}})
	}
	for _, p := range e.projects {
		all = append(all, records.ProjectSources{Project: p, Lists: []records.SourceList{{Application: "door",
			Names: []records.SourceName{{Name: "@", Exposure: apigen.ExposurePublic.String(), CNAME: ingressHost}}}}})
	}
	if len(e.names) > 0 {
		all = append(all, records.ProjectSources{Project: "qits", Lists: []records.SourceList{{Application: "deployer", Names: e.names}}})
	}
	m, _ := records.FromSources("wohlben.eu", "dev", all)
	return m
}

func (e *estate) input(z *fakeZone) Input {
	given := e.given
	if given == nil {
		given = map[string]bool{}
		for _, r := range z.rrsets {
			given[r.Name] = true
		}
	}
	return Input{
		Authoritative: e.authoritative,
		Model:         e.model(),
		Given:         given,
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
		Input: func(context.Context) (Input, error) { return h.estate.input(h.zone), nil },
		Zone: func(context.Context) (Records, error) {
			h.asked++
			return h.zone, nil
		},
		Write:      true,
		RetryPause: time.Millisecond,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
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

// ---- the private hosts (qits-2273) ----

func TestCreatesTheMissingRecordsForEveryPrivateHost(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-projects", "projects").withdraw("qits-mcp", "mcp")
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
	if r, _ := h.zone.at("mcp.qits", "A"); r.Exposure() != apigen.ExposurePrivate {
		t.Fatalf("mcp.qits is labelled %q", r.Exposure())
	}
	h.zone.writes = nil
	h.pass(t)
	equal(t, nil, h.zone.writes, "a converged zone is left alone")
}

func TestDeletesTheStaleLabelledOnes(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-projects", "projects")
	h.zone.put("projects.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.zone.put("retired.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{"delete retired.qits A"}, h.zone.writes)
}

func TestLeavesUnlabelledRRSetsAlone(t *testing.T) {
	h := newHarness()
	h.zone.put("status.qits", "A", 300, apigen.Exposure{}, "203.0.113.7")
	h.zone.put("_acme-challenge.qits", "TXT", 300, apigen.Exposure{}, `"digest"`)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if len(h.zone.rrsets) != 2 {
		t.Fatal("both are still there")
	}
}

func TestANameThatHoldsAnUnlabelledAOrCNAMEIsSkipped(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-projects", "projects").
		withdraw("qits-mcp", "mcp").
		withdraw("qits-ci", "ci")
	h.zone.put("projects.qits", "A", 300, apigen.Exposure{}, "203.0.113.7")
	h.zone.put("mcp.qits", "CNAME", 300, apigen.Exposure{}, "elsewhere.example.")
	h.zone.put("ci.qits", "TXT", 300, apigen.Exposure{}, `"not an address"`)
	h.pass(t)
	equal(t, []string{"create ci.qits A " + vip}, h.zone.writes, "a TXT is no collision")
	if r, _ := h.zone.at("projects.qits", "A"); r.Values[0] != "203.0.113.7" {
		t.Fatal(r)
	}
}

// Guard 1: before the projection has read to the head of the log, nothing is
// written or deleted and existing private records (idp.qits, registry.qits)
// stay untouched.
func TestNothingIsWrittenBeforeTheProjectionIsAuthoritative(t *testing.T) {
	h := newHarness()
	h.estate.authoritative = false
	h.estate.ingress = []string{nodeIP}
	h.estate.serveAddresses("idp", nodeIP).serveAddresses("registry", nodeIP).withdraw("qits-projects", "projects")
	h.zone.put("idp.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.zone.put("registry.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.zone.put("retired.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if h.asked != 0 {
		t.Fatal("the zone is not even read")
	}
}

// Guard 1 (defense in depth): even if apply is called in seed mode with public
// wants at idp.qits / registry.qits, any existing private record (by label or
// private/RFC6598 IP) is left alone.
func TestTheSeedPassNeverChangesAPrivateRecord(t *testing.T) {
	for what, addrs := range map[string][]string{"IPv4": {nodeIP}, "IPv4 and IPv6": {nodeIP, nodeV6}, "IPv6": {nodeV6}} {
		for label, rr := range map[string]struct {
			exposure apigen.Exposure
			value    string
		}{
			"the label":              {apigen.ExposurePrivate, vip},
			"the label alone":        {apigen.ExposurePrivate, "203.0.113.7"},
			"a public label's value": {apigen.ExposurePublic, vip},
			"a tunnel address":       {apigen.ExposurePublic, "100.96.0.1"},
		} {
			t.Run(what+"/"+label, func(t *testing.T) {
				h := newHarness()
				h.r.init()
				h.zone.put("idp.qits", "A", 300, rr.exposure, rr.value)
				h.zone.put("registry.qits", "A", 60, rr.exposure, rr.value)
				plan := Plan{
					Domain:    "wohlben.eu",
					Addresses: slices.Concat(addressWants("idp.qits", addrs, apigen.ExposurePublic), addressWants("registry.qits", addrs, apigen.ExposurePublic)),
				}
				rec := &recorder{Records: h.zone, write: true}
				if err := h.r.apply(context.Background(), rec, plan, nil, true); err != nil {
					t.Fatal(err)
				}
				if len(h.zone.writes) != 0 {
					t.Fatalf("a private name was written: %q", h.zone.writes)
				}
			})
		}
	}
}

// The edge's dormant-writer case: the process that does not hold the writer
// lock makes no Hetzner call (qits-3256 D6 replaces the qits-2784 gate).
func TestAProcessWithoutTheWriterLockMakesNoHetznerCall(t *testing.T) {
	h := newHarness()
	h.r.Lock = func(context.Context) (func(), bool, error) { return nil, false, nil }
	h.estate.ingress = []string{nodeIP}
	h.zone.put("retired.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes)
	if h.asked != 0 {
		t.Fatal("the zone was read")
	}
}

func TestAZoneThatCannotBeReachedWritesNothing(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-projects", "projects")
	h.r.Zone = func(context.Context) (Records, error) { return nil, errors.New("the Hetzner token file is empty") }
	if err := h.r.Pass(context.Background()); err == nil {
		t.Fatal("the pass succeeded")
	}
	equal(t, nil, h.zone.writes)
}

func TestAChangedValueIsSetAndAWrongTTLChanged(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-projects", "projects").withdraw("qits-mcp", "mcp")
	h.zone.put("projects.qits", "A", 60, apigen.ExposurePrivate, "10.231.0.9")
	h.zone.put("mcp.qits", "A", 300, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{"ttl mcp.qits A", "set projects.qits A " + vip}, h.zone.writes)
	if r, _ := h.zone.at("mcp.qits", "A"); r.TTL != 60 {
		t.Fatal(r)
	}
}

func TestAFailedListAbortsThePassWithNoWrites(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("ci").withdraw("qits-projects", "projects")
	h.zone.onOwned = func() error { return errors.New("HTTP 503") }
	h.zone.put("retired.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.r.Safely(context.Background())
	equal(t, nil, h.zone.writes)
}

func TestAFailedLookupAbortsThePassBeforeAnyWrite(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("ci").withdraw("qits-projects", "projects")
	h.zone.onGet = func(string, string) error { return errors.New("HTTP 503") }
	h.zone.put("stale.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.r.Safely(context.Background())
	equal(t, nil, h.zone.writes)
}

func TestAFreshZoneGetsTheAddressesFirstThenTheCNAMEsDeepestFirst(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.projects = []string{"qits"}
	h.estate.serve("ci").withdraw("qits-projects", "projects")
	h.pass(t)
	equal(t, []string{
		"create projects.qits A " + vip,
		"create public.box.nodes A " + nodeIP,
		"create ci.qits CNAME " + ingressHost + ".",
		"create qits CNAME " + ingressHost + ".",
	}, h.zone.writes)
	if r, _ := h.zone.at("ci.qits", "CNAME"); r.Exposure() != apigen.ExposurePublic {
		t.Fatal(r)
	}
	h.zone.writes = nil
	h.pass(t)
	equal(t, nil, h.zone.writes, "a converged zone is left alone")
}

func TestDeletesComeAfterEveryCreate(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.projects = []string{"qits"}
	h.estate.serve("ci")
	h.zone.put("retired.qits", "CNAME", 60, apigen.ExposurePublic, ingressHost+".")
	h.zone.put("old.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{
		"create public.box.nodes A " + nodeIP,
		"create ci.qits CNAME " + ingressHost + ".",
		"create qits CNAME " + ingressHost + ".",
		"delete old.qits A",
		"delete retired.qits CNAME",
	}, h.zone.writes)
}

// Guard 2: retired node and apex records are deleted even though no name source
// ever gave them, and an unlabelled apex stays untouched.
func TestRetiredNodeAndApexAreDeletedWhenUnreferenced(t *testing.T) {
	h := newHarness()
	h.estate.given = map[string]bool{} // neither node nor @ is in dns_given_name
	h.zone.put("node", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("node", "AAAA", 60, apigen.ExposurePublic, nodeV6)
	h.zone.put("@", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("bootstrap.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{"delete @ A", "delete node A", "delete node AAAA"}, h.zone.writes)
	if _, ok := h.zone.at("bootstrap.qits", "A"); !ok {
		t.Fatal("bootstrap record not in given must be kept")
	}
}

// Guard 2: never delete a target name while an owned CNAME still points at it,
// however the zone spells the target. When the CNAME switches or is deleted,
// the target stays for that pass and is deleted in the next pass.
func TestANameStaysWhileAnOwnedCNAMEPointsAtIt(t *testing.T) {
	for _, spelled := range []string{target, "node.wohlben.eu", "NODE.wohlben.eu.", "node"} {
		h := newHarness()
		h.estate.withdraw("qits-ci", "ci")
		h.zone.put("node", "A", 60, apigen.ExposurePublic, nodeIP)
		h.zone.put("ci.qits", "A", 60, apigen.ExposurePrivate, vip)
		h.zone.put("public.qits", "CNAME", 60, apigen.ExposurePublic, spelled)
		h.zone.onDelete = func(name, _ string) error {
			if name == "public.qits" {
				return errors.New("HTTP 503")
			}
			return nil
		}
		h.pass(t)
		h.pass(t)
		if _, ok := h.zone.at("node", "A"); !ok {
			t.Fatalf("%s: node is gone, public.qits still points at it: %q", spelled, h.zone.writes)
		}
		h.zone.onDelete = nil
		h.pass(t)
		if _, ok := h.zone.at("node", "A"); !ok {
			t.Fatalf("%s: node went in the pass that deleted the CNAME: %q", spelled, h.zone.writes)
		}
		h.pass(t)
		if _, ok := h.zone.at("node", "A"); ok {
			t.Fatalf("%s: node stays for good: %q", spelled, h.zone.writes)
		}
	}
}

// Guard 3: a type switch (CNAME -> A) that fails its create is retried at once.
func TestACreateThatFailsInATypeSwitchIsTriedAgainAtOnce(t *testing.T) {
	h := newHarness()
	h.estate.serveAddresses("public", nodeIP, nodeV6)
	h.zone.put("public.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.zone.refusing("public.qits", "A", createAttempts-1)
	h.pass(t)
	equal(t, []string{
		"delete public.qits CNAME",
		"refused public.qits A",
		"refused public.qits A",
		"refused public.qits A",
		"create public.qits A " + nodeIP,
		"create public.qits AAAA " + nodeV6,
	}, h.zone.writes)
}

// Guard 3: if every retry in a type switch's gap fails, it logs an ERROR and
// the next pass creates it.
func TestACreateThatKeepsFailingInATypeSwitchIsAnERRORAndRetriedByTheNextPass(t *testing.T) {
	h := newHarness()
	var logs strings.Builder
	h.r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.estate.serveAddresses("public", nodeIP)
	h.zone.put("public.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.zone.refusing("public.qits", "A", createAttempts)
	h.pass(t)
	refused := 0
	for _, w := range h.zone.writes {
		if w == "refused public.qits A" {
			refused++
		}
	}
	if refused != createAttempts || strings.Count(logs.String(), "level=ERROR") != 1 || !strings.Contains(logs.String(), "name=public.qits type=A") {
		t.Fatalf("%d tries\n%s", refused, logs.String())
	}
	h.pass(t)
	if _, ok := h.zone.at("public.qits", "A"); !ok {
		t.Fatal(h.zone.writes)
	}
}

// Guard 3: a failed delete for A leaves the CNAME intact for both A and AAAA.
func TestAFailedDeleteLeavesTheCNAMEForBothAddresses(t *testing.T) {
	h := newHarness()
	h.estate.serveAddresses("public", nodeIP, nodeV6)
	h.zone.put("public.qits", "CNAME", 60, apigen.ExposurePublic, target)
	refused := false
	h.zone.onDelete = func(name, _ string) error {
		if name == "public.qits" && !refused {
			refused = true
			return errors.New("HTTP 503")
		}
		return nil
	}
	h.pass(t)
	if _, ok := h.zone.at("public.qits", "CNAME"); !ok {
		t.Fatal(h.zone.writes)
	}
}

// Guard 3: an ending pass stops retrying and opens no new gap.
func TestAnEndingPassStopsTryingAndOpensNoNewGap(t *testing.T) {
	h := newHarness()
	h.r.RetryPause = time.Hour
	h.estate.serveAddresses("ci", nodeIP).serveAddresses("public", nodeIP)
	h.zone.put("ci.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.zone.put("public.qits", "CNAME", 60, apigen.ExposurePublic, target)
	ctx, cancel := context.WithCancel(context.Background())
	h.zone.onCreate = func(string, string) error { cancel(); return errors.New("HTTP 503") }
	if err := h.r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	equal(t, []string{"delete ci.qits CNAME", "refused ci.qits A"}, h.zone.writes, "public.qits keeps its CNAME")
}

func TestAnApplicationTurningPublicSwitchesItsRecordInOnePass(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("stt")
	h.zone.put("public.box.nodes", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("stt.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{"delete stt.qits A", "create stt.qits CNAME " + ingressHost + "."}, h.zone.writes)
}

func TestAnApplicationTurningPrivateSwitchesItsRecordInOnePass(t *testing.T) {
	h := newHarness()
	h.estate.withdraw("qits-stt", "stt")
	h.zone.put("stt.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.pass(t)
	equal(t, []string{"delete stt.qits CNAME", "create stt.qits A " + vip}, h.zone.writes)
}

func TestAnUnlabelledCNAMEAtAPublicNameIsSkipped(t *testing.T) {
	h := newHarness()
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("status")
	h.zone.put("status.qits", "CNAME", 300, apigen.Exposure{}, "statuspage.example.")
	h.pass(t)
	for _, w := range h.zone.writes {
		if strings.Contains(w, "status.qits") {
			t.Fatal(w)
		}
	}
}

// A person's address at a public name keeps the whole name theirs, whichever
// family it is.
func TestAnUnlabelledAddressAtAPublicNameKeepsTheOtherFamilyOutToo(t *testing.T) {
	for _, hand := range [][2]string{{"A", "203.0.113.7"}, {"AAAA", "2001:db8::7"}} {
		h := newHarness()
		h.estate.serveAddresses("status", nodeIP, nodeV6)
		h.zone.put("status.qits", hand[0], 300, apigen.Exposure{}, hand[1])
		h.pass(t)
		for _, w := range h.zone.writes {
			if strings.Contains(w, "status.qits") {
				t.Fatal(hand, w)
			}
		}
	}
}

// A private name whose service VIP is not known yet is neither written nor
// deleted; the rest runs.
func TestAPrivateNameWithoutAKnownVIPStays(t *testing.T) {
	h := newHarness()
	h.estate.vip = ""
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("ci").withdraw("qits-projects", "projects")
	h.zone.put("projects.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{
		"create public.box.nodes A " + nodeIP,
		"create ci.qits CNAME " + ingressHost + ".",
	}, h.zone.writes)
	if _, ok := h.zone.at("projects.qits", "A"); !ok {
		t.Fatal("deleted")
	}
}

func TestOwnedShadowsAreSwitchedOrDeleted(t *testing.T) {
	h := newHarness()
	h.zone.put("*", "A", 300, apigen.Exposure{}, nodeIP)
	h.zone.put("public.box.nodes", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("projects.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.zone.put("qits", "A", 60, apigen.ExposurePrivate, nodeIP)
	h.zone.put("*.qits", "A", 60, apigen.ExposurePrivate, nodeIP)
	h.zone.put("acme", "A", 60, apigen.ExposurePrivate, nodeIP)
	h.zone.put("*.acme", "A", 60, apigen.ExposurePrivate, nodeIP)
	h.estate.ingress = []string{nodeIP}
	h.estate.projects = []string{"qits", "acme"}
	h.estate.serve("ci").withdraw("qits-projects", "projects")
	h.pass(t)
	// The door switches A -> CNAME back to back; the wildcard shadows go last.
	w := h.zone.writes
	i := slices.Index(w, "delete qits A")
	if i < 0 || w[i+1] != "create qits CNAME "+ingressHost+"." {
		t.Fatal(w)
	}
	i = slices.Index(w, "delete acme A")
	if i < 0 || w[i+1] != "create acme CNAME "+ingressHost+"." {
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

func TestAHandMadeApexIsLeftAlone(t *testing.T) {
	h := newHarness()
	h.zone.put("@", "A", 300, apigen.Exposure{}, "203.0.113.7")
	h.pass(t)
	if len(h.zone.writes) != 0 {
		t.Fatal(h.zone.writes)
	}
	if r, _ := h.zone.at("@", "A"); r.Owned() || r.Values[0] != "203.0.113.7" {
		t.Fatal(r)
	}
}

// ---- qits-3256: shadow mode, the service target and public names ----

func TestShadowModeWritesNothingAndReportsTheDiff(t *testing.T) {
	h := newHarness()
	h.r.Write = false
	h.r.Lock = func(context.Context) (func(), bool, error) { t.Fatal("shadow takes no lock"); return nil, false, nil }
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("stt")
	h.zone.put("public.box.nodes", "A", 300, apigen.ExposurePublic, nodeIP)
	h.zone.put("stt.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.zone.put("retired.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, nil, h.zone.writes, "shadow never writes")
	rep := h.r.Last()
	if rep.Mode != "shadow" || len(rep.Create) != 1 || rep.Create[0].Name != "stt.qits" || rep.Create[0].Type != "CNAME" {
		t.Fatalf("%+v", rep)
	}
	if len(rep.Set) != 1 || rep.Set[0].Name != "public.box.nodes" {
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
	h.estate.withdraw("qits-mirror", "mirror").withdraw("qits-ci", "ci")
	h.estate.vip = ""
	h.estate.vips = map[string]string{"dev-qits-mirror": "10.231.0.7"}
	h.zone.put("ci.qits", "A", 60, apigen.ExposurePrivate, vip)
	h.pass(t)
	equal(t, []string{"create mirror.qits A 10.231.0.7"}, h.zone.writes, "ci's VIP is unknown: its record is neither moved nor deleted")
}

// A type switch in shadow: every log line says nothing was written.
func TestShadowNeverLogsAsIfItHadWritten(t *testing.T) {
	h := newHarness()
	var logs strings.Builder
	h.r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.r.Write = false
	h.estate.ingress = []string{nodeIP}
	h.estate.serve("public")
	h.zone.put("public.box.nodes", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("public.qits", "A", 60, apigen.ExposurePrivate, vip)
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

// Two writers: the other writer puts back what qits-dns changed. The second
// pass repeats the change, and says another process writes the zone.
func TestAChangePutBackBetweenTwoWritePassesIsAWARN(t *testing.T) {
	h := newHarness()
	var logs strings.Builder
	h.r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.estate.withdraw("qits-ci", "ci")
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

// The cold bootstrap: it wrote records with this service's label before any
// source gave their names, and the first valid list lacks most of them. They
// stay until a source gives them, which then owns them.
func TestOnlyANameThatASourceGaveIsRemoved(t *testing.T) {
	h := newHarness()
	h.zone.put("registry.qits", "CNAME", 60, apigen.ExposurePublic, target)
	h.zone.put("idp.qits", "A", 60, apigen.ExposurePrivate, "10.231.0.2")
	h.zone.put("events.qits", "A", 60, apigen.ExposurePrivate, "10.231.0.3")
	h.zone.put("_acme-challenge.qits", "TXT", 300, apigen.Exposure{}, `"digest"`)
	h.zone.put("node", "A", 60, apigen.ExposurePublic, nodeIP)
	h.zone.put("@", "A", 60, apigen.ExposurePublic, nodeIP)

	h.estate.withdraw("qits-events", "events")
	h.estate.given = map[string]bool{"events.qits": true}
	h.pass(t)
	// registry.qits still points at node.wohlben.eu., so node stays (Guard 2),
	// while @ has no CNAME pointing at it and is deleted.
	equal(t, []string{"set events.qits A " + vip, "delete @ A"}, h.zone.writes)
	var kept []string
	for _, k := range h.r.Last().Kept {
		kept = append(kept, k.Name+" "+k.Type)
	}
	equal(t, []string{"idp.qits A", "registry.qits CNAME"}, kept)

	// The registry is deployed: the source has it now, with another target.
	h.zone.writes = nil
	h.estate.withdraw("qits-artifacts", "registry")
	h.estate.given["registry.qits"] = true
	h.pass(t)
	// registry.qits switches CNAME -> A; node stays for this pass (Guard 2).
	equal(t, []string{"delete registry.qits CNAME", "create registry.qits A " + vip}, h.zone.writes)

	// Next pass: no CNAME points at node any more, so node is deleted; and
	// when the source drops events and registry, they are deleted too.
	h.zone.writes = nil
	h.estate.names = nil
	h.pass(t)
	equal(t, []string{"delete events.qits A", "delete node A", "delete registry.qits A"}, h.zone.writes)
	if _, ok := h.zone.at("idp.qits", "A"); !ok {
		t.Fatal("a name that no source ever gave was deleted")
	}
	if _, ok := h.zone.at("_acme-challenge.qits", "TXT"); !ok {
		t.Fatal("the challenge was deleted")
	}
}

func TestThePlanOfTheTargetsASourceStates(t *testing.T) {
	name := func(n string, exposure apigen.Exposure) records.SourceName {
		return records.SourceName{Name: n, Exposure: exposure.String()}
	}
	both, out, gone, loop, public := name("both", apigen.ExposurePrivate), name("out", apigen.ExposurePublic), name("gone", apigen.ExposurePublic), name("loop", apigen.ExposurePrivate), name("public", apigen.ExposurePublic)
	both.Addresses, out.CNAME, gone.CNAME, loop.CNAME, public.CNAME = []string{"10.0.0.1", "fd00::1"}, "www.example.org", "gone.example.org", "loop.acme.wohlben.eu", "both.acme.wohlben.eu"
	model, _ := records.FromSources("wohlben.eu", "dev", []records.ProjectSources{{Project: "acme", Lists: []records.SourceList{{Names: []records.SourceName{both, out, gone, loop, public}}}}})
	p := MakePlan(model, Inputs{VIP: func(string) (string, bool) { return "", false },
		Host: func(n string) ([]netip.Addr, bool) {
			if n == "www.example.org" {
				return []netip.Addr{netip.MustParseAddr("192.0.2.9")}, true
			}
			return nil, false
		}})
	var got []string
	for _, w := range p.Wants() {
		got = append(got, w.Name+" "+w.Type+" "+strings.Join(w.Values, ",")+" "+w.Exposure.String())
	}
	want := []string{"both.acme A 10.0.0.1 private", "both.acme AAAA fd00::1 private",
		"out.acme CNAME www.example.org. public", "public.acme CNAME both.acme.wohlben.eu. public"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	if !p.Reserved["gone.acme"] || !p.Reserved["loop.acme"] || len(p.Reserved) != 2 {
		t.Fatalf("a CNAME without an address is neither written nor deleted: %v", p.Reserved)
	}
}
