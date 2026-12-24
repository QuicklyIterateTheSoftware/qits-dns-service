package contracts_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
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

const deployerPath = "/deployments/api/names"

// estate is a small platform: the qits project, whose name source gives its
// own domain, two private services and three public names. The
// projection has read to the head of the log, both private services have VIPs,
// and a zone pass has run against a zone that still holds a name the source
// gave before, and qits-public's host as a private A.
func (s *states) estate() {
	ctx := context.Background()
	s.project(`[{"application":"qits-deployments-goservice","path":"` + deployerPath + `"}]`)
	s.attempt("qits-deployments-goservice", deployerPath, []records.SourceName{
		{Name: "@", Exposure: apigen.ExposurePublic.String(), CNAME: "node.wohlben.eu"},
		{Name: "ci", Exposure: apigen.ExposurePrivate.String(), Service: "dev-qits-ci"},
		{Name: "mirror", Exposure: apigen.ExposurePrivate.String(), Service: "dev-qits-mirror"},
		{Name: "public", Exposure: apigen.ExposurePublic.String(), CNAME: "node.wohlben.eu"},
		{Name: "idp", Exposure: apigen.ExposurePublic.String(), CNAME: "node.wohlben.eu"},
		{Name: "registry", Exposure: apigen.ExposurePublic.String(), CNAME: "node.wohlben.eu"},
	}, nil, "qits", "ci.qits", "idp.qits", "mirror.qits", "public.qits", "registry.qits", "retired.qits")
	s.env.VIPs["dev-qits-ci"] = "10.231.0.3"
	s.env.VIPs["dev-qits-mirror"] = "10.231.0.9"
	s.zone.Put("node", "A", apigen.ExposurePublic, "46.224.171.33")
	s.zone.Put("retired.qits", "A", apigen.ExposurePrivate, "100.96.0.1")
	s.zone.Put("public.qits", "A", apigen.ExposurePrivate, "100.96.0.1")
	s.serve(ctx)
}

// findings is a platform with two name sources: the second is away, and its
// last list has a name of the first one and one it may not give. A later
// event says that the project has no source, which is not followed. The zone
// holds a record of the bootstrap that no source ever gave.
func (s *states) findings() {
	s.project(`[{"application":"qits-deployments-goservice","path":"` + deployerPath + `"},{"application":"qits-nodes","path":"/nodes/api/names"}]`)
	s.attempt("qits-deployments-goservice", deployerPath, []records.SourceName{{Name: "ci", Exposure: apigen.ExposurePrivate.String(), Service: "dev-qits-ci"}}, nil, "ci.qits")
	s.attempt("qits-nodes", "/nodes/api/names", []records.SourceName{
		{Name: "ci", Exposure: apigen.ExposurePrivate.String(), Addresses: []string{"10.0.0.1"}},
		{Name: "box", Exposure: apigen.ExposurePrivate.String(), Addresses: []string{"10.0.0.2"}},
		{Name: "_acme-challenge", Exposure: apigen.ExposurePublic.String(), CNAME: "elsewhere.example.org"},
	}, nil, "ci.qits", "box.qits")
	s.attempt("qits-nodes", "/nodes/api/names", nil, errors.New("HTTP 503 unavailable"))
	s.env.VIPs["dev-qits-ci"] = "10.231.0.3"
	if err := s.env.Projection.ProjectSources(context.Background(), eventstream.Frame{ID: "00000000-0000-7000-8000-000000000002", Name: "ProjectChanged",
		OccurredAt: at.Add(time.Minute), Payload: `{"projectId":"p-qits","slug":"qits","names":[]}`}); err != nil {
		s.t.Fatal(err)
	}
	s.zone.Put("registry.qits", "CNAME", apigen.ExposurePublic, "node.wohlben.eu.")
	s.serve(context.Background())
}

var at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// project is the qits project, which lists sources.
func (s *states) project(sources string) {
	f := eventstream.Frame{ID: "00000000-0000-7000-8000-000000000001", Name: "ProjectCreated", OccurredAt: at,
		Payload: `{"projectId":"p-qits","slug":"qits","supportsEnvironments":false,"names":` + sources + `}`}
	for _, handle := range []func(context.Context, eventstream.Frame) error{s.env.Projection.Project, s.env.Projection.ProjectSources} {
		if err := handle(context.Background(), f); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *states) attempt(application, path string, list []records.SourceName, failure error, given ...string) {
	asked := at
	if failure != nil {
		asked = at.Add(time.Minute)
	}
	if err := s.env.Projection.StoreAttempt(context.Background(), projection.Attempt{Project: "qits",
		Source: projection.Source{Application: application, Path: path}, Asked: asked, Names: list, Given: given, Err: failure}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) serve(ctx context.Context) {
	if err := s.env.Projection.MarkReachedHead(ctx, at); err != nil {
		s.t.Fatal(err)
	}
	if err := s.env.Engine.Reload(ctx); err != nil {
		s.t.Fatal(err)
	}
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
		"a platform with a name source that is away": func() params {
			s.findings()
			return params{}
		},
		"the names of one application": func() params {
			s.estate()
			return params{"application": "qits-ci"}
		},
	}
}
