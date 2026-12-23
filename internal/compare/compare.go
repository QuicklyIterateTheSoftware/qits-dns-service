// Package compare shows what would change if the names came from the name
// sources (qits-4994), the way the shadow report shows what a zone pass
// would write. It only reads what the engine serves, and it looks addresses
// up for itself, so nothing in here reaches an answer or the zone.
package compare

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
)

// How a name differs.
const (
	// Missing: served today, and no source gives it.
	Missing = "missing"
	// New: a source gives it, and it is not served today.
	New = "new"
	// Changed: both have it, not the same.
	Changed = "changed"
)

// Side is a name as one of the two has it.
type Side struct {
	Exposure string `json:"exposure"`
	Target   string `json:"target"`
	// Service is the wire alias behind a target service.
	Service *string `json:"service"`
	Zone    *string `json:"zone"`
	// Tunnel and Overlay are the views' A answers, and the AAAA ones where
	// there are any.
	Tunnel  string `json:"tunnel"`
	Overlay string `json:"overlay"`
}

// Difference is one name that would change.
type Difference struct {
	Name       string `json:"name"`
	Difference string `json:"difference"`
	// Since is when this task first saw it so. A deployment in progress makes
	// one that passes by itself.
	Since time.Time `json:"since"`
	Today *Side     `json:"today"`
	Then  *Side     `json:"then"`
}

// Report is the last comparison.
type Report struct {
	At time.Time `json:"at"`
	// Ready is true when nothing would change, every project's sources are
	// known, and each gave a valid list on the last attempt.
	Ready bool `json:"ready"`
	// Compared is how many names both have, the same or not.
	Compared    int                   `json:"compared"`
	Projects    []names.ProjectStatus `json:"projects"`
	Refused     []records.Finding     `json:"refused"`
	Clashes     []records.Finding     `json:"clashes"`
	Differences []Difference          `json:"differences"`
}

// Comparer compares after every read of a source and every Interval.
type Comparer struct {
	Engine     *engine.Engine
	Projection *projection.Projection
	// VIPs and Hosts look up what the sources' names need.
	VIPs, Hosts *resolve.Addresses
	// Interval is the time between two comparisons (default 30 s).
	Interval time.Duration
	Log      *slog.Logger

	once  sync.Once
	pokes chan struct{}
	last  atomic.Pointer[Report]
	run   sync.Mutex
	since map[string]time.Time
	said  map[string]bool
}

func (c *Comparer) init() {
	c.once.Do(func() {
		c.pokes = make(chan struct{}, 1)
		c.Interval = cmp.Or(c.Interval, 30*time.Second)
		c.since, c.said = map[string]time.Time{}, map[string]bool{}
		if c.Log == nil {
			c.Log = slog.Default()
		}
	})
}

// Poke asks for a comparison now.
func (c *Comparer) Poke() {
	c.init()
	select {
	case c.pokes <- struct{}{}:
	default:
	}
}

// Last is the last report; nil before the first.
func (c *Comparer) Last() *Report {
	if c == nil {
		return nil
	}
	return c.last.Load()
}

// Forget drops the last report, for a test's next state.
func (c *Comparer) Forget() { c.last.Store(nil) }

// Run compares until ctx ends.
func (c *Comparer) Run(ctx context.Context) {
	c.init()
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("the names were not compared with the name sources", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.pokes:
		}
	}
}

// Pass compares once.
func (c *Comparer) Pass(ctx context.Context) (err error) {
	c.init()
	c.run.Lock()
	defer c.run.Unlock()
	defer func() {
		if p := recover(); p != nil { // a comparison must not stop the resolver
			err = fmt.Errorf("comparing: %v", p)
		}
	}()
	projects, err := c.Projection.Sources(ctx)
	if err != nil {
		return err
	}
	cfg := c.Engine.Config
	model, findings := records.FromSources(cfg.Domain, cfg.Environment, projection.Lists(projects))
	aliases, hosts := model.Needs()
	c.VIPs.Refresh(ctx, aliases)
	c.Hosts.Refresh(ctx, hosts)

	// Today's side is read last, so that both know the same addresses.
	today := c.Engine.Current()
	plan, ok := c.Engine.Plan()
	if today == nil || !ok {
		return nil
	}
	then := &responder.Current{Model: model, Authoritative: today.Authoritative, Node: today.Node, VIP: c.VIPs.First, Host: c.Hosts.Get}
	thenPlan := zone.MakePlan(model, zone.Inputs{Node: zone.NodeAddresses(cfg.NodeAddress, nil), VIP: c.VIPs.First, Host: c.Hosts.Get})

	rep := &Report{At: time.Now().UTC(), Projects: names.Status(projects),
		Refused: names.Findings(findings.Refused), Clashes: names.Findings(findings.Clashes), Differences: []Difference{}}
	was, will := sides(today, plan), sides(then, thenPlan)
	all := map[string]bool{}
	for n := range was {
		all[n] = true
		if _, both := will[n]; both {
			rep.Compared++
		}
	}
	for n := range will {
		all[n] = true
	}
	since := map[string]time.Time{}
	for n := range all {
		a, b := was[n], will[n]
		d := Difference{Name: n, Today: a, Then: b}
		switch {
		case b == nil:
			d.Difference = Missing
		case a == nil:
			d.Difference = New
		case !a.same(b):
			d.Difference = Changed
		default:
			continue
		}
		key := d.Difference + " " + n + " " + a.String() + " " + b.String()
		d.Since = rep.At
		if at, seen := c.since[key]; seen {
			d.Since = at
		}
		since[key] = d.Since
		rep.Differences = append(rep.Differences, d)
	}
	slices.SortFunc(rep.Differences, func(a, b Difference) int { return cmp.Compare(a.Name, b.Name) })
	rep.Ready = today.Authoritative && len(rep.Differences) == 0 && len(rep.Refused) == 0 && len(rep.Clashes) == 0 && len(rep.Projects) > 0
	for _, p := range rep.Projects {
		rep.Ready = rep.Ready && p.Known
		for _, s := range p.Sources {
			rep.Ready = rep.Ready && s.Names != nil && s.Error == nil
		}
	}
	c.since = since
	c.report(rep)
	c.last.Store(rep)
	return nil
}

// report logs each finding once while it lasts.
func (c *Comparer) report(rep *Report) {
	now := map[string]bool{}
	say := func(key, msg string, args ...any) {
		now[key] = true
		if !c.said[key] {
			c.Log.Info(msg, args...)
		}
	}
	for _, d := range rep.Differences {
		say("d "+d.Difference+" "+d.Name+d.Today.String()+d.Then.String(), "a name would change with the name sources (nothing changed)",
			"name", d.Name, "difference", d.Difference, "today", d.Today.String(), "then", d.Then.String())
	}
	for _, f := range rep.Refused {
		say("r "+f.Project+f.Application+f.Name+f.Reason, "a name source gives a name it may not give", "project", f.Project, "application", f.Application, "name", f.Name, "reason", f.Reason)
	}
	for _, f := range rep.Clashes {
		say("c "+f.Project+f.Application+f.Name+f.Reason, "two name sources give the same name", "project", f.Project, "application", f.Application, "name", f.Name, "reason", f.Reason)
	}
	if rep.Ready {
		say("ready", "the name sources give exactly the names that are served", "names", rep.Compared)
	}
	c.said = now
}

func (s *Side) same(o *Side) bool { return s.String() == o.String() }

// String is everything that is compared.
func (s *Side) String() string {
	if s == nil {
		return "none"
	}
	return s.Exposure + " " + s.Target + " " + deref(s.Service) + ", zone " + deref(s.Zone) + ", tunnel " + s.Tunnel + ", overlay " + s.Overlay
}

func deref(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

// sides are every name of cur with what it answers and what plan writes.
func sides(cur *responder.Current, plan zone.Plan) map[string]*Side {
	zoned := map[string][]string{}
	for _, w := range plan.Wants() {
		zoned[w.Name] = append(zoned[w.Name], w.Type+" "+strings.Join(w.Values, ","))
	}
	out := map[string]*Side{}
	for _, n := range cur.Model.Names {
		s := &Side{Exposure: n.Exposure, Target: n.Target, Tunnel: views(cur, responder.Tunnel, n.FQDN), Overlay: views(cur, responder.Overlay, n.FQDN)}
		if n.CNAME != "" {
			s.Target += " " + n.CNAME
		}
		if n.Target == records.TargetService {
			s.Service = &n.Alias
		}
		if z, ok := zoned[n.Name]; ok {
			joined := strings.Join(z, "; ")
			s.Zone = &joined
		}
		out[n.Name] = s
	}
	return out
}

func views(cur *responder.Current, view responder.View, fqdn string) string {
	out := cur.Ask(view, fqdn, dns.TypeA).String()
	if six := cur.Ask(view, fqdn, dns.TypeAAAA); len(six.A) > 0 {
		out += "; AAAA " + join(six.A)
	}
	return out
}

func join(a []netip.Addr) string {
	var s []string
	for _, ip := range a {
		s = append(s, ip.String())
	}
	return strings.Join(s, ",")
}
