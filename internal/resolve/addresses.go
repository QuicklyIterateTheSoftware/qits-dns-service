package resolve

import (
	"cmp"
	"context"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Addresses caches what names resolve to in the container's own resolver:
// Docker's embedded DNS, which knows the services on the networks this
// container shares and asks the host's resolver for every other name. It
// never asks qits-dns itself. A lookup that finds nothing keeps what was
// known: a VIP changes only when the service is recreated, and a resolver
// hiccup is no reason to drop an answer.
//
// The names come from the name sources, so one refresh is bounded whatever
// they are: Parallel lookups at a time, Budget for all of them, the names
// that resolved before first. A name the budget did not reach keeps its
// state.
type Addresses struct {
	// Network is ip4 (default) or ip.
	Network string
	// Lookup resolves a name; the container's resolver when nil.
	Lookup func(ctx context.Context, name string) ([]netip.Addr, error)
	// Timeout bounds one lookup (default 2 s), Budget one refresh (default
	// 5 s), Parallel the lookups at a time (default 16).
	Timeout, Budget time.Duration
	Parallel        int
	// MinAge is how long a lookup's outcome is good for: 0 looks every name
	// up on every refresh.
	MinAge time.Duration
	// Nodes, when set, supplies live cross-swarm IPv4 VIPs from nodes-control,
	// preferred over local Docker DNS when present.
	Nodes *Nodes
	Log   *slog.Logger

	mu    sync.RWMutex
	state map[string]lookedUp
}

type lookedUp struct {
	at        time.Time
	addresses []netip.Addr
	missed    bool
}

// Get are name's addresses, false while none are known.
func (c *Addresses) Get(name string) ([]netip.Addr, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	a := c.state[name].addresses
	return a, len(a) > 0
}

// First is name's first address: a service's VIP.
func (c *Addresses) First(name string) (string, bool) {
	a, ok := c.Get(name)
	if !ok {
		return "", false
	}
	return a[0].String(), true
}

// Refresh looks names up and forgets every other name.
func (c *Addresses) Refresh(ctx context.Context, names []string) {
	if c.Nodes != nil {
		c.Nodes.Refresh(ctx)
	}
	lookup := c.Lookup
	if lookup == nil {
		network := cmp.Or(c.Network, "ip4")
		lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, network, name)
		}
	}
	now := time.Now()
	c.mu.Lock()
	state := make(map[string]lookedUp, len(names))
	var due []string
	var changed []struct {
		name      string
		addresses []netip.Addr
	}
	for _, n := range names {
		if n == "" {
			continue
		}
		s, seen := c.state[n]
		if c.Nodes != nil {
			if ip, ok := c.Nodes.Get(n); ok {
				addrs := []netip.Addr{ip}
				state[n] = lookedUp{at: now, addresses: addrs}
				if !slices.Equal(s.addresses, addrs) {
					changed = append(changed, struct {
						name      string
						addresses []netip.Addr
					}{n, addrs})
				}
				continue
			}
		}
		state[n] = s
		if !seen || c.MinAge == 0 || now.Sub(s.at) >= c.MinAge {
			due = append(due, n)
		}
	}
	c.state = state
	c.mu.Unlock()
	if c.Log != nil {
		for _, ch := range changed {
			c.Log.Info("address looked up", "name", ch.name, "addresses", ch.addresses)
		}
	}
	rank := func(n string) int {
		switch s := state[n]; {
		case len(s.addresses) > 0:
			return 0
		case !s.missed:
			return 1
		}
		return 2
	}
	ranks := make(map[string]int, len(due))
	for _, n := range due {
		ranks[n] = rank(n)
	}
	slices.SortStableFunc(due, func(a, b string) int { return cmp.Compare(ranks[a], ranks[b]) })

	ctx, cancel := context.WithTimeout(ctx, cmp.Or(c.Budget, 5*time.Second))
	defer cancel()
	work := make(chan string)
	var wg sync.WaitGroup
	for range min(len(due), cmp.Or(c.Parallel, 16)) {
		wg.Go(func() {
			for n := range work {
				one, done := context.WithTimeout(ctx, cmp.Or(c.Timeout, 2*time.Second))
				found, err := lookup(one, n)
				done()
				if ctx.Err() != nil && err != nil {
					continue // out of budget: nothing is known of it
				}
				c.put(n, found, err)
			}
		})
	}
	for _, n := range due {
		select {
		case work <- n:
			continue
		case <-ctx.Done():
		}
		break
	}
	close(work)
	wg.Wait()
}

func (c *Addresses) put(name string, found []netip.Addr, err error) {
	var addresses []netip.Addr
	for _, a := range found {
		if a = a.Unmap(); a.Is4() || c.Network == "ip" {
			addresses = append(addresses, a)
		}
	}
	// Sorted, since a resolver rotates them; bounded, since anyone may own the name.
	slices.SortFunc(addresses, netip.Addr.Compare)
	addresses = addresses[:min(len(addresses), 16)]
	c.mu.Lock()
	before := c.state[name]
	after := lookedUp{at: time.Now(), addresses: addresses, missed: len(addresses) == 0}
	if after.missed {
		after.addresses = before.addresses
	}
	c.state[name] = after
	c.mu.Unlock()
	if c.Log == nil {
		return
	}
	switch {
	case after.missed && !before.missed:
		c.Log.Warn("a name resolves to no address here; what answers it keeps the address known before, or SERVFAIL", "name", name, "error", err)
	case !after.missed && !slices.Equal(before.addresses, addresses):
		c.Log.Info("address looked up", "name", name, "addresses", addresses)
	}
}
