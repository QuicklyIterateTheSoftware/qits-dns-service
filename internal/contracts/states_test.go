package contracts_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

type params = map[string]any

type states struct {
	t    *testing.T
	env  *testkit.Env
	zone *testkit.MemoryZone
}

func (s *states) reset() {
	s.env.Reset(s.t)
	clear(s.zone.RRSets)
}

// estate replays a small platform into the projection: the env-less qits
// project, a public host, a private host behind the edge, a private host
// with ingress: direct, qits-public with public_name, and the private edge's
// tunnel address. The projection has read to the head of the log, the edges
// and the direct service have VIPs, and a zone pass has run against a zone
// that still holds a retired name and qits-public's host as the edge writes
// it (a private A), which the report marks expected.
func (s *states) estate() {
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	frames := []eventstream.Frame{
		{ID: "00000000-0000-7000-8000-000000000001", Name: "ProjectCreated", OccurredAt: at,
			Payload: `{"projectId":"p-qits","slug":"qits","supportsEnvironments":false}`},
		{ID: "00000000-0000-7000-8000-000000000002", Name: "DeploymentActive", OccurredAt: at,
			Payload: `{"applicationName":"qits-landing","environmentName":"dev","browserHost":"landing","finishedAt":"2026-01-01T00:00:00Z","endpoints":[{"path":"/"}]}`},
		{ID: "00000000-0000-7000-8000-000000000003", Name: "DeploymentActive", OccurredAt: at,
			Payload: `{"applicationName":"qits-ci","environmentName":"dev","browserHost":"ci","exposure":"private","finishedAt":"2026-01-01T00:00:00Z","endpoints":[{"path":"/ci"}]}`},
		{ID: "00000000-0000-7000-8000-000000000004", Name: "DeploymentActive", OccurredAt: at,
			Payload: `{"applicationName":"qits-mirror","environmentName":"dev","browserHost":"mirror","exposure":"private","ingress":"direct","finishedAt":"2026-01-01T00:00:00Z","endpoints":[{"path":"/mirror"}]}`},
		{ID: "00000000-0000-7000-8000-000000000006", Name: "DeploymentActive", OccurredAt: at,
			Payload: `{"applicationName":"qits-public","environmentName":"dev","browserHost":"public","exposure":"private","publicName":true,"finishedAt":"2026-01-01T00:00:00Z","endpoints":[{"path":"/public"}]}`},
		{ID: "00000000-0000-7000-8000-000000000005", Name: "PrivateEdgeAnnounced", OccurredAt: at,
			Payload: `{"application":"qits-edge-private","tunnelAddress":"100.96.0.1"}`},
	}
	p := s.env.Projection
	for _, f := range frames {
		var err error
		switch f.Name {
		case "ProjectCreated":
			err = p.Project(ctx, f)
		case "DeploymentActive":
			err = p.Deployment(ctx, f)
		default:
			err = p.Tunnel(ctx, f)
		}
		if err != nil {
			s.t.Fatal(err)
		}
	}
	if err := p.MarkReachedHead(ctx, at); err != nil {
		s.t.Fatal(err)
	}
	s.env.VIPs["dev-qits-edge-overlay"] = "10.231.0.2"
	s.env.VIPs["dev-qits-mirror"] = "10.231.0.9"
	if err := s.env.Engine.Reload(ctx); err != nil {
		s.t.Fatal(err)
	}
	s.zone.Put("node", "A", "public", "46.224.171.33")
	s.zone.Put("retired.qits", "A", "private", "100.96.0.1")
	s.zone.Put("public.qits", "A", "private", "100.96.0.1")
	if err := s.env.Reconciler.Pass(ctx); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) handlers() map[string]func() params {
	return map[string]func() params{
		"a platform with public and private names": func() params {
			s.estate()
			return params{}
		},
		"an application with a private host": func() params {
			s.estate()
			return params{"application": "qits-ci"}
		},
	}
}
