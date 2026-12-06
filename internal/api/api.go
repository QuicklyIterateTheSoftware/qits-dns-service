// Package api is the service's REST API under /dns/api (qits-3256 A5): the
// records with their answers, the shadow report, and the break-glass target
// override. Every call needs an idp bearer; qits:system is admitted to all.
package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/store"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The roles of the two kinds of call; qits:system is always admitted.
var (
	ReadRoles  = []string{auth.RoleAgent, auth.RoleAdmin}
	WriteRoles = []string{auth.RoleAdmin}
)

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
	DB         store.DBTX
	// Middleware checks the bearer and the roles: auth.Validator.Middleware.
	Middleware func(roles ...string) func(http.Handler) http.Handler
	// ZoneMode is shadow or write.
	ZoneMode string
	Log      *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Register registers the API routes on mux.
func Register(mux Mux, d *Deps) {
	read, write := d.Middleware(ReadRoles...), d.Middleware(WriteRoles...)
	mux.Handle("GET /dns/api/records", read(http.HandlerFunc(d.records)))
	mux.Handle("GET /dns/api/shadow", read(http.HandlerFunc(d.shadow)))
	mux.Handle("PUT /dns/api/targets/{application}", write(http.HandlerFunc(d.putTarget)))
	mux.Handle("DELETE /dns/api/targets/{application}", write(http.HandlerFunc(d.deleteTarget)))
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

func (d *Deps) records(w http.ResponseWriter, _ *http.Request) {
	cur := d.Engine.Current()
	if cur == nil {
		http.Error(w, "the projection has not been read yet", http.StatusServiceUnavailable)
		return
	}
	inZone := map[string][]string{}
	if plan, ok := d.Engine.Plan(); ok {
		for _, want := range plan.Wants() {
			inZone[want.Name] = append(inZone[want.Name], want.Type+" "+strings.Join(want.Values, ","))
		}
	}
	out := []Record{}
	for _, n := range cur.Model.Names {
		r := Record{Name: n.Name, FQDN: n.FQDN, Exposure: n.Exposure, Environment: nullable(n.Environment),
			Application: nullable(n.Application), Target: n.Target, Source: n.Source,
			Answers: Answers{
				Tunnel:  describe(cur.Ask(responder.Tunnel, n.FQDN, dns.TypeA)),
				Overlay: describe(cur.Ask(responder.Overlay, n.FQDN, dns.TypeA)),
			}}
		if z, ok := inZone[n.Name]; ok {
			s := strings.Join(z, "; ")
			r.Answers.Zone = &s
		}
		out = append(out, r)
	}
	JSON(w, http.StatusOK, out)
}

func describe(a responder.Answer) string {
	if a.Forward {
		return "forwarded"
	}
	if a.Rcode != dns.RcodeSuccess {
		return dns.RcodeToString[a.Rcode]
	}
	if len(a.A) == 0 {
		return "NOERROR"
	}
	var s []string
	for _, ip := range a.A {
		s = append(s, ip.String())
	}
	return "A " + strings.Join(s, ",")
}

// Shadow is GET /dns/api/shadow.
type Shadow struct {
	ZoneMode string               `json:"zoneMode"`
	Zone     ZoneDiff             `json:"zone"`
	Answers  []responder.Mismatch `json:"answers"`
	// At is when the last zone pass ran; null before the first.
	At *time.Time `json:"at"`
	// AnswersAt is when the answers were last compared; null before.
	AnswersAt *time.Time `json:"answersAt"`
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
	answers, answersAt := d.Engine.Answers()
	if answers == nil {
		answers = []responder.Mismatch{}
	}
	s := Shadow{ZoneMode: d.ZoneMode, Answers: answers,
		Zone: ZoneDiff{Create: orEmpty(rep.Create), Set: orEmpty(rep.Set), Delete: orEmpty(rep.Delete)}}
	if !rep.At.IsZero() {
		s.At = &rep.At
	}
	if !answersAt.IsZero() {
		s.AnswersAt = &answersAt
	}
	JSON(w, http.StatusOK, s)
}

var application = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

// TargetRequest is the body of PUT /dns/api/targets/{application}.
type TargetRequest struct {
	Environment string `json:"environment"`
	Target      string `json:"target"`
	Reason      string `json:"reason"`
}

func (d *Deps) putTarget(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("application")
	if !application.MatchString(app) {
		http.Error(w, "the application is not an application name", http.StatusBadRequest)
		return
	}
	var req TargetRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "the body is not a target request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Target != records.TargetEdge && req.Target != records.TargetService {
		http.Error(w, `target must be "edge" or "service"`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		http.Error(w, "a reason is required", http.StatusBadRequest)
		return
	}
	who := ""
	if c := auth.ClaimsFrom(r.Context()); c != nil {
		who = c.Subject
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	err := store.New(d.DB).PutTarget(r.Context(), store.PutTargetParams{
		Application: app, Environment: strings.TrimSpace(req.Environment), Target: req.Target,
		Reason: strings.TrimSpace(req.Reason), SetBy: who, SetAt: pgtype.Timestamptz{Time: now().UTC(), Valid: true},
	})
	if err != nil {
		d.fail(w, "storing a target", err)
		return
	}
	d.Log.Info("target override set", "application", app, "environment", req.Environment, "target", req.Target, "reason", req.Reason, "by", who)
	d.Engine.Poke()
	w.WriteHeader(http.StatusNoContent)
}

func (d *Deps) deleteTarget(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("application")
	if !application.MatchString(app) {
		http.Error(w, "the application is not an application name", http.StatusBadRequest)
		return
	}
	env := strings.TrimSpace(r.URL.Query().Get("environment"))
	if err := store.New(d.DB).DeleteTarget(r.Context(), store.DeleteTargetParams{Application: app, Environment: env}); err != nil {
		d.fail(w, "clearing a target", err)
		return
	}
	d.Log.Info("target override cleared", "application", app, "environment", env)
	d.Engine.Poke()
	w.WriteHeader(http.StatusNoContent)
}

func (d *Deps) fail(w http.ResponseWriter, what string, err error) {
	d.Log.Error(what+" failed", "error", err)
	w.WriteHeader(http.StatusInternalServerError)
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
