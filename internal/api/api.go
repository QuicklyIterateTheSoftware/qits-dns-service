// Package api is the service's REST API under /dns/api (qits-3256 A5): the
// records with their answers and the shadow report. Every call needs an idp
// bearer; qits:system is admitted to all. The target override is gone
// (qits-3261): every private name answers its service.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/miekg/dns"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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
	// Middleware checks the bearer and the roles: auth.Validator.Middleware.
	Middleware func(roles ...string) func(http.Handler) http.Handler
	// ZoneMode is shadow or write.
	ZoneMode string
	Log      *slog.Logger
}

// Register registers the operations of docs/openapi.yml on mux.
func Register(mux Mux, d *Deps) {
	gate := apicall.Roles(d.Middleware, map[apicall.Operation][]string{
		apigen.OpListRecords: ReadRoles,
		apigen.OpGetShadow:   ReadRoles,
	})
	apigen.RegisterDefault(mux, d, func(op apicall.Operation, next http.Handler) http.Handler {
		if op == apigen.OpListRecords {
			next = d.onceRead(next)
		}
		return gate(op, next)
	}, d.failed)
}

// onceRead answers 503 itself, in plain text, until the projection has been read once.
func (d *Deps) onceRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.Engine.Current() == nil {
			http.Error(w, "the projection has not been read yet", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// failed is the body of a 500: a value that docs/openapi.yml does not have.
func (d *Deps) failed(r *http.Request, err error) any {
	d.Log.ErrorContext(r.Context(), "request failed", "route", r.Pattern, "error", err)
	return map[string]string{"message": "internal server error"}
}

// ListRecords is every name with its answers.
func (d *Deps) ListRecords(_ context.Context, call apigen.ListRecordsCall) (none apigen.ListRecordsAnswer, _ error) {
	cur := d.Engine.Current()
	application := strings.TrimSpace(call.Application())
	inZone := map[string][]string{}
	if plan, ok := d.Engine.Plan(); ok {
		for _, want := range plan.Wants() {
			inZone[want.Name] = append(inZone[want.Name], want.Type+" "+strings.Join(want.Values, ","))
		}
	}
	out := []apigen.Record{}
	for _, n := range cur.Model.Names {
		if application != "" && n.Application != application {
			continue
		}
		exposure, err1 := apigen.ParseExposure(n.Exposure)
		target, err2 := apigen.ParseRecordTarget(n.Target)
		source, err3 := apigen.ParseRecordSource(n.Source)
		if err := errors.Join(err1, err2, err3); err != nil {
			return none, fmt.Errorf("the name %s: %w", n.Name, err)
		}
		r := apigen.Record{Name: n.Name, Fqdn: n.FQDN, Exposure: exposure, Environment: nullable(n.Environment),
			Application: nullable(n.Application), Target: target, Source: source,
			Answers: apigen.Answers{
				Tunnel:  cur.Ask(responder.Tunnel, n.FQDN, dns.TypeA).String(),
				Overlay: cur.Ask(responder.Overlay, n.FQDN, dns.TypeA).String(),
				Zone:    nil,
			}}
		if z, ok := inZone[n.Name]; ok {
			s := strings.Join(z, "; ")
			r.Answers.Zone = &s
		}
		out = append(out, r)
	}
	return apigen.ListRecords200(out), nil
}

// GetShadow is the zone diff of the last pass, and how the name sources do.
func (d *Deps) GetShadow(context.Context, apigen.GetShadowCall) (none apigen.GetShadowAnswer, err error) {
	rep := d.Reconciler.Last()
	var s apigen.Shadow
	if s.ZoneMode, err = apigen.ParseShadowZoneMode(d.ZoneMode); err != nil {
		return none, err
	}
	for _, part := range []struct {
		to   *[]apigen.Change
		from []zone.Change
	}{{&s.Zone.Create, rep.Create}, {&s.Zone.Set, rep.Set}, {&s.Zone.Delete, rep.Delete}, {&s.Zone.Kept, rep.Kept}} {
		if *part.to, err = changes(part.from); err != nil {
			return none, err
		}
	}
	if !rep.At.IsZero() {
		s.At = &rep.At
	}
	if s.Names, err = nameSources(d.Engine.Sources()); err != nil {
		return none, err
	}
	return apigen.GetShadow200(s), nil
}

func changes(in []zone.Change) ([]apigen.Change, error) {
	out := make([]apigen.Change, 0, len(in))
	for _, c := range in {
		kind, err := apigen.ParseChangeType(c.Type)
		dto := apigen.Change{Name: c.Name, Type: kind, Values: c.Values}
		if err == nil && c.Exposure != "" {
			dto.Exposure, err = apigen.ParseExposure(c.Exposure)
		}
		if err != nil {
			return nil, fmt.Errorf("the record %s: %w", c.Name, err)
		}
		if c.TTL != 0 {
			ttl := int64(c.TTL)
			dto.TTL = &ttl
		}
		out = append(out, dto)
	}
	return out, nil
}

// nameSources is null before the sources were loaded once.
func nameSources(in *engine.Sources) (*apigen.NameSources, error) {
	if in == nil {
		return nil, nil
	}
	out := &apigen.NameSources{Projects: make([]apigen.NameSourceProject, 0, len(in.Projects)), Refused: findings(in.Refused), Clashes: findings(in.Clashes)}
	for _, p := range in.Projects {
		dto := apigen.NameSourceProject{Project: p.Project, Known: p.Known,
			Sources: make([]apigen.NameSourceProjectSourcesItem, 0, len(p.Sources)), Ignored: make([]apigen.NameSourceProjectIgnoredItem, 0, len(p.Ignored))}
		for _, s := range p.Sources {
			source := apigen.NameSourceProjectSourcesItem{Application: s.Application, Path: s.Path, Listed: s.Listed, ReadAt: s.ReadAt, TriedAt: s.TriedAt, Error: s.Error, Names: nil}
			if s.Names != nil {
				n := int64(*s.Names)
				source.Names = &n
			}
			dto.Sources = append(dto.Sources, source)
		}
		for _, i := range p.Ignored {
			statement, err := apigen.ParseNameSourceProjectIgnoredItemStatement(i.Statement)
			if err != nil {
				return nil, fmt.Errorf("the project %s: %w", p.Project, err)
			}
			dto.Ignored = append(dto.Ignored, apigen.NameSourceProjectIgnoredItem{Statement: statement, At: i.At})
		}
		out.Projects = append(out.Projects, dto)
	}
	return out, nil
}

func findings(in []records.Finding) []apigen.Finding {
	out := make([]apigen.Finding, 0, len(in))
	for _, f := range in {
		out = append(out, apigen.Finding(f))
	}
	return out
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
