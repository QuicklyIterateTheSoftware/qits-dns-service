// Package projection keeps the record model's inputs in the service's own
// database (qits-3256 D5): three durable listeners replay the log from its
// epoch and write idempotent "newest wins" upserts, so an event offered again
// after a crash changes nothing, and Load reads the whole state back.
//
// Every listener decodes into a local struct, never the publisher's type. A
// frame that can never be used (no application, no slug, a slug that is not
// a DNS label) is logged and settled, because a throw would pin the listener
// on it for good.
package projection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/store"
	"qits.wohlben.eu/qits-eventstream-golib"
)

// The durable consumers. A ConsumerID is storage: never rename one.
const (
	DeploymentsConsumer = "dns.deployment-active"
	ProjectsConsumer    = "dns.project-lifecycle"
	TunnelConsumer      = "dns.private-edge-announced"
)

// The event names.
const (
	DeploymentActive     = "DeploymentActive"
	ProjectCreated       = "ProjectCreated"
	ProjectChanged       = "ProjectChanged"
	ProjectDeleted       = "ProjectDeleted"
	PrivateEdgeAnnounced = "PrivateEdgeAnnounced"
)

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Projection writes and reads the projection.
type Projection struct {
	DB  store.DBTX
	Log *slog.Logger
	// Changed, when set, is told after every handled frame that moved a row.
	Changed func()
}

func (p *Projection) q() *store.Queries { return store.New(p.DB) }

func (p *Projection) changed(n int64) {
	if n > 0 && p.Changed != nil {
		p.Changed()
	}
}

// Listeners are the three durable listeners, each replaying from the epoch:
// the projection has no other seed.
func (p *Projection) Listeners() []eventstream.Listener {
	return []eventstream.Listener{
		{ConsumerID: DeploymentsConsumer, Names: []string{DeploymentActive}, ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error { return p.Deployment(ctx, f) }},
		{ConsumerID: ProjectsConsumer, Names: []string{ProjectCreated, ProjectChanged, ProjectDeleted}, ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error { return p.Project(ctx, f) }},
		{ConsumerID: TunnelConsumer, Names: []string{PrivateEdgeAnnounced}, ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error { return p.Tunnel(ctx, f) }},
	}
}

// deploymentActive is the part of DeploymentActive this service reads.
// exposure null reads as public; ingress null as edge.
type deploymentActive struct {
	ApplicationName string            `json:"applicationName"`
	EnvironmentName string            `json:"environmentName"`
	BrowserHost     *string           `json:"browserHost"`
	Endpoints       []json.RawMessage `json:"endpoints"`
	Exposure        *string           `json:"exposure"`
	Ingress         *string           `json:"ingress"`
	PublicName      *bool             `json:"publicName"`
	FinishedAt      *time.Time        `json:"finishedAt"`
}

// Deployment records one DeploymentActive: newest per (environment,
// application) by finishedAt, then event id.
func (p *Projection) Deployment(ctx context.Context, f eventstream.Frame) error {
	var e deploymentActive
	if err := f.Decode(&e); err != nil {
		p.Log.Warn("an unreadable DeploymentActive is settled unhandled", "event", f.ID, "error", err)
		return nil
	}
	if e.ApplicationName == "" || e.EnvironmentName == "" {
		p.Log.Warn("a DeploymentActive without an application or an environment is settled unhandled", "event", f.ID)
		return nil
	}
	at := f.OccurredAt
	if e.FinishedAt != nil {
		at = *e.FinishedAt
	}
	host := pgtype.Text{}
	if e.BrowserHost != nil {
		if h := strings.ToLower(strings.TrimSpace(*e.BrowserHost)); h != "" {
			if label.MatchString(h) {
				host = pgtype.Text{String: h, Valid: true}
			} else {
				p.Log.Warn("a DeploymentActive names a host that is not a DNS label; it gets no name", "event", f.ID, "host", h)
			}
		}
	}
	n, err := p.q().UpsertDeployment(ctx, store.UpsertDeploymentParams{
		Environment: e.EnvironmentName,
		Application: e.ApplicationName,
		Host:        host,
		Exposure:    orDefault(e.Exposure, records.Public),
		Ingress:     orDefault(e.Ingress, "edge"),
		PublicName:  e.PublicName != nil && *e.PublicName,
		// A public_name deployment (qits-public) is a name even with no
		// endpoint: once isolated (qits-3523) no edge routes to it, yet
		// public.qits.<domain> must stay in the zone.
		Routed:     len(e.Endpoints) > 0 || (e.PublicName != nil && *e.PublicName),
		EventID:    f.ID,
		FinishedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
	if err != nil {
		return err
	}
	p.changed(n)
	return nil
}

// project is the part of the project lifecycle events this service reads.
// supportsEnvironments null reads as true: every ProjectCreated published
// before the field existed.
type project struct {
	ProjectID            string `json:"projectId"`
	Slug                 string `json:"slug"`
	SupportsEnvironments *bool  `json:"supportsEnvironments"`
}

// Project records one ProjectCreated, ProjectChanged or ProjectDeleted:
// newest per slug by the frame's time, then event id.
func (p *Projection) Project(ctx context.Context, f eventstream.Frame) error {
	var e project
	if err := f.Decode(&e); err != nil {
		p.Log.Warn("an unreadable project event is settled unhandled", "event", f.ID, "name", f.Name, "error", err)
		return nil
	}
	slug := strings.ToLower(strings.TrimSpace(e.Slug))
	if !label.MatchString(slug) {
		p.Log.Warn("a project event without a slug that is a DNS label is settled unhandled", "event", f.ID, "name", f.Name, "slug", e.Slug)
		return nil
	}
	n, err := p.q().UpsertProject(ctx, store.UpsertProjectParams{
		Slug:                 slug,
		ProjectID:            strings.TrimSpace(e.ProjectID),
		Present:              f.Name != ProjectDeleted,
		SupportsEnvironments: e.SupportsEnvironments == nil || *e.SupportsEnvironments,
		EventID:              f.ID,
		OccurredAt:           pgtype.Timestamptz{Time: f.OccurredAt, Valid: true},
	})
	if err != nil {
		return err
	}
	p.changed(n)
	return nil
}

// announced is the part of PrivateEdgeAnnounced this service reads.
type announced struct {
	Application   string `json:"application"`
	TunnelAddress string `json:"tunnelAddress"`
}

// Tunnel records one PrivateEdgeAnnounced: the newest tunnel address per
// announcing application.
func (p *Projection) Tunnel(ctx context.Context, f eventstream.Frame) error {
	var e announced
	if err := f.Decode(&e); err != nil {
		p.Log.Warn("an unreadable PrivateEdgeAnnounced is settled unhandled", "event", f.ID, "error", err)
		return nil
	}
	a, err := netip.ParseAddr(strings.TrimSpace(e.TunnelAddress))
	if e.Application == "" || err != nil || !a.Is4() {
		p.Log.Warn("a PrivateEdgeAnnounced without an application or an IPv4 tunnel address is settled unhandled", "event", f.ID)
		return nil
	}
	n, err := p.q().UpsertTunnel(ctx, store.UpsertTunnelParams{
		Application:   e.Application,
		TunnelAddress: a.String(),
		EventID:       f.ID,
		OccurredAt:    pgtype.Timestamptz{Time: f.OccurredAt, Valid: true},
	})
	if err != nil {
		return err
	}
	p.changed(n)
	return nil
}

// Snapshot is the whole projection, as Load read it.
type Snapshot struct {
	// Deployments are the routed deployments with a host.
	Deployments []records.Deployment
	// Projects are the present projects: slug to whether it has
	// environments.
	Projects map[string]bool
	Targets  []records.Target
	// Tunnel is the newest announced tunnel address, "" before any.
	Tunnel string
	// ReachedHead is when the listeners last read to the head of the log;
	// zero before they ever did.
	ReachedHead time.Time
}

// Load reads the projection.
func (p *Projection) Load(ctx context.Context) (Snapshot, error) {
	q := p.q()
	s := Snapshot{Projects: map[string]bool{}}
	deployments, err := q.ListDeployments(ctx)
	if err != nil {
		return s, err
	}
	for _, d := range deployments {
		if !d.Routed || !d.Host.Valid || d.Host.String == "" {
			continue
		}
		s.Deployments = append(s.Deployments, records.Deployment{
			Environment: d.Environment, Application: d.Application, Host: d.Host.String,
			Exposure: d.Exposure, Ingress: d.Ingress, PublicName: d.PublicName,
		})
	}
	projects, err := q.ListProjects(ctx)
	if err != nil {
		return s, err
	}
	for _, pr := range projects {
		s.Projects[pr.Slug] = pr.SupportsEnvironments
	}
	targets, err := q.ListTargets(ctx)
	if err != nil {
		return s, err
	}
	for _, t := range targets {
		s.Targets = append(s.Targets, records.Target{Application: t.Application, Environment: t.Environment, Target: t.Target})
	}
	if s.Tunnel, err = q.NewestTunnel(ctx); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return s, err
	}
	head, err := q.ReachedHeadAt(ctx)
	if err != nil {
		return s, err
	}
	if head.Valid {
		s.ReachedHead = head.Time
	}
	return s, nil
}

// MarkReachedHead stores that the listeners read to the head of the log.
func (p *Projection) MarkReachedHead(ctx context.Context, at time.Time) error {
	return p.q().MarkReachedHead(ctx, pgtype.Timestamptz{Time: at, Valid: true})
}

func orDefault(v *string, def string) string {
	if v == nil || strings.TrimSpace(*v) == "" {
		return def
	}
	return strings.ToLower(strings.TrimSpace(*v))
}
