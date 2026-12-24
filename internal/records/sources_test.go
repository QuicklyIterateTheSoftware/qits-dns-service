package records

import (
	"errors"
	"net/netip"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

func svc(name, service string) SourceName {
	return SourceName{Name: name, Exposure: apigen.ExposurePrivate.String(), Service: service}
}

func from(p ...ProjectSources) (*Model, Findings) { return FromSources("wohlben.eu", "dev", p) }

func source(app string, names ...SourceName) SourceList {
	return SourceList{Application: app, Names: names}
}

func TestASourceNamesOnlyThingsUnderItsProject(t *testing.T) {
	m, f := from(ProjectSources{"acme", []SourceList{source("s",
		svc("@", "dev-landing"), svc("api.dev", "dev-api"), svc("qits", "dev-q"),
		svc("idp.qits.wohlben.eu", "dev-evil"), svc("wohlben.eu", "dev-evil"), svc("idp.qits.", "dev-evil"),
		svc("_acme-challenge", "dev-evil"), svc("*", "dev-evil"), svc("a-", "dev-evil"),
		SourceName{Name: "me", Exposure: apigen.ExposurePrivate.String(), Addresses: []string{"127.0.0.1"}},
		SourceName{Name: "any", Exposure: apigen.ExposurePrivate.String(), Addresses: []string{"10.0.0.1", "0.0.0.0"}})}},
		ProjectSources{"node", []SourceList{source("s", svc("@", "dev-evil"), svc("x", "dev-x"))}})
	var got []string
	for _, n := range m.Names {
		got = append(got, n.FQDN+"="+n.Alias)
	}
	want := []string{"wohlben.eu=", "acme.wohlben.eu=dev-landing", "api.dev.acme.wohlben.eu=dev-api", "node.wohlben.eu=", "qits.acme.wohlben.eu=dev-q", "x.node.wohlben.eu=dev-x"}
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatal(got)
		}
	}
	if len(f.Refused) != 9 || len(f.Clashes) != 0 {
		t.Fatalf("%+v", f)
	}
	if n, _ := m.Lookup("node.wohlben.eu"); n.Target != apigen.RecordTargetNode || n.Source != apigen.RecordSourcePlatform {
		t.Fatalf("%+v", n)
	}
	if n, _ := m.Lookup("api.dev.acme.wohlben.eu"); n.Application != "api" || n.Environment != "dev" {
		t.Fatalf("%+v", n)
	}
}

func TestTheSourceListedFirstWins(t *testing.T) {
	first, second := source("one", svc("a", "dev-one")), source("two", svc("a", "dev-two"), svc("b", "dev-two"))
	m, f := from(ProjectSources{"acme", []SourceList{first, second}})
	if n, _ := m.Lookup("a.acme.wohlben.eu"); n.Alias != "dev-one" {
		t.Fatalf("%+v", n)
	}
	if len(f.Clashes) != 1 || f.Clashes[0].Application != "two" || f.Clashes[0].Name != "a" {
		t.Fatalf("%+v", f)
	}
	m, _ = from(ProjectSources{"acme", []SourceList{second, first}})
	if n, _ := m.Lookup("a.acme.wohlben.eu"); n.Alias != "dev-two" {
		t.Fatalf("%+v", n)
	}
}

func TestACNAMEIsFollowedToAddresses(t *testing.T) {
	cname := func(name, to string) SourceName {
		return SourceName{Name: name, Exposure: apigen.ExposurePublic.String(), CNAME: to}
	}
	long := []SourceName{}
	for c := 'a'; c < 'l'; c++ {
		long = append(long, cname("long-"+string(c), "long-"+string(c+1)+".acme.wohlben.eu"))
	}
	m, _ := from(ProjectSources{"acme", []SourceList{source("s", append(long,
		cname("node", "node.wohlben.eu"), cname("apex", "wohlben.eu"), cname("service", "db.other.wohlben.eu"), cname("two", "service.acme.wohlben.eu"),
		cname("out", "www.example.org"), cname("gone", "gone.example.org"), cname("nobody", "nobody.wohlben.eu"),
		cname("self", "self.acme.wohlben.eu"), cname("ping", "pong.acme.wohlben.eu"), cname("pong", "ping.acme.wohlben.eu"))...)}},
		ProjectSources{"other", []SourceList{source("s", svc("db", "dev-db"), svc("down", "dev-down"))}})
	l := Lookups{Node: []netip.Addr{netip.MustParseAddr("46.224.171.33")},
		VIP: func(a string) (string, bool) { return "10.0.0.7", a == "dev-db" }}
	l.Host = func(n string) ([]netip.Addr, bool) {
		if n == "www.example.org" {
			return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, true
		}
		return nil, false
	}
	for name, want := range map[string]string{
		"node.acme": "46.224.171.33", "apex.acme": "46.224.171.33", "service.acme": "10.0.0.7 service", "two.acme": "10.0.0.7 service", "out.acme": "192.0.2.1",
	} {
		n, _ := m.Lookup(name + ".wohlben.eu")
		a, service, err := m.Resolve(n, l)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := a[0].String()
		if service {
			got += " service"
		}
		if got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
	for name, want := range map[string]error{"gone.acme": ErrUnknown, "nobody.acme": ErrUnknown, "down.other": ErrUnknown,
		"self.acme": ErrLoop, "ping.acme": ErrLoop, "pong.acme": ErrLoop, "long-a.acme": ErrLoop} {
		n, _ := m.Lookup(name + ".wohlben.eu")
		if a, _, err := m.Resolve(n, l); !errors.Is(err, want) || a != nil {
			t.Errorf("%s: %v %v", name, a, err)
		}
	}
	// The node's own name is the target node: no lookup.
	if n, _ := m.Lookup("node.acme.wohlben.eu"); n.Target != apigen.RecordTargetNode || n.CNAME != "" {
		t.Errorf("%+v", n)
	}
	aliases, hosts := m.Needs()
	if len(aliases) != 2 || len(hosts) != 4 { // dev-db, dev-down; gone, nobody, www, and long-l
		t.Errorf("%v %v", aliases, hosts)
	}
}
