// Package resolve reads what the answers need from the container's own
// resolver: the service VIPs, through Docker's embedded DNS, and the
// upstreams the tunnel view forwards to.
package resolve

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

// VIPs caches each wire alias's swarm VIP. Docker's embedded DNS answers a
// VIP-mode service's alias with its VIP on the networks this container
// shares with it. A lookup that finds nothing keeps the VIP known before: a
// VIP changes only when the service is recreated, and a resolver hiccup is no
// reason to drop an answer.
type VIPs struct {
	// Lookup resolves a name to its IPv4 addresses; the container's resolver
	// when nil.
	Lookup func(ctx context.Context, name string) ([]netip.Addr, error)
	// Timeout bounds one lookup (default 2 s).
	Timeout time.Duration
	Log     *slog.Logger

	mu     sync.RWMutex
	known  map[string]netip.Addr
	missed map[string]bool
}

// Get is alias's VIP, false while none is known.
func (v *VIPs) Get(alias string) (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	a, ok := v.known[alias]
	if !ok {
		return "", false
	}
	return a.String(), true
}

// Refresh looks every alias up again and reports whether any VIP changed.
func (v *VIPs) Refresh(ctx context.Context, aliases []string) bool {
	lookup := v.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
		}
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	changed := false
	for _, alias := range aliases {
		if alias == "" {
			continue
		}
		c, cancel := context.WithTimeout(ctx, timeout)
		found, err := lookup(c, alias)
		cancel()
		var vip netip.Addr
		for _, a := range found {
			if a = a.Unmap(); a.Is4() {
				vip = a
				break
			}
		}
		v.mu.Lock()
		if v.known == nil {
			v.known, v.missed = map[string]netip.Addr{}, map[string]bool{}
		}
		before, had := v.known[alias]
		missedBefore := v.missed[alias]
		if vip.IsValid() {
			v.known[alias] = vip
			v.missed[alias] = false
		} else {
			v.missed[alias] = true
		}
		v.mu.Unlock()
		switch {
		case vip.IsValid() && (!had || before != vip):
			changed = true
			if v.Log != nil {
				v.Log.Info("service VIP looked up", "alias", alias, "vip", vip.String())
			}
		case !vip.IsValid() && !missedBefore && v.Log != nil:
			v.Log.Warn("a service alias resolves to no IPv4 address here; its names answer the VIP known before, or SERVFAIL", "alias", alias, "error", err)
		}
	}
	return changed
}

// Upstreams are the tunnel view's resolvers as host:port: stated when given,
// else the nameserver lines of resolvConf (in a container, Docker's embedded
// resolver, which forwards to the host's).
func Upstreams(stated []string, resolvConf string) []string {
	var out []string
	add := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		if a, err := netip.ParseAddr(entry); err == nil {
			out = append(out, net.JoinHostPort(a.String(), "53"))
			return
		}
		if _, _, err := net.SplitHostPort(entry); err == nil {
			out = append(out, entry)
			return
		}
		out = append(out, net.JoinHostPort(entry, "53"))
	}
	if len(stated) > 0 {
		for _, s := range stated {
			add(s)
		}
		return out
	}
	sc := bufio.NewScanner(strings.NewReader(resolvConf))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			add(fields[1])
		}
	}
	return out
}

// ResolvConf is /etc/resolv.conf, "" when it cannot be read.
func ResolvConf() string {
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return ""
	}
	return string(raw)
}
