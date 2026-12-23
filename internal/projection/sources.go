package projection

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/store"
	"qits.wohlben.eu/qits-eventstream-golib"
)

// Source is one name source of a project, as its wrapper states it.
type Source struct {
	Application string `json:"application"`
	Path        string `json:"path"`
}

// maxSources is how many sources of one project count.
const maxSources = 16

// sourcePath is an absolute path of printable ASCII.
var sourcePath = regexp.MustCompile(`^/([!-.0-~][!-~]{0,511})?$`)

// ProjectSources records the name sources a ProjectCreated or ProjectChanged
// carries, newest per slug. An event that does not carry them (null, or
// older than the field) says nothing: the last known ones stay.
func (p *Projection) ProjectSources(ctx context.Context, f eventstream.Frame) error {
	var e struct {
		ProjectID string    `json:"projectId"`
		Slug      string    `json:"slug"`
		Names     *[]Source `json:"names"`
	}
	if err := f.Decode(&e); err != nil {
		p.Log.Warn("a project event's name sources are unreadable; the last known ones stay", "event", f.ID, "name", f.Name, "error", err)
		return nil
	}
	slug := strings.ToLower(strings.TrimSpace(e.Slug))
	if e.Names == nil || !label.MatchString(slug) {
		return nil
	}
	if len(*e.Names) > maxSources {
		p.Log.Warn("a project lists more name sources than are read; the rest is ignored", "project", slug, "sources", len(*e.Names), "read", maxSources)
		*e.Names = (*e.Names)[:maxSources]
	}
	for i, n := range *e.Names {
		if !label.MatchString(n.Application) || !sourcePath.MatchString(n.Path) || slices.Contains((*e.Names)[:i], n) {
			p.Log.Warn("a project event states an unusable name source; the last known ones stay", "event", f.ID, "project", slug, "application", n.Application, "path", n.Path)
			return nil
		}
	}
	raw, err := json.Marshal(*e.Names)
	if err != nil {
		return err
	}
	n, err := p.q().UpsertProjectSources(ctx, store.UpsertProjectSourcesParams{
		Slug: slug, ProjectID: strings.TrimSpace(e.ProjectID), Sources: raw, EventID: f.ID,
		OccurredAt: pgtype.Timestamptz{Time: f.OccurredAt, Valid: true},
	})
	if err != nil {
		return err
	}
	p.changed(n)
	return nil
}

// ProjectNames are one present project's sources, each with its last list.
type ProjectNames struct {
	Project string
	// Known is false while no event said which sources the project has.
	Known   bool
	Sources []SourceState
}

// SourceState is one source and what is stored of it.
type SourceState struct {
	Source
	// Names is the last valid list; nil before the first.
	Names []records.SourceName
	// ReadAt is when that list was asked for, TriedAt when the source was
	// last asked at all; zero before the first.
	ReadAt, TriedAt time.Time
	// Error is why the last attempt gave no list; "" when it gave one.
	Error string
}

// Sources are the present projects' name sources, in the wrapper's order.
func (p *Projection) Sources(ctx context.Context) ([]ProjectNames, error) {
	rows, err := p.q().ListProjectSources(ctx)
	if err != nil {
		return nil, err
	}
	lists, err := p.q().ListSourceLists(ctx)
	if err != nil {
		return nil, err
	}
	stored := map[string]store.DnsSourceList{}
	for _, l := range lists {
		stored[l.Project+" "+l.Application+" "+l.Path] = l
	}
	var out []ProjectNames
	for _, r := range rows {
		pn := ProjectNames{Project: r.Slug, Known: r.Sources != nil}
		var sources []Source
		if pn.Known {
			if err := json.Unmarshal(r.Sources, &sources); err != nil {
				return nil, err
			}
		}
		for _, s := range sources {
			state := SourceState{Source: s}
			if l, ok := stored[r.Slug+" "+s.Application+" "+s.Path]; ok {
				state.TriedAt, state.Error = l.TriedAt.Time, l.Error
				if l.Names != nil {
					state.ReadAt = l.AskedAt.Time
					if err := json.Unmarshal(l.Names, &state.Names); err != nil {
						return nil, err
					}
				}
			}
			pn.Sources = append(pn.Sources, state)
		}
		out = append(out, pn)
	}
	return out, nil
}

// Lists are the lists to build the model from.
func Lists(projects []ProjectNames) []records.ProjectSources {
	var out []records.ProjectSources
	for _, p := range projects {
		ps := records.ProjectSources{Project: p.Project}
		for _, s := range p.Sources {
			ps.Lists = append(ps.Lists, records.SourceList{Application: s.Application, Path: s.Path, Names: s.Names})
		}
		out = append(out, ps)
	}
	return out
}

// Attempt is what asking one source came to.
type Attempt struct {
	Project string
	Source  Source
	Asked   time.Time
	Names   []records.SourceName
	// Given are Names relative to the zone, without the refused ones.
	Given []string
	// Err, when set, is why there is no list.
	Err error
}

// StoreAttempt stores a valid list and the names it gives, or that there was
// none, which leaves the last list as it is.
func (p *Projection) StoreAttempt(ctx context.Context, a Attempt) error {
	at := pgtype.Timestamptz{Time: a.Asked, Valid: true}
	if a.Err != nil {
		return p.q().StoreSourceFailure(ctx, store.StoreSourceFailureParams{Project: a.Project,
			Application: a.Source.Application, Path: a.Source.Path, TriedAt: at, Error: strings.ToValidUTF8(strings.ReplaceAll(a.Err.Error(), "\x00", ""), "")})
	}
	names := a.Names
	if names == nil {
		names = []records.SourceName{}
	}
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	given := a.Given
	if given == nil {
		given = []string{}
	}
	return p.q().StoreSourceList(ctx, store.StoreSourceListParams{Project: a.Project,
		Application: a.Source.Application, Path: a.Source.Path, Names: raw, AskedAt: at, Given: given})
}
