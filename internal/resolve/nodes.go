package resolve

import (
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-dns-service/internal/nodescontrol"
)

// NodesSource fetches managed services and shared networks from nodes-control.
type NodesSource interface {
	ListServices(ctx context.Context) ([]nodescontrol.Service, error)
	ListShares(ctx context.Context) ([]nodescontrol.Share, error)
}

// Nodes caches the active IPv4 VIP per service name from nodes-control across
// all swarms. On a transient nodes-control outage it retains the last known
// VIPs and logs once on transition to unreachable and once on recovery.
type Nodes struct {
	Source NodesSource
	Log    *slog.Logger

	mu          sync.RWMutex
	vips        map[string]netip.Addr
	shares      []nodescontrol.Share
	unreachable bool
}

// Get returns the active IPv4 VIP known from nodes-control for alias.
func (n *Nodes) Get(alias string) (netip.Addr, bool) {
	if n == nil {
		return netip.Addr{}, false
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	ip, ok := n.vips[alias]
	return ip, ok
}

// Refresh fetches the latest services and shares from nodes-control and updates
// the cached VIP map. If ListServices fails, the previous VIP map is kept.
func (n *Nodes) Refresh(ctx context.Context) {
	if n == nil || n.Source == nil {
		return
	}
	services, err := n.Source.ListServices(ctx)
	if err != nil {
		n.mu.Lock()
		wasUnreachable := n.unreachable
		n.unreachable = true
		n.mu.Unlock()
		if !wasUnreachable && n.Log != nil {
			n.Log.Warn("nodes-control could not be reached; keeping last known service addresses", "error", err)
		}
		return
	}

	shares, sharesErr := n.Source.ListShares(ctx)
	n.mu.Lock()
	if sharesErr == nil {
		n.shares = shares
	} else {
		shares = n.shares
	}
	vips := SelectVIPs(services, shares)
	wasUnreachable := n.unreachable
	n.unreachable = false
	n.vips = vips
	n.mu.Unlock()

	if wasUnreachable && n.Log != nil {
		n.Log.Info("nodes-control reached again", "services", len(vips))
	}
}

type vipCandidate struct {
	svc nodescontrol.Service
	ip  netip.Addr
}

// SelectVIPs picks the active IPv4 VIP per service name from nodes-control's
// service and share lists. Each eligible service is indexed by both its full
// name and its "qits_"-stripped name. A copy that waits for its name gets it
// only when no other copy has an address: it is untested, but better than no
// answer.
func SelectVIPs(services []nodescontrol.Service, shares []nodescontrol.Share) map[string]netip.Addr {
	sharedNetworks := make(map[string]bool, len(shares))
	var sharedSubnets []netip.Prefix
	for _, s := range shares {
		if name := strings.TrimSpace(s.Network); name != "" {
			sharedNetworks[name] = true
		}
		if s.Subnet != nil {
			if p, err := netip.ParsePrefix(strings.TrimSpace(*s.Subnet)); err == nil {
				sharedSubnets = append(sharedSubnets, p)
			}
		}
	}

	chosen := make(map[string]vipCandidate, len(services))
	put := func(key string, cand vipCandidate) {
		if prev, ok := chosen[key]; !ok || betterCandidate(cand, prev) {
			chosen[key] = cand
		}
	}

	for _, svc := range services {
		if svc.Wanted != "running" || svc.State == "ending" {
			continue
		}
		if svc.Name == nil {
			continue
		}
		name := strings.TrimSpace(*svc.Name)
		if name == "" || svc.Live == nil || len(svc.Live.Networks) == 0 {
			continue
		}
		ip, ok := pickIPv4(svc.Live.Networks, sharedNetworks, sharedSubnets)
		if !ok {
			continue
		}
		cand := vipCandidate{svc: svc, ip: ip}
		put(name, cand)
		if trimmed := strings.TrimPrefix(name, "qits_"); trimmed != name && trimmed != "" {
			put(trimmed, cand)
		}
	}

	out := make(map[string]netip.Addr, len(chosen))
	for k, c := range chosen {
		out[k] = c.ip
	}
	return out
}

func betterCandidate(a, b vipCandidate) bool {
	// First of all: the old copy keeps the name whatever its state is.
	if aWaits, bWaits := a.svc.NameWaits(), b.svc.NameWaits(); aWaits != bWaits {
		return bWaits
	}
	aRun, bRun := a.svc.State == "running", b.svc.State == "running"
	if aRun != bRun {
		return aRun
	}
	if !a.svc.RequestedAt.Equal(b.svc.RequestedAt) {
		return a.svc.RequestedAt.After(b.svc.RequestedAt)
	}
	if a.svc.Live != nil && b.svc.Live != nil && !a.svc.Live.UpdatedAt.Equal(b.svc.Live.UpdatedAt) {
		return a.svc.Live.UpdatedAt.After(b.svc.Live.UpdatedAt)
	}
	return a.svc.ID > b.svc.ID
}

func pickIPv4(networks []nodescontrol.LiveNetwork, sharedNetworks map[string]bool, sharedSubnets []netip.Prefix) (netip.Addr, bool) {
	var firstValid netip.Addr
	var firstSharedName netip.Addr
	for _, net := range networks {
		if strings.EqualFold(strings.TrimSpace(net.Name), "ingress") {
			continue
		}
		ip, ok := parseRoutableIPv4(net.Address)
		if !ok {
			continue
		}
		for _, sub := range sharedSubnets {
			if sub.Contains(ip) {
				return ip, true
			}
		}
		if !firstSharedName.IsValid() && sharedNetworks[strings.TrimSpace(net.Name)] {
			firstSharedName = ip
		}
		if !firstValid.IsValid() {
			firstValid = ip
		}
	}
	if firstSharedName.IsValid() {
		return firstSharedName, true
	}
	if firstValid.IsValid() {
		return firstValid, true
	}
	return netip.Addr{}, false
}

func parseRoutableIPv4(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	var ip netip.Addr
	if p, err := netip.ParsePrefix(s); err == nil {
		ip = p.Addr()
	} else if a, err := netip.ParseAddr(s); err == nil {
		ip = a
	} else {
		return netip.Addr{}, false
	}
	ip = ip.Unmap()
	if !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return netip.Addr{}, false
	}
	return ip, true
}
