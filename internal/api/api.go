// Package api is the service's REST API under /dns/api (qits-3256 A5): the
// records with their answers and the shadow report. Every call needs an idp
// bearer; qits:system is admitted to all. The target override is gone
// (qits-3261): every private name answers its service.
package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/compare"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// ReadRoles may call the API; qits:system is always admitted.
var ReadRoles = []string{auth.RoleAgent, auth.RoleAdmin}

// Mux is what the routes register on.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Deps are what the handlers use.
type Deps struct {
	Engine *engine.Engine
	// Reconciler gives the zone report.
	Reconciler *zone.Reconciler
	// Comparer gives the comparison with the name sources.
	Comparer *compare.Comparer
	// Middleware checks the bearer and the roles: auth.Validator.Middleware.
	Middleware func(roles ...string) func(http.Handler) http.Handler
	// ZoneMode is shadow or write.
	ZoneMode string
	Log      *slog.Logger
}

// Register registers the API routes on mux.
func Register(mux Mux, d *Deps) {
	read := d.Middleware(ReadRoles...)
	mux.Handle("GET /dns/api/records", read(http.HandlerFunc(d.records)))
	mux.Handle("GET /dns/api/shadow", read(http.HandlerFunc(d.shadow)))
}

// Record is one row of GET /dns/api/records.
type Record struct {
	Name        string  `json:"name"`
	FQDN        string  `json:"fqdn"`
	Exposure    string  `json:"exposure"`
	Environment *string `json:"environment"`
	Application *string `json:"application"`
	Target      string  `json:"target"`
	Source      string  `json:"source"`
	Answers     Answers `json:"answers"`
}

// Answers are a name's answers: in the zone (null while nothing is written
// for it) and in each view, as "A <address>[,...]", "CNAME <name>", or the
// rcode.
type Answers struct {
	Zone    *string `json:"zone"`
	Tunnel  string  `json:"tunnel"`
	Overlay string  `json:"overlay"`
}

func (d *Deps) records(w http.ResponseWriter, r *http.Request) {
	cur := d.Engine.Current()
	if cur == nil {
		http.Error(w, "the projection has not been read yet", http.StatusServiceUnavailable)
		return
	}
	application := strings.TrimSpace(r.URL.Query().Get("application"))
	inZone := map[string][]string{}
	if plan, ok := d.Engine.Plan(); ok {
		for _, want := range plan.Wants() {
			inZone[want.Name] = append(inZone[want.Name], want.Type+" "+strings.Join(want.Values, ","))
		}
	}
	out := []Record{}
	for _, n := range cur.Model.Names {
		if application != "" && n.Application != application {
			continue
		}
		r := Record{Name: n.Name, FQDN: n.FQDN, Exposure: n.Exposure, Environment: nullable(n.Environment),
			Application: nullable(n.Application), Target: n.Target, Source: n.Source,
			Answers: Answers{
				Tunnel:  cur.Ask(responder.Tunnel, n.FQDN, dns.TypeA).String(),
				Overlay: cur.Ask(responder.Overlay, n.FQDN, dns.TypeA).String(),
			}}
		if z, ok := inZone[n.Name]; ok {
			s := strings.Join(z, "; ")
			r.Answers.Zone = &s
		}
		out = append(out, r)
	}
	JSON(w, http.StatusOK, out)
}

// Shadow is GET /dns/api/shadow.
type Shadow struct {
	ZoneMode string   `json:"zoneMode"`
	Zone     ZoneDiff `json:"zone"`
	// At is when the last zone pass ran; null before the first.
	At *time.Time `json:"at"`
	// Names is what would change if the names came from the name sources;
	// null before the first comparison.
	Names *compare.Report `json:"names"`
}

// ZoneDiff is what the last zone pass wrote (write mode) or would write
// (shadow mode).
type ZoneDiff struct {
	Create []zone.Change `json:"create"`
	Set    []zone.Change `json:"set"`
	Delete []zone.Change `json:"delete"`
}

func (d *Deps) shadow(w http.ResponseWriter, _ *http.Request) {
	rep := d.Reconciler.Last()
	s := Shadow{ZoneMode: d.ZoneMode,
		Zone:  ZoneDiff{Create: orEmpty(rep.Create), Set: orEmpty(rep.Set), Delete: orEmpty(rep.Delete)},
		Names: d.Comparer.Last()}
	if !rep.At.IsZero() {
		s.At = &rep.At
	}
	JSON(w, http.StatusOK, s)
}

// JSON writes v as a JSON response with status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func orEmpty(c []zone.Change) []zone.Change {
	if c == nil {
		return []zone.Change{}
	}
	return c
}
