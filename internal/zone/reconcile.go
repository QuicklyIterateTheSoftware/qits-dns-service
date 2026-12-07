package zone

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// Input is what one pass reads, behind one seam so a test pins it.
type Input struct {
	// Authoritative is false until the projection has read to the head of
	// the log once: then a seed pass writes only what code knows.
	Authoritative bool
	// State is the projection's state.
	State records.State
	// NodeAddress is the node address setting, unparsed.
	NodeAddress []string
	// Tunnel is the private names' address: the newest announced, else the
	// QITS_DNS_TUNNEL_ADDRESS setting.
	Tunnel string
	// VIP is a wire alias's service VIP, false while unknown.
	VIP func(alias string) (string, bool)
}

// Change is one write a pass made, or in shadow would make.
type Change struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Values   []string `json:"values,omitempty"`
	Exposure string   `json:"exposure,omitempty"`
	TTL      int      `json:"ttl,omitempty"`
	// Expected, when set, says why this change is expected while the edges
	// still write the zone: it does not count against the cutover.
	Expected string `json:"expected,omitempty"`
}

// Report is the last pass: the zone writes it made (write mode) or would
// make (shadow mode).
type Report struct {
	Mode   string    `json:"-"`
	Create []Change  `json:"create"`
	Set    []Change  `json:"set"`
	Delete []Change  `json:"delete"`
	At     time.Time `json:"-"`
	// Seed is true when the pass was a seed pass.
	Seed bool `json:"-"`
}

// Reconciler converges the owned RRSets of the zone on the plan.
//
// Triggers: Request (debounced) and a backstop every Interval. A Hetzner
// failure is a WARN and is retried on the next trigger. In shadow mode it
// lists the zone and reports the diff it would make, without one write; in
// write mode it holds Lock for the pass, so two processes never write
// together.
type Reconciler struct {
	// Input reads what one pass plans from.
	Input func(ctx context.Context) (Input, error)
	// Zone gives the zone client for one pass.
	Zone func(ctx context.Context) (Records, error)
	// Write is true in write mode; false (shadow) never writes.
	Write bool
	// Lock takes the one-writer lock for a write pass: release, and false
	// when another process holds it.
	Lock func(ctx context.Context) (func(), bool, error)
	Log  *slog.Logger
	// Debounce is how long a request waits for the changes behind it
	// (default 5 s); Interval is the backstop (default 10 min).
	Debounce time.Duration
	Interval time.Duration

	once       sync.Once
	requests   chan struct{}
	run        sync.Mutex
	mu         sync.Mutex
	last       Report
	notes      map[string]string
	collisions map[string]bool
	invalid    map[string]bool
	// made are the changes write passes made, and when (contested).
	made map[string]time.Time
}

func (r *Reconciler) init() {
	r.once.Do(func() {
		r.requests = make(chan struct{}, 1)
		r.notes = map[string]string{}
		r.collisions = map[string]bool{}
		r.invalid = map[string]bool{}
		r.made = map[string]time.Time{}
		if r.Log == nil {
			r.Log = slog.Default()
		}
		if r.Debounce <= 0 {
			r.Debounce = 5 * time.Second
		}
		if r.Interval <= 0 {
			r.Interval = 10 * time.Minute
		}
	})
}

// Request asks for a pass after Debounce. At most one request is
// outstanding.
func (r *Reconciler) Request() {
	r.init()
	select {
	case r.requests <- struct{}{}:
	default:
	}
}

// Last is the last pass's report.
func (r *Reconciler) Last() Report {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Run passes at once, on every request after the debounce, and every
// Interval, until ctx ends.
func (r *Reconciler) Run(ctx context.Context) {
	r.init()
	r.Safely(ctx)
	backstop := time.NewTicker(r.Interval)
	defer backstop.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-backstop.C:
			r.Safely(ctx)
		case <-r.requests:
			select {
			case <-ctx.Done():
				return
			case <-time.After(r.Debounce):
			}
			r.Safely(ctx)
		}
	}
}

// Safely runs one pass and logs its failure.
func (r *Reconciler) Safely(ctx context.Context) {
	if err := r.Pass(ctx); err != nil {
		r.Log.Warn("zone records were not reconciled, retried on the next trigger", "error", err)
	}
}

// Pass is one pass: decide whether to act at all, then converge the owned
// RRSets on the plan.
func (r *Reconciler) Pass(ctx context.Context) error {
	r.init()
	r.run.Lock()
	defer r.run.Unlock()
	in, err := r.Input(ctx)
	if err != nil {
		return err
	}
	if r.Write && r.Lock != nil {
		release, ok, err := r.Lock(ctx)
		if err != nil {
			return err
		}
		if !ok {
			r.note("writer", "zone records: another process holds the writer lock; this one waits")
			return nil
		}
		defer release()
		r.forget("writer")
	}
	node := NodeAddresses(in.NodeAddress, r.warnInvalid)
	if !in.Authoritative {
		return r.seed(ctx, in, node)
	}
	r.forget("seed")
	if node == nil {
		r.note("public", "zone records: no node address is configured (QITS_EDGE_DNS_NODE_ADDRESS); no public record is written and none deleted")
	} else {
		r.forget("public")
	}
	if in.Tunnel == "" && node == nil {
		return nil
	}
	model := records.Build(in.State, r.warnOutside(in.State.Domain))
	if node != nil && slices.Contains(model.Projects, records.NodeLabel) {
		r.note("reserved", "zone records: a project has the slug 'node', which is the node's own name; no node record and no CNAME is written while it exists, because its door would be a CNAME to itself")
	} else {
		r.forget("reserved")
	}
	plan := MakePlan(model, Inputs{Node: node, Tunnel: in.Tunnel, VIP: in.VIP})
	zone, err := r.zone(ctx)
	if err != nil {
		return err
	}
	return r.apply(ctx, zone, plan, false)
}

// seed is the seed pass (qits-2293): before the projection has read to the
// head of the log, only the names code knows are created or set. Nothing is
// deleted, no type switched; the private half waits.
func (r *Reconciler) seed(ctx context.Context, in Input, node []string) error {
	if node == nil {
		r.Log.Debug("zone records wait for the projection to read to the head of the log")
		return nil
	}
	r.note("seed", "zone records: the projection has not read to the head of the log yet; a seed pass writes only the node, the apex and the platform applications' names "+
		fmt.Sprint(records.PlatformLabels())+", and deletes nothing")
	model := records.Seed(in.State, r.warnOutside(in.State.Domain))
	plan := MakePlan(model, Inputs{Node: node})
	zone, err := r.zone(ctx)
	if err != nil {
		return err
	}
	return r.apply(ctx, zone, plan, true)
}

func (r *Reconciler) zone(ctx context.Context) (*recorder, error) {
	z, err := r.Zone(ctx)
	if err != nil {
		return nil, err
	}
	return &recorder{Records: z, write: r.Write}, nil
}

// outcome is what one write left at its name.
type outcome int

const (
	// inPlace: written or unchanged, an owned record answers.
	inPlace outcome = iota
	// handMade: a hand-made record answers, which this service leaves alone.
	handMade
	// failed: not written; retried on the next trigger.
	failed
)

// apply converges the owned RRSets on plan.
//
// Order is the safety. Every lookup comes before any write, so a pass that
// cannot list or read the zone writes and deletes nothing. Then the node
// record, the private hosts, the CNAMEs (only once the node is in place,
// deepest name first) and the apex. Deletes come only after every create and
// set, and a stale record is one whose (name, type) nothing wants.
//
// A type switch at one name (an application that turned from private to
// public or back) is a delete and a create back to back in the same pass:
// Hetzner refuses a CNAME beside an A, and the zone's negative TTL is an hour,
// so the gap is never split across passes.
//
// A name that holds an unlabelled record of a conflicting type, one a person
// made, is skipped with one WARN. The edge's migration of the hand-made
// records (qits-2292) is finished and not ported.
//
// A seed pass makes only the creates and sets.
func (r *Reconciler) apply(ctx context.Context, zone *recorder, plan Plan, seed bool) error {
	zone.expected = plan.Expected
	// ---- reads: all of them, before any write ----
	owned, err := zone.Owned(ctx)
	if err != nil {
		return err
	}
	actual := map[string]map[string]RRSet{}
	for _, rr := range owned {
		typ := strings.ToUpper(rr.Type)
		if rr.Owned() && isType(typ) {
			name := strings.ToLower(rr.Name)
			if actual[name] == nil {
				actual[name] = map[string]RRSet{}
			}
			actual[name][typ] = rr
		}
	}
	looked := map[string]*RRSet{}
	lookedUp := map[string]bool{}
	hand := map[string][]RRSet{}
	for _, w := range plan.Wants() {
		there := actual[w.Name]
		if _, ok := there[w.Type]; ok {
			continue
		}
		var found []RRSet
		for _, typ := range conflicting(w.Type, true) {
			if _, ok := there[typ]; ok {
				continue
			}
			key := w.Name + "/" + typ
			if !lookedUp[key] {
				rr, err := zone.Get(ctx, w.Name, typ)
				if err != nil {
					return err
				}
				if rr != nil && !(!rr.Owned() && strings.EqualFold(rr.Name, w.Name) && strings.EqualFold(rr.Type, typ)) {
					rr = nil
				}
				looked[key], lookedUp[key] = rr, true
			}
			if rr := looked[key]; rr != nil {
				found = append(found, *rr)
			}
		}
		hand[w.Name+"/"+w.Type] = found
	}

	// ---- writes, in order ----
	p := &pass{r: r, zone: zone, actual: actual, hand: hand, seed: seed, outcomes: map[string]outcome{}}
	nodeInPlace := len(plan.Node) > 0
	for _, w := range plan.Node {
		if p.put(ctx, w) != inPlace {
			nodeInPlace = false
		}
	}
	for _, w := range plan.Privates {
		p.put(ctx, w)
	}
	if nodeInPlace {
		deepest := slices.Clone(plan.CNAMEs)
		slices.SortStableFunc(deepest, func(a, b Want) int {
			return cmp.Or(cmp.Compare(depth(b.Name), depth(a.Name)), cmp.Compare(a.Name, b.Name))
		})
		for _, w := range deepest {
			p.put(ctx, w)
		}
	} else if len(plan.CNAMEs) > 0 && len(plan.Node) > 0 {
		r.Log.Warn("zone records: node record node.<domain> is not in place; no CNAME is written this pass")
	}
	for _, w := range plan.Apex {
		p.put(ctx, w)
	}
	if seed {
		r.finish(zone, true)
		return nil
	}

	// ---- deletes, after every create and set ----
	wanted := plan.Names()
	names := make([]string, 0, len(actual))
	for n := range actual {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, name := range names {
		types := make([]string, 0, len(actual[name]))
		for t := range actual[name] {
			types = append(types, t)
		}
		slices.Sort(types)
		for _, typ := range types {
			rr := actual[name][typ]
			if p.wanted(name, typ, plan) || plan.Reserved[name] {
				continue
			}
			if wanted[name] && p.conflictsWithWant(name, typ, plan) {
				// A type switch this pass did not make (the node was not in place,
				// or the switch's delete failed): the old record still answers.
				continue
			}
			base := strings.TrimPrefix(name, "*.")
			covering := strings.HasPrefix(name, "*.")
			for other := range actual {
				covering = covering || strings.HasSuffix(other, "."+name)
			}
			for other := range wanted {
				covering = covering || strings.HasSuffix(other, "."+name)
			}
			if covering {
				// Anything that may still be what answers below it.
				if !plan.PublicActive || !nodeInPlace || !p.allInPlaceBelow(base, plan) {
					continue
				}
			} else if rr.Exposure() == Public && !plan.PublicActive || rr.Exposure() == Private && !plan.PrivateActive {
				continue
			}
			p.delete(ctx, name, typ)
		}
	}
	r.mu.Lock()
	for n := range r.collisions {
		if !wanted[n] {
			delete(r.collisions, n)
		}
	}
	r.mu.Unlock()
	r.finish(zone, false)
	return nil
}

// finish stores the pass's report and logs one line per change. In shadow
// mode every line says that nothing was written. In write mode a change that
// repeats one the previous write pass made means something put the record
// back in between: another writer. That is a WARN.
func (r *Reconciler) finish(zone *recorder, seed bool) {
	rep := zone.report
	rep.Seed, rep.At = seed, time.Now().UTC()
	rep.Mode = "shadow"
	if r.Write {
		rep.Mode = "write"
	}
	say := func(action string, c Change, args ...any) {
		args = append([]any{"name", c.Name, "type", c.Type}, args...)
		if c.Expected != "" {
			args = append(args, "expected", c.Expected)
		}
		if r.Write {
			r.Log.Info("zone record "+action+"d", args...)
		} else {
			r.Log.Info("zone record would "+action+" (shadow, nothing written)", args...)
		}
	}
	for _, c := range rep.Create {
		say("create", c, "values", c.Values, "exposure", c.Exposure)
	}
	for _, c := range rep.Set {
		say("update", c, "values", c.Values, "exposure", c.Exposure, "ttl", c.TTL)
	}
	for _, c := range rep.Delete {
		say("delete", c)
	}
	if r.Write {
		r.contested(rep)
	}
	if rep.Create == nil {
		rep.Create = []Change{}
	}
	if rep.Set == nil {
		rep.Set = []Change{}
	}
	if rep.Delete == nil {
		rep.Delete = []Change{}
	}
	r.mu.Lock()
	r.last = rep
	r.mu.Unlock()
}

// ContestWindow is how long a change is remembered: making it again within
// the window means something put the record back in between.
const ContestWindow = time.Hour

// contested warns for each change a write pass within ContestWindow made
// too: the record was put back in between, so another process writes the
// zone (the private edge, while its writer is on).
func (r *Reconciler) contested(rep Report) {
	now := rep.At
	for key, at := range r.made {
		if now.Sub(at) > ContestWindow {
			delete(r.made, key)
		}
	}
	add := func(action string, c Change) {
		key := action + " " + c.Name + " " + c.Type + " " + strings.Join(c.Values, ",")
		if _, ok := r.made[key]; ok {
			r.Log.Warn("zone record was changed back since this service last changed it: another process writes the zone, unless the plan itself moved back. Turn the other writer off (QITS_EDGE_DNS_RECORDS_ENABLED=false on qits-edge-private) or set QITS_DNS_ZONE_MODE=shadow here",
				"action", action, "name", c.Name, "type", c.Type, "values", c.Values)
		}
		r.made[key] = now
	}
	for _, c := range rep.Create {
		add("create", c)
	}
	for _, c := range rep.Set {
		add("update", c)
	}
	for _, c := range rep.Delete {
		add("delete", c)
	}
}

// pass is one pass's writes and what they did.
type pass struct {
	r        *Reconciler
	zone     *recorder
	actual   map[string]map[string]RRSet
	hand     map[string][]RRSet
	seed     bool
	outcomes map[string]outcome
}

func (p *pass) put(ctx context.Context, w Want) outcome {
	o := p.write(ctx, w)
	// A name with two types (the node's A and AAAA) is in place only when
	// both are.
	if prev, ok := p.outcomes[w.Name]; !ok || prev != failed {
		p.outcomes[w.Name] = o
	}
	return o
}

func (p *pass) write(ctx context.Context, w Want) outcome {
	there := p.actual[w.Name]
	if existing, ok := there[w.Type]; ok {
		if err := p.update(ctx, w, existing); err != nil {
			p.r.Log.Warn("zone record was not written, retried on the next trigger", "name", w.Name, "type", w.Type, "error", err)
			return failed
		}
		return inPlace
	}
	if found := p.hand[w.Name+"/"+w.Type]; len(found) > 0 {
		p.r.warnOnce(w.Name, "zone record is skipped: the zone already holds an unlabelled RRSet there, which this service never touches",
			"name", w.Name, "type", w.Type, "unlabelled", strings.ToUpper(found[0].Type))
		return handMade
	}
	var old []string
	for _, other := range conflicting(w.Type, false) {
		if _, ok := there[other]; ok {
			old = append(old, other)
		}
	}
	if p.seed && len(old) > 0 {
		p.r.Log.Debug("zone record waits for the full pass: switching its type is not a seed write", "name", w.Name, "type", w.Type, "from", old)
		return handMade
	}
	for _, other := range old {
		if err := p.zone.Delete(ctx, w.Name, other); err != nil {
			p.r.Log.Warn("zone record was not written, retried on the next trigger", "name", w.Name, "type", w.Type, "error", err)
			return failed
		}
		delete(there, other)
	}
	if err := p.zone.Create(ctx, w.Name, w.Type, w.Values, w.Exposure); err != nil {
		p.r.Log.Warn("zone record was not written, retried on the next trigger", "name", w.Name, "type", w.Type, "error", err)
		return failed
	}
	if len(old) > 0 {
		if p.r.Write {
			p.r.Log.Info("zone record switched type: deleted and re-created back to back", "name", w.Name, "from", strings.Join(old, "+"), "to", w.Type)
		} else {
			p.r.Log.Info("zone record would switch type (shadow, nothing written): a delete and a create back to back", "name", w.Name, "from", strings.Join(old, "+"), "to", w.Type)
		}
	}
	return inPlace
}

func (p *pass) update(ctx context.Context, w Want, existing RRSet) error {
	changed := false
	if w.Exposure != existing.Exposure() {
		labels := map[string]string{}
		for k, v := range existing.Labels {
			labels[k] = v
		}
		labels[OwnerLabel] = w.Exposure
		if err := p.zone.SetLabels(ctx, w.Name, w.Type, labels); err != nil {
			return err
		}
		changed = true
	}
	if !same(w.Type, existing.Values, w.Values) {
		if err := p.zone.SetRecords(ctx, w.Name, w.Type, w.Values); err != nil {
			return err
		}
		changed = true
	}
	if existing.TTL != TTL {
		if err := p.zone.ChangeTTL(ctx, w.Name, w.Type); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		p.zone.set(w)
	}
	return nil
}

// allInPlaceBelow reports whether every wanted name strictly below base has
// a record answering it after this pass's writes.
func (p *pass) allInPlaceBelow(base string, plan Plan) bool {
	for _, w := range plan.Wants() {
		if strings.HasSuffix(w.Name, "."+base) {
			if o, ok := p.outcomes[w.Name]; !ok || o == failed {
				return false
			}
		}
	}
	return true
}

func (p *pass) wanted(name, typ string, plan Plan) bool {
	for _, w := range plan.Wants() {
		if w.Name == name && w.Type == typ {
			return true
		}
	}
	return false
}

func (p *pass) conflictsWithWant(name, typ string, plan Plan) bool {
	for _, w := range plan.Wants() {
		if w.Name == name && slices.Contains(conflicting(w.Type, false), typ) {
			return true
		}
	}
	return false
}

func (p *pass) delete(ctx context.Context, name, typ string) {
	if err := p.zone.Delete(ctx, name, typ); err != nil {
		p.r.Log.Warn("zone record was not deleted, retried on the next trigger", "name", name, "type", typ, "error", err)
	}
}

func depth(name string) int { return strings.Count(name, ".") + 1 }

func (r *Reconciler) warnOnce(name, msg string, args ...any) {
	r.mu.Lock()
	seen := r.collisions[name]
	r.collisions[name] = true
	r.mu.Unlock()
	if !seen {
		r.Log.Warn(msg, args...)
	}
}

func (r *Reconciler) warnInvalid(v string) {
	r.mu.Lock()
	seen := r.invalid[v]
	r.invalid[v] = true
	r.mu.Unlock()
	if !seen {
		r.Log.Warn("zone records: a node address is not an IPv4 or IPv6 literal and is ignored", "value", v)
	}
}

func (r *Reconciler) warnOutside(domain string) func(string) {
	return func(name string) {
		r.Log.Warn("a composed name is outside the zone; no record is written for it", "name", name, "zone", domain)
	}
}

// note logs reason at INFO when it differs from the one last logged for
// topic, so each state is said once.
func (r *Reconciler) note(topic, reason string) {
	r.mu.Lock()
	prev := r.notes[topic]
	r.notes[topic] = reason
	r.mu.Unlock()
	if prev != reason {
		r.Log.Info(reason)
	}
}

func (r *Reconciler) forget(topic string) {
	r.mu.Lock()
	delete(r.notes, topic)
	r.mu.Unlock()
}

// recorder is the zone one pass sees. Reads go to the zone. Writes are
// recorded for the report, and reach the zone only in write mode: in shadow
// a write succeeds without a call, so the pass plans exactly as it would.
type recorder struct {
	Records
	write  bool
	report Report
	// expected are the plan's expected names and why (Plan.Expected).
	expected map[string]string
}

func (z *recorder) Create(ctx context.Context, name, typ string, values []string, exposure string) error {
	if z.write {
		if err := z.Records.Create(ctx, name, typ, values, exposure); err != nil {
			return err
		}
	}
	z.report.Create = append(z.report.Create, Change{Name: name, Type: typ, Values: values, Exposure: exposure, Expected: z.expected[name]})
	return nil
}

func (z *recorder) SetRecords(ctx context.Context, name, typ string, values []string) error {
	if z.write {
		return z.Records.SetRecords(ctx, name, typ, values)
	}
	return nil
}

func (z *recorder) ChangeTTL(ctx context.Context, name, typ string) error {
	if z.write {
		return z.Records.ChangeTTL(ctx, name, typ)
	}
	return nil
}

func (z *recorder) SetLabels(ctx context.Context, name, typ string, labels map[string]string) error {
	if z.write {
		return z.Records.SetLabels(ctx, name, typ, labels)
	}
	return nil
}

func (z *recorder) Delete(ctx context.Context, name, typ string) error {
	if z.write {
		if err := z.Records.Delete(ctx, name, typ); err != nil {
			return err
		}
	}
	z.report.Delete = append(z.report.Delete, Change{Name: name, Type: typ, Expected: z.expected[name]})
	return nil
}

// set records one changed RRSet: its new values, label and TTL.
func (z *recorder) set(w Want) {
	z.report.Set = append(z.report.Set, Change{Name: w.Name, Type: w.Type, Values: w.Values, Exposure: w.Exposure, TTL: TTL, Expected: z.expected[w.Name]})
}
