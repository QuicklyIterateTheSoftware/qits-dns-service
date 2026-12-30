package resolve

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/nodescontrol"
)

func ptr[T any](v T) *T { return &v }

type fakeNodesSource struct {
	services    []nodescontrol.Service
	shares      []nodescontrol.Share
	servicesErr error
	sharesErr   error
}

func (f *fakeNodesSource) ListServices(context.Context) ([]nodescontrol.Service, error) {
	if f.servicesErr != nil {
		return nil, f.servicesErr
	}
	return f.services, nil
}

func (f *fakeNodesSource) ListShares(context.Context) ([]nodescontrol.Share, error) {
	if f.sharesErr != nil {
		return nil, f.sharesErr
	}
	return f.shares, nil
}

func TestSelectVIPsPrefersSharedNetworkAndSkipsIngress(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	shares := []nodescontrol.Share{
		{Network: "qits-private", Subnet: ptr("10.231.0.0/20"), State: ptr("working")},
	}
	services := []nodescontrol.Service{
		{
			ID: "svc-1", Swarm: "swarm-b", Name: ptr("qits_dev-api"),
			Wanted: "running", State: "running", RequestedAt: t0,
			Live: &nodescontrol.Live{
				Networks: []nodescontrol.LiveNetwork{
					{Name: "ingress", Address: "10.0.0.2"},
					{Name: "internal-only", Address: "10.240.0.5"},
					{Name: "qits-private", Address: "10.231.1.42"},
				},
				UpdatedAt: t0,
			},
		},
		{
			// Only an unshared non-ingress network and ingress -> picks unshared non-ingress.
			ID: "svc-2", Swarm: "swarm-b", Name: ptr("dev-other"),
			Wanted: "running", State: "running", RequestedAt: t0,
			Live: &nodescontrol.Live{
				Networks: []nodescontrol.LiveNetwork{
					{Name: "ingress", Address: "10.0.0.3"},
					{Name: "ipv6-only", Address: "fd00::1"},
					{Name: "app-net", Address: "10.232.0.9"},
				},
				UpdatedAt: t0,
			},
		},
		{
			// Ending or not wanted=running -> ignored.
			ID: "svc-3", Swarm: "swarm-a", Name: ptr("dev-ending"),
			Wanted: "running", State: "ending", RequestedAt: t0,
			Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.231.0.99"}}},
		},
		{
			ID: "svc-4", Swarm: "swarm-a", Name: ptr("dev-stopped"),
			Wanted: "removed", State: "running", RequestedAt: t0,
			Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.231.0.98"}}},
		},
	}

	got := SelectVIPs(services, shares)
	for _, key := range []string{"qits_dev-api", "dev-api"} {
		if ip := got[key]; ip != netip.MustParseAddr("10.231.1.42") {
			t.Fatalf("%s = %v, want 10.231.1.42", key, ip)
		}
	}
	if ip := got["dev-other"]; ip != netip.MustParseAddr("10.232.0.9") {
		t.Fatalf("dev-other = %v, want 10.232.0.9", ip)
	}
	if _, ok := got["dev-ending"]; ok {
		t.Fatal("ending service should be ignored")
	}
	if _, ok := got["dev-stopped"]; ok {
		t.Fatal("wanted!=running service should be ignored")
	}
}

func TestSelectVIPsTieBreaksDuringMigration(t *testing.T) {
	tOld := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	tNew := tOld.Add(time.Minute)

	// Case 1: state == "running" beats non-running (e.g. "starting" / "swarm-away") even if older.
	services := []nodescontrol.Service{
		{
			ID: "a", Name: ptr("dev-app"), Wanted: "running", State: "starting", RequestedAt: tNew,
			Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.232.0.2"}}, UpdatedAt: tNew},
		},
		{
			ID: "b", Name: ptr("dev-app"), Wanted: "running", State: "running", RequestedAt: tOld,
			Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.231.0.1"}}, UpdatedAt: tOld},
		},
	}
	if got := SelectVIPs(services, nil)["dev-app"]; got != netip.MustParseAddr("10.231.0.1") {
		t.Fatalf("running should win: got %v", got)
	}

	// Case 2: both state == "running" -> newest requestedAt wins.
	services[0].State = "running"
	if got := SelectVIPs(services, nil)["dev-app"]; got != netip.MustParseAddr("10.232.0.2") {
		t.Fatalf("newest requestedAt should win: got %v", got)
	}
}

// TestSelectVIPsLeavesAWaitingCopyAlone: the copy that waits for its name
// (qits-5938) loses to every other copy that has an address, and answers only
// when there is none. So no name is lost through the label.
func TestSelectVIPsLeavesAWaitingCopyAlone(t *testing.T) {
	tOld := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	const oldIP, newIP = "10.231.0.1", "10.232.0.2"
	waits := map[string]string{nodescontrol.NameWaitsLabel: "true"}
	other := map[string]string{"qits.platform.deployments.application": "dev:app"}
	service := func(id, ip, state string, at time.Time, labels map[string]string) nodescontrol.Service {
		return nodescontrol.Service{
			ID: id, Name: ptr("qits_dev-app"), Wanted: "running", State: state, RequestedAt: at,
			Live: &nodescontrol.Live{Labels: labels, UpdatedAt: at,
				Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: ip}}},
		}
	}
	older := func(state string, labels map[string]string) nodescontrol.Service {
		return service("old", oldIP, state, tOld, labels)
	}
	newer := func(labels map[string]string) nodescontrol.Service {
		return service("new", newIP, "running", tOld.Add(time.Minute), labels)
	}
	noAddress := older("running", nil)
	noAddress.Live = nil

	for _, c := range []struct {
		name     string
		services []nodescontrol.Service
		want     string
	}{
		{"the newer copy waits", []nodescontrol.Service{older("running", other), newer(waits)}, oldIP},
		{"the old copy does not run at the moment", []nodescontrol.Service{older("starting", other), newer(waits)}, oldIP},
		{"the node of the old copy is away", []nodescontrol.Service{older("swarm-away", other), newer(waits)}, oldIP},
		{"the label is gone", []nodescontrol.Service{older("running", other), newer(other)}, newIP},
		{"the label says false", []nodescontrol.Service{older("running", other), newer(map[string]string{nodescontrol.NameWaitsLabel: "false"})}, newIP},
		{"no labels at all", []nodescontrol.Service{older("running", nil), newer(nil)}, newIP},
		{"only the waiting copy", []nodescontrol.Service{newer(waits)}, newIP},
		{"the old copy is ending", []nodescontrol.Service{older("ending", other), newer(waits)}, newIP},
		{"the old copy has no address", []nodescontrol.Service{noAddress, newer(waits)}, newIP},
		{"both wait", []nodescontrol.Service{older("running", waits), newer(waits)}, newIP},
	} {
		t.Run(c.name, func(t *testing.T) {
			reversed := slices.Clone(c.services)
			slices.Reverse(reversed)
			for _, services := range [][]nodescontrol.Service{c.services, reversed} {
				got := SelectVIPs(services, nil)
				for _, key := range []string{"qits_dev-app", "dev-app"} {
					if got[key] != netip.MustParseAddr(c.want) {
						t.Errorf("%s = %v, want %s", key, got[key], c.want)
					}
				}
			}
		})
	}
}

func TestAddressesPreferNodesControlAndSurviveOutage(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	src := &fakeNodesSource{
		services: []nodescontrol.Service{
			{
				ID: "1", Name: ptr("dev-remote"), Wanted: "running", State: "running",
				Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.232.0.11"}}},
			},
			{
				ID: "2", Name: ptr("dev-moved"), Wanted: "running", State: "running",
				Live: &nodescontrol.Live{Networks: []nodescontrol.LiveNetwork{{Name: "qits-private", Address: "10.232.0.22"}}},
			},
		},
	}
	docker := map[string]string{
		"dev-moved":     "10.231.0.22", // stale local Docker VIP
		"dev-bootstrap": "10.231.0.50", // Docker-only service
	}
	a := &Addresses{
		Nodes: &Nodes{Source: src, Log: log},
		Log:   log,
		Lookup: func(_ context.Context, name string) ([]netip.Addr, error) {
			if v, ok := docker[name]; ok {
				return []netip.Addr{netip.MustParseAddr(v)}, nil
			}
			return nil, errors.New("no such host")
		},
	}

	// Initial refresh: nodes-control wins for dev-moved and resolves dev-remote;
	// Docker DNS handles dev-bootstrap.
	a.Refresh(t.Context(), []string{"dev-remote", "dev-moved", "dev-bootstrap"})
	if v, ok := a.First("dev-remote"); !ok || v != "10.232.0.11" {
		t.Fatalf("dev-remote = %q %v", v, ok)
	}
	if v, ok := a.First("dev-moved"); !ok || v != "10.232.0.22" {
		t.Fatalf("dev-moved should prefer nodes-control over local Docker DNS: %q %v", v, ok)
	}
	if v, ok := a.First("dev-bootstrap"); !ok || v != "10.231.0.50" {
		t.Fatalf("dev-bootstrap should fall back to Docker DNS: %q %v", v, ok)
	}

	// Transient outage: keep last known nodes-control VIPs, log WARN once across repeated refreshes.
	src.servicesErr = errors.New("connection refused")
	buf.Reset()
	a.Refresh(t.Context(), []string{"dev-remote", "dev-moved", "dev-bootstrap"})
	a.Refresh(t.Context(), []string{"dev-remote", "dev-moved", "dev-bootstrap"})
	if v, ok := a.First("dev-remote"); !ok || v != "10.232.0.11" {
		t.Fatalf("dev-remote dropped during outage: %q %v", v, ok)
	}
	if v, ok := a.First("dev-bootstrap"); !ok || v != "10.231.0.50" {
		t.Fatalf("dev-bootstrap dropped during outage: %q %v", v, ok)
	}
	if got := strings.Count(buf.String(), "nodes-control could not be reached"); got != 1 {
		t.Fatalf("expected 1 unreachable WARN log, got %d:\n%s", got, buf.String())
	}

	// Recovery with a new VIP for dev-remote: logs INFO once and updates immediately.
	src.servicesErr = nil
	src.services[0].Live.Networks[0].Address = "10.233.0.11"
	buf.Reset()
	a.Refresh(t.Context(), []string{"dev-remote", "dev-moved", "dev-bootstrap"})
	if v, ok := a.First("dev-remote"); !ok || v != "10.233.0.11" {
		t.Fatalf("dev-remote after recovery = %q %v", v, ok)
	}
	if got := strings.Count(buf.String(), "nodes-control reached again"); got != 1 {
		t.Fatalf("expected 1 recovery INFO log, got %d:\n%s", got, buf.String())
	}
}
