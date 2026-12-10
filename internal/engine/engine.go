// Package engine holds the service's current state: it reloads the
// projection from the database every few seconds and on every handled event,
// looks up the service VIPs the answers need, swaps the answers whole, and
// asks the zone reconciler for a pass when anything moved.
//
// Both replicas share the database, and an event is handled by one of them
// only, so the reload is what keeps the other current; it also makes a
// target set through the API answer within one interval.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
)

// Engine is the service's current state.
type Engine struct {
	Config     config.Config
	Projection *projection.Projection
	VIPs       *resolve.VIPs
	// Reconciler, when set, is asked for a pass whenever the state moved.
	Reconciler *zone.Reconciler
	// CaughtUp reports whether the event listeners have read to the head
	// of the log (eventstream.Bus.Ready); nil never marks it.
	CaughtUp func(ctx context.Context) error
	// Interval is how often the state is reloaded (default 5 s).
	Interval time.Duration
	Log      *slog.Logger

	current  atomic.Pointer[responder.Current]
	snapshot atomic.Pointer[projection.Snapshot]
	pokes    chan struct{}
	once     sync.Once
	marked   atomic.Bool
	last     string
}

func (e *Engine) init() {
	e.once.Do(func() {
		e.pokes = make(chan struct{}, 1)
		if e.Interval <= 0 {
			e.Interval = 5 * time.Second
		}
		if e.Log == nil {
			e.Log = slog.Default()
		}
	})
}

// Poke asks for a reload now: after a handled event or an API write.
func (e *Engine) Poke() {
	e.init()
	select {
	case e.pokes <- struct{}{}:
	default:
	}
}

// Current is the answers' state; nil before the first load.
func (e *Engine) Current() *responder.Current { return e.current.Load() }

// Loaded is the liveness check of the projection: it fails until the state
// was read from the database once.
func (e *Engine) Loaded(context.Context) error {
	if e.current.Load() == nil {
		return errors.New("the projection has not been read from the database yet")
	}
	return nil
}

// Run reloads at once, on every poke and every Interval, until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	e.init()
	t := time.NewTicker(e.Interval)
	defer t.Stop()
	for {
		e.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.pokes:
		}
	}
}

func (e *Engine) tick(ctx context.Context) {
	if e.CaughtUp != nil && !e.marked.Load() && e.CaughtUp(ctx) == nil {
		if err := e.Projection.MarkReachedHead(ctx, time.Now().UTC()); err != nil {
			e.Log.Warn("could not store that the projection reached the head of the log", "error", err)
		} else {
			e.marked.Store(true)
			e.Log.Info("the projection has read to the head of the log")
		}
	}
	if err := e.Reload(ctx); err != nil {
		e.Log.Warn("the projection could not be reloaded; the answers stay as they are", "error", err)
	}
}

// Reload reads the projection, refreshes the VIPs it needs and swaps the
// answers. When anything moved, it asks the reconciler for a pass.
func (e *Engine) Reload(ctx context.Context) error {
	e.init()
	snap, err := e.Projection.Load(ctx)
	if err != nil {
		return err
	}
	in := e.input(snap)
	model := records.Build(in.State, nil)
	var aliases []string
	for _, n := range model.Names {
		if n.Exposure == records.Private {
			aliases = append(aliases, n.Alias)
		}
	}
	slices.Sort(aliases)
	aliases = slices.Compact(aliases)
	e.VIPs.Refresh(ctx, aliases)
	var node []netip.Addr
	for _, a := range zone.NodeAddresses(e.Config.NodeAddress, nil) {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() {
			node = append(node, ip)
		}
	}
	cur := &responder.Current{
		Model:         model,
		Authoritative: in.Authoritative,
		Node:          node,
		VIP:           e.VIPs.Get,
	}
	e.snapshot.Store(&snap)
	e.current.Store(cur)
	fingerprint := e.fingerprint(in, model, aliases)
	if fingerprint != e.last {
		e.last = fingerprint
		if e.Reconciler != nil {
			e.Reconciler.Request()
		}
	}
	return nil
}

// Input is what one zone pass plans from, read fresh from the database.
func (e *Engine) Input(ctx context.Context) (zone.Input, error) {
	snap, err := e.Projection.Load(ctx)
	if err != nil {
		return zone.Input{}, err
	}
	return e.input(snap), nil
}

func (e *Engine) input(snap projection.Snapshot) zone.Input {
	return zone.Input{
		Authoritative: !snap.ReachedHead.IsZero(),
		State: records.State{
			Domain:       e.Config.Domain,
			Environments: []string{e.Config.Environment},
			Default:      e.Config.Environment,
			Projects:     snap.Projects,
			Deployments:  snap.Deployments,
		},
		NodeAddress: e.Config.NodeAddress,
		VIP:         e.VIPs.Get,
	}
}

func (e *Engine) fingerprint(in zone.Input, model *records.Model, aliases []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v|", in.Authoritative)
	for _, n := range model.Names {
		fmt.Fprintf(&b, "%s %s %s %s;", n.Name, n.Exposure, n.Target, n.Alias)
	}
	for _, a := range aliases {
		v, _ := e.VIPs.Get(a)
		fmt.Fprintf(&b, "%s=%s;", a, v)
	}
	return b.String()
}

// Plan is the zone plan of the current state, for the records API.
func (e *Engine) Plan() (zone.Plan, bool) {
	snap := e.snapshot.Load()
	if snap == nil {
		return zone.Plan{}, false
	}
	in := e.input(*snap)
	node := zone.NodeAddresses(in.NodeAddress, nil)
	if !in.Authoritative {
		return zone.MakePlan(records.Seed(in.State, nil), zone.Inputs{Node: node}), true
	}
	return zone.MakePlan(records.Build(in.State, nil), zone.Inputs{Node: node, VIP: in.VIP}), true
}
