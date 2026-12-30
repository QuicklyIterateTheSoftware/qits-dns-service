package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
)

type fakeNodes struct {
	services []nodescontrol.Service
	shares   []nodescontrol.Share
	err      error
}

func (f *fakeNodes) ListServices(context.Context) ([]nodescontrol.Service, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.services, nil
}

func (f *fakeNodes) ListShares(context.Context) ([]nodescontrol.Share, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.shares, nil
}

func strPtr(s string) *string { return &s }

// TestCrossSwarmResolutionAndMove verifies that:
//  1. A service in another swarm (not in local Docker DNS) resolves in overlay
//     view, tunnel view (with ServiceTTL = 10s), GET /dns/api/records, and zone.
//  2. Moving a service from local Swarm A (where Docker DNS lags/misses) to
//     Swarm B updates all views, GET /dns/api/records, and triggers zone
//     reconciliation to the new VIP.
//  3. A transient nodes-control outage retains the last known VIPs and falls
//     back to Docker DNS without failing Reload.
func TestCrossSwarmResolutionAndMove(t *testing.T) {
	p := start(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nc := &fakeNodes{
		shares: []nodescontrol.Share{
			{Network: "qits-private", Subnet: strPtr("10.231.0.0/20"), State: strPtr("working")},
			{Network: "workstation-net", Subnet: strPtr("10.232.0.0/20"), State: strPtr("working")},
		},
		services: []nodescontrol.Service{
			{
				ID: "remote-1", Swarm: "workstation", Name: strPtr("dev-remote"),
				Wanted: "running", State: "running", RequestedAt: now,
				Live: &nodescontrol.Live{
					Networks: []nodescontrol.LiveNetwork{
						{Name: "ingress", Address: "10.0.0.2"},
						{Name: "workstation-net", Address: "10.232.0.15"},
					},
					UpdatedAt: now,
				},
			},
			{
				ID: "mover-1", Swarm: "platform", Name: strPtr("dev-mover"),
				Wanted: "running", State: "running", RequestedAt: now,
				Live: &nodescontrol.Live{
					Networks:  []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.231.0.20"}},
					UpdatedAt: now,
				},
			},
		},
	}
	p.env.Engine.VIPs.Nodes = &resolve.Nodes{Source: nc, Log: testkit.Logger()}
	// Local Docker DNS knows dev-mover (local swarm) and dev-local (Docker-only),
	// but has no entry for dev-remote (different swarm).
	p.env.VIPs["dev-mover"] = "10.231.0.20"
	p.env.VIPs["dev-local"] = "10.231.0.30"

	p.answers["deployer"] = list(
		service("remote", "remote"),
		service("mover", "mover"),
		service("local", "local"),
	)
	p.lists("deployer")
	p.converge()

	// Overlay and tunnel views answer with ServiceTTL (10s) for cross-swarm service.
	for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
		ans := p.env.Engine.Current().Ask(view, "remote.qits.wohlben.eu", dns.TypeA)
		if ans.String() != "A 10.232.0.15" || ans.TTL != responder.ServiceTTL {
			t.Fatalf("%s remote: got %q ttl=%d, want A 10.232.0.15 ttl=%d", view, ans.String(), ans.TTL, responder.ServiceTTL)
		}
		if got := p.ask(view, "mover.qits"); got != "A 10.231.0.20" {
			t.Fatalf("%s mover: got %q", view, got)
		}
		if got := p.ask(view, "local.qits"); got != "A 10.231.0.30" {
			t.Fatalf("%s local: got %q", view, got)
		}
	}
	p.want("initial cross-swarm zone",
		"local.qits A 10.231.0.30 private\nmover.qits A 10.231.0.20 private\nremote.qits A 10.232.0.15 private")

	// GET /dns/api/records reports the cross-swarm VIP.
	checkRecordsAPI := func(wantMover, wantRemote string) {
		t.Helper()
		res, body := p.env.Request(t, http.MethodGet, "/dns/api/records", p.env.Idp.Mint(t, "qits:admin"), "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /dns/api/records: %d %s", res.StatusCode, body)
		}
		var out []apigen.Record
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		byFQDN := map[string]apigen.Answers{}
		for _, r := range out {
			byFQDN[r.Fqdn] = r.Answers
		}
		for fqdn, wantIP := range map[string]string{
			"mover.qits.wohlben.eu":  wantMover,
			"remote.qits.wohlben.eu": wantRemote,
		} {
			got := byFQDN[fqdn]
			wantAns := "A " + wantIP
			if got.Overlay != wantAns || got.Tunnel != wantAns || got.Zone == nil || *got.Zone != wantAns {
				t.Fatalf("API record %s: overlay=%q tunnel=%q zone=%v, want %q", fqdn, got.Overlay, got.Tunnel, got.Zone, wantAns)
			}
		}
	}
	checkRecordsAPI("10.231.0.20", "10.232.0.15")

	// Move dev-mover from platform swarm to workstation swarm (10.232.0.44).
	// Even while local Docker DNS still returns stale 10.231.0.20 (or misses),
	// nodes-control wins immediately and triggers zone reconciliation.
	nc.services[1] = nodescontrol.Service{
		ID: "mover-2", Swarm: "workstation", Name: strPtr("dev-mover"),
		Wanted: "running", State: "running", RequestedAt: now.Add(time.Minute),
		Live: &nodescontrol.Live{
			Networks:  []nodescontrol.LiveNetwork{{Name: "workstation-net", Address: "10.232.0.44"}},
			UpdatedAt: now.Add(time.Minute),
		},
	}
	delete(p.env.VIPs, "dev-mover") // simulate local Docker DNS NXDOMAIN after move
	p.converge()

	for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
		if got := p.ask(view, "mover.qits"); got != "A 10.232.0.44" {
			t.Fatalf("%s mover after move: got %q, want A 10.232.0.44", view, got)
		}
	}
	p.want("zone after move",
		"local.qits A 10.231.0.30 private\nmover.qits A 10.232.0.44 private\nremote.qits A 10.232.0.15 private")
	checkRecordsAPI("10.232.0.44", "10.232.0.15")

	// nodes-control becomes unreachable: Reload still succeeds, last known VIPs
	// stay intact, and local Docker DNS continues serving dev-local.
	nc.err = errors.New("nodes-control unreachable")
	p.converge()
	for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
		if got := p.ask(view, "mover.qits"); got != "A 10.232.0.44" {
			t.Fatalf("%s mover during outage: got %q", view, got)
		}
		if got := p.ask(view, "remote.qits"); got != "A 10.232.0.15" {
			t.Fatalf("%s remote during outage: got %q", view, got)
		}
		if got := p.ask(view, "local.qits"); got != "A 10.231.0.30" {
			t.Fatalf("%s local during outage: got %q", view, got)
		}
	}
}

// TestAWaitingCopyGetsItsNameWithTheLabelGone: while qits-deployments moves a
// service (qits-5938), the new copy runs beside the old one with the label
// name-waits. The old one answers in the zone, in both views and in
// GET /dns/api/records, and the new one as soon as the label is gone. Put
// back, the label gives the name back to the old copy.
func TestAWaitingCopyGetsItsNameWithTheLabelGone(t *testing.T) {
	const oldIP, newIP = "10.231.0.20", "10.232.0.44"
	p := start(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	copyOf := func(id, ip string, at time.Time) nodescontrol.Service {
		return nodescontrol.Service{
			ID: id, Swarm: id, Name: strPtr("dev-mover"), Wanted: "running", State: "running", RequestedAt: at,
			Live: &nodescontrol.Live{
				Labels:    map[string]string{"qits.platform.deployments.application": "dev:mover"},
				Networks:  []nodescontrol.LiveNetwork{{Name: "net-" + id, Address: ip}},
				UpdatedAt: at,
			},
		}
	}
	nc := &fakeNodes{services: []nodescontrol.Service{copyOf("old", oldIP, now), copyOf("new", newIP, now.Add(time.Minute))}}
	p.env.Engine.VIPs.Nodes = &resolve.Nodes{Source: nc, Log: testkit.Logger()}
	p.answers["deployer"] = list(service("mover", "mover"))
	p.lists("deployer")

	check := func(when, ip string) {
		t.Helper()
		p.converge()
		want := "A " + ip
		for _, view := range []responder.View{responder.Overlay, responder.Tunnel} {
			if got := p.ask(view, "mover.qits"); got != want {
				t.Fatalf("%s: %s = %q, want %q", when, view, got, want)
			}
		}
		p.want(when, "mover.qits "+want+" private")
		res, body := p.env.Request(t, http.MethodGet, "/dns/api/records", p.env.Idp.Mint(t, "qits:admin"), "")
		var out []apigen.Record
		if err := json.Unmarshal([]byte(body), &out); res.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("%s: GET /dns/api/records: %d %v %s", when, res.StatusCode, err, body)
		}
		for _, r := range out {
			if r.Fqdn != "mover.qits.wohlben.eu" {
				continue
			}
			if a := r.Answers; a.Overlay != want || a.Tunnel != want || a.Zone == nil || *a.Zone != want {
				t.Fatalf("%s: records say %+v, want %q", when, a, want)
			}
			return
		}
		t.Fatalf("%s: no record of mover: %s", when, body)
	}

	labels := nc.services[1].Live.Labels
	labels[nodescontrol.NameWaitsLabel] = "true"
	check("the new copy waits", oldIP)
	delete(labels, nodescontrol.NameWaitsLabel)
	check("the label is gone", newIP)
	labels[nodescontrol.NameWaitsLabel] = "true"
	check("the label is back", oldIP)
	nc.services = nc.services[1:]
	check("only the waiting copy is left", newIP)
}
