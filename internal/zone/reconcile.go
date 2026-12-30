package zone

import (
	"cmp"
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// Input is what one pass reads, behind one seam so a test pins it.
type Input struct {
	// Authoritative is false until the projection has read to the head of
	// the log once: before that nothing is written or deleted.
	Authoritative bool
	// Model are the names; Given the names a source ever gave, relative to
	// the zone: no other name's record is ever deleted.
	Model *records.Model
	Given map[string]bool
	// VIP is a wire alias's service VIP, false while unknown.
	VIP func(alias string) (string, bool)
	// Host are the addresses of a CNAME's target outside Model.
	Host func(name string) ([]netip.Addr, bool)
}

// Change is one write a pass made, or in shadow would make.
type Change struct {
	Name     string
	Type     string
	Values   []string
	Exposure apigen.Exposure
	TTL      int
}

// Report is the last pass: the zone writes it made (write mode) or would
// make (shadow mode).
type Report struct {
	Mode   string
	Create []Change
	Set    []Change
	Delete []Change
	// Kept are records with this service's label at a name that no source
	// gives, and that none ever gave: the bootstrap wrote them, or a version
	// before the name sources. They stay as they are.
	Kept []Change
	At   time.Time
	// Seed is true when the pass was a seed pass.
	Seed bool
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
	// RetryPause is the first pause between two tries of a create in a type
	// switch's gap (default 250 ms).
	RetryPause time.Duration

	once       sync.Once
	requests   chan struct{}
	run        sync.Mutex
	mu         sync.Mutex
	last       Report
	notes      map[string]string
	collisions map[string]bool
	// made are the changes write passes made, and when (contested).
	made map[string]time.Time
}

func (r *Reconciler) init() {
	r.once.Do(func() {
		r.requests = make(chan struct{}, 1)
		r.notes = map[string]string{}
		r.collisions = map[string]bool{}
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
		if r.RetryPause <= 0 {
			r.RetryPause = 250 * time.Millisecond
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
	// Read under the lock, so that this pass does not undo what another
	// process wrote from a newer state.
	in, err := r.Input(ctx)
	if err != nil {
		return err
	}
	if !in.Authoritative {
		r.note("seed", "zone records: the projection has not read to the head of the log yet; nothing is written or deleted")
		return nil
	}
	r.forget("seed")
	zone, err := r.zone(ctx)
	if err != nil {
		return err
	}
	return r.apply(ctx, zone, MakePlan(in.Model, Inputs{VIP: in.VIP, Host: in.Host}), in.Given, false)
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
// cannot list or read the zone writes and deletes nothing. Then the address
// records (services and stated addresses, so any CNAME target is in place
// first), then the CNAMEs (deepest name first). Deletes come only after every
// create and set, and a stale record is one whose (name, type) nothing wants.
// A stale name that an owned CNAME pointed at when the pass began stays until
// a later pass, whatever became of the CNAME: a failed switch still needs it.
//
// A type switch at one name (an application that turned from CNAME to A or
// back) is a delete and a create back to back in the same pass: Hetzner
// refuses a CNAME beside an A, and the zone's negative TTL is an hour, so the
// gap is never split across passes, and a create that fails in it is tried
// again at once.
//
// A name that holds an unlabelled record of a conflicting type, one a person
// made, is skipped with one WARN. At a public name every address record of a
// person conflicts: an AAAA beside their A would split the name.
//
// Only a name that a source gave before (given) is ever removed, beside the
// retired own records ("node" and "@"). The zone's label does not say who
// wrote a record: the bootstrap uses it too, for names that it needs before
// any source gives them. From the first list that has such a name on, the
// source owns it.
//
// A seed pass makes only the creates and sets, and leaves every name alone
// that holds a private record: it does not know yet which names are private.
func (r *Reconciler) apply(ctx context.Context, zone *recorder, plan Plan, given map[string]bool, seed bool) error {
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
	targets := cnameTargets(owned, plan.Domain)
	for _, w := range plan.Wants() {
		there := actual[w.Name]
		if _, ok := there[w.Type]; ok {
			continue
		}
		var found []RRSet
		clashing := conflicting(w.Type, true)
		if w.Exposure == apigen.ExposurePublic && w.Name != records.Apex {
			clashing = Types
		}
		for _, typ := range clashing {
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
	p := &pass{r: r, zone: zone, actual: actual, hand: hand, seed: seed, outcomes: map[string]outcome{}, switched: map[string]bool{}}
	for _, w := range plan.Addresses {
		p.put(ctx, w)
	}
	deepest := slices.Clone(plan.CNAMEs)
	slices.SortStableFunc(deepest, func(a, b Want) int {
		return cmp.Or(cmp.Compare(depth(b.Name), depth(a.Name)), cmp.Compare(a.Name, b.Name))
	})
	for _, w := range deepest {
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
				// A type switch this pass did not make (its delete failed): the
				// old record still answers.
				continue
			}
			if targets[name] {
				r.note("target "+name, "zone records: "+name+" is no longer wanted and stays for now, because an owned CNAME pointed at it when this pass began; a later pass deletes it")
				continue
			}
			// "node" and "@" were qits-dns's own records before qits-4989 and were
			// never in dns_given_name; delete them if still in the zone.
			if !given[name] && name != "node" && name != records.Apex {
				zone.report.Kept = append(zone.report.Kept, Change{Name: name, Type: typ, Values: rr.Values, Exposure: rr.Exposure(), TTL: rr.TTL})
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
			if covering && !p.allInPlaceBelow(base, plan) {
				// Anything that may still be what answers below it.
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
		if r.Write {
			r.Log.Info("zone record "+action+"d", args...)
		} else {
			r.Log.Info("zone record would "+action+" (shadow, nothing written)", args...)
		}
	}
	for _, c := range rep.Create {
		say("create", c, "values", c.Values, "exposure", c.Exposure.String())
	}
	for _, c := range rep.Set {
		say("update", c, "values", c.Values, "exposure", c.Exposure.String(), "ttl", c.TTL)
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
	if rep.Kept == nil {
		rep.Kept = []Change{}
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
// zone.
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
			r.Log.Warn("zone record was changed back since this service last changed it: another process writes the zone, unless the plan itself moved back. Turn the other writer off, or set QITS_DNS_ZONE_MODE=shadow here",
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
	// switched are the names whose old record this pass deleted for a type
	// switch: a create that fails there leaves a name with no record.
	switched map[string]bool
}

func (p *pass) put(ctx context.Context, w Want) outcome {
	o := p.write(ctx, w)
	// A name with two types (A and AAAA) is in place only when both are.
	if prev, ok := p.outcomes[w.Name]; !ok || prev != failed {
		p.outcomes[w.Name] = o
	}
	return o
}

func (p *pass) write(ctx context.Context, w Want) outcome {
	there := p.actual[w.Name]
	if p.seed {
		for _, rr := range there {
			if privateRecord(rr, w.Values) {
				p.r.Log.Debug("zone record waits for the full pass: the name holds a private record", "name", w.Name, "type", w.Type, "private", rr.Type)
				return handMade
			}
		}
	}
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
	if len(old) > 0 && (ctx.Err() != nil || p.outcomes[w.Name] == failed) {
		// Never open the gap in a pass that is ending, nor for the AAAA when the
		// delete for the A failed: the old record answers both families.
		return failed
	}
	for _, other := range old {
		if err := p.zone.Delete(ctx, w.Name, other); err != nil {
			p.r.Log.Warn("zone record was not written, retried on the next trigger", "name", w.Name, "type", w.Type, "error", err)
			return failed
		}
		delete(there, other)
		p.switched[w.Name] = true
	}
	if err := p.create(ctx, w); err != nil {
		if p.switched[w.Name] {
			p.r.Log.Error("zone record is missing: the name's old record was deleted to switch its type, and the new one could not be created; retried on the next trigger",
				"name", w.Name, "type", w.Type, "error", err)
			return failed
		}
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

// createAttempts is how often a create in a type switch's gap is tried.
const createAttempts = 4

// create creates w. In the gap of a type switch a failure is tried again at
// once, after RetryPause and then twice as long each time, until ctx ends.
func (p *pass) create(ctx context.Context, w Want) error {
	pause := p.r.RetryPause
	for attempt := 1; ; attempt++ {
		err := p.zone.Create(ctx, w.Name, w.Type, w.Values, w.Exposure)
		if err == nil || !p.switched[w.Name] || attempt == createAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
		pause *= 2
	}
}

func (p *pass) update(ctx context.Context, w Want, existing RRSet) error {
	changed := false
	if w.Exposure != existing.Exposure() {
		labels := map[string]string{}
		for k, v := range existing.Labels {
			labels[k] = v
		}
		labels[OwnerLabel] = w.Exposure.String()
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
}

func (z *recorder) Create(ctx context.Context, name, typ string, values []string, exposure apigen.Exposure) error {
	if z.write {
		if err := z.Records.Create(ctx, name, typ, values, exposure); err != nil {
			return err
		}
	}
	z.report.Create = append(z.report.Create, Change{Name: name, Type: typ, Values: values, Exposure: exposure})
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
	z.report.Delete = append(z.report.Delete, Change{Name: name, Type: typ})
	return nil
}

// set records one changed RRSet: its new values, label and TTL.
func (z *recorder) set(w Want) {
	z.report.Set = append(z.report.Set, Change{Name: w.Name, Type: w.Type, Values: w.Values, Exposure: w.Exposure, TTL: TTL})
}
