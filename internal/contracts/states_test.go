package contracts_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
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
// project, a public host, two private hosts and qits-public with
// public_name. The projection has read to the head of the log, both private
// services have VIPs, and a zone pass has run against a zone that still
// holds a retired name and qits-public's host as a private A, as the retired
// edges wrote it.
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
	}
	p := s.env.Projection
	for _, f := range frames {
		var err error
		if f.Name == "ProjectCreated" {
			err = p.Project(ctx, f)
		} else {
			err = p.Deployment(ctx, f)
		}
		if err != nil {
			s.t.Fatal(err)
		}
	}
	if err := p.MarkReachedHead(ctx, at); err != nil {
		s.t.Fatal(err)
	}
	s.env.VIPs["dev-qits-ci"] = "10.231.0.3"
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

// sources lets the qits project list two name sources beside the estate: the
// deployer, whose list lacks mirror and has a name of its own, and one that
// never answered.
func (s *states) sources() {
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := s.env.Projection
	if err := p.ProjectSources(ctx, eventstream.Frame{ID: "00000000-0000-7000-8000-000000000007", Name: "ProjectChanged", OccurredAt: at,
		Payload: `{"projectId":"p-qits","slug":"qits","names":[{"application":"qits-deployments-goservice","path":"/deployments/api/names"},{"application":"qits-nodes","path":"/nodes/api/names"}]}`}); err != nil {
		s.t.Fatal(err)
	}
	list := []records.SourceName{
		{Name: "@", Exposure: "public", CNAME: "node.wohlben.eu"},
		{Name: "ci", Exposure: "private", Service: "dev-qits-ci"},
		{Name: "docs", Exposure: "private", Service: "dev-qits-ci"},
		{Name: "_acme-challenge", Exposure: "public", CNAME: "elsewhere.example.org"},
	}
	for _, a := range []projection.Attempt{
		{Project: "qits", Source: projection.Source{Application: "qits-deployments-goservice", Path: "/deployments/api/names"}, Asked: at, Names: list, Given: []string{"qits", "ci.qits", "docs.qits"}},
		{Project: "qits", Source: projection.Source{Application: "qits-nodes", Path: "/nodes/api/names"}, Asked: at, Err: errors.New("HTTP 503 unavailable")},
	} {
		if err := p.StoreAttempt(ctx, a); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := s.env.Comparer.Pass(ctx); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) handlers() map[string]func() params {
	return map[string]func() params{
		"a platform with public and private names": func() params {
			s.estate()
			return params{}
		},
		"a platform whose names are compared with the name sources": func() params {
			s.estate()
			s.sources()
			return params{}
		},
		"the names of one application": func() params {
			s.estate()
			return params{"application": "qits-ci"}
		},
	}
}
