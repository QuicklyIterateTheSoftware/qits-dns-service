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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/names"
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
	// VIPs are the services' addresses by wire alias, Hosts those of the
	// CNAME targets outside the names.
	VIPs, Hosts *resolve.Addresses
	// Reconciler, when set, is asked for a pass whenever the state moved.
	Reconciler *zone.Reconciler
	// CaughtUp reports whether the event listeners have read to the head
	// of the log (eventstream.Bus.Ready); nil never marks it.
	CaughtUp func(ctx context.Context) error
	// Interval is how often the state is reloaded (default 5 s).
	Interval time.Duration
	Log      *slog.Logger

	current atomic.Pointer[responder.Current]
	state   atomic.Pointer[zone.Input]
	sources atomic.Pointer[Sources]
	pokes   chan struct{}
	once    sync.Once
	marked  atomic.Bool
	last    string
	said    map[records.Finding]bool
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

// Reload reads the projection, looks up what its names need and swaps the
// answers. When anything moved, it asks the reconciler for a pass.
func (e *Engine) Reload(ctx context.Context) error {
	e.init()
	snap, err := e.Projection.Load(ctx)
	if err != nil {
		return err
	}
	in, findings := e.input(snap)
	aliases, hosts := in.Model.Needs()
	e.VIPs.Refresh(ctx, aliases)
	e.Hosts.Refresh(ctx, hosts)
	var node []netip.Addr
	for _, a := range zone.NodeAddresses(e.Config.NodeAddress, nil) {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() {
			node = append(node, ip)
		}
	}
	e.report(findings)
	e.sources.Store(&Sources{Projects: names.Status(snap.Projects),
		Refused: names.Findings(findings.Refused), Clashes: names.Findings(findings.Clashes)})
	e.state.Store(&in)
	e.current.Store(&responder.Current{
		Model:         in.Model,
		Authoritative: in.Authoritative,
		Node:          node,
		VIP:           e.VIPs.First,
		Host:          e.Hosts.Get,
	})
	fingerprint := e.fingerprint(in, aliases, hosts)
	if fingerprint != e.last {
		e.last = fingerprint
		if e.Reconciler != nil {
			e.Reconciler.Request()
		}
	}
	return nil
}

// Sources are how the name sources do, and which of their names are not used.
type Sources struct {
	Projects []names.ProjectStatus `json:"projects"`
	Refused  []records.Finding     `json:"refused"`
	Clashes  []records.Finding     `json:"clashes"`
}

// Sources are the state of the name sources at the last load; nil before it.
func (e *Engine) Sources() *Sources { return e.sources.Load() }

// report logs each name that is not used once while that lasts.
func (e *Engine) report(f records.Findings) {
	now := map[records.Finding]bool{}
	say := func(msg string, found []records.Finding) {
		for _, f := range found {
			if now[f] = true; !e.said[f] {
				e.Log.Warn(msg, "project", f.Project, "application", f.Application, "name", f.Name, "reason", f.Reason)
			}
		}
	}
	say("a name source gives a name it may not give; it is not used", f.Refused)
	say("two name sources give the same name; the first one's is used", f.Clashes)
	e.said = now
}

// Input is what one zone pass plans from, read fresh from the database.
func (e *Engine) Input(ctx context.Context) (zone.Input, error) {
	snap, err := e.Projection.Load(ctx)
	if err != nil {
		return zone.Input{}, err
	}
	in, _ := e.input(snap)
	return in, nil
}

func (e *Engine) input(snap projection.Snapshot) (zone.Input, records.Findings) {
	model, findings := records.FromSources(e.Config.Domain, e.Config.Environment, projection.Lists(snap.Projects))
	return zone.Input{
		Authoritative: !snap.ReachedHead.IsZero(),
		Model:         model,
		Given:         snap.Given,
		NodeAddress:   e.Config.NodeAddress,
		VIP:           e.VIPs.First,
		Host:          e.Hosts.Get,
	}, findings
}

func (e *Engine) fingerprint(in zone.Input, aliases, hosts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v|", in.Authoritative)
	for _, n := range in.Model.Names {
		fmt.Fprintf(&b, "%s %s %s %s %s %v;", n.Name, n.Exposure, n.Target, n.Alias, n.CNAME, n.Addresses)
	}
	for _, a := range aliases {
		v, _ := e.VIPs.First(a)
		fmt.Fprintf(&b, "%s=%s;", a, v)
	}
	for _, h := range hosts {
		_, known := e.Hosts.Get(h)
		fmt.Fprintf(&b, "%s=%v;", h, known)
	}
	return b.String()
}

// Plan is the zone plan of the current state, for the records API.
func (e *Engine) Plan() (zone.Plan, bool) {
	in := e.state.Load()
	if in == nil {
		return zone.Plan{}, false
	}
	node := zone.NodeAddresses(in.NodeAddress, nil)
	if !in.Authoritative {
		own, _ := records.FromSources(in.Model.Domain, "", nil)
		return zone.MakePlan(own, zone.Inputs{Node: node}), true
	}
	return zone.MakePlan(in.Model, zone.Inputs{Node: node, VIP: in.VIP, Host: in.Host}), true
}
