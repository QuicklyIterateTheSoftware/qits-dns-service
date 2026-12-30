package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T) *testkit.Env {
	env := testkit.Start(t, testkit.NewZone())
	ctx := context.Background()
	p := env.Projection
	f := eventstream.Frame{ID: "0", Name: "ProjectCreated", OccurredAt: time.Now(),
		Payload: `{"projectId":"p-qits","slug":"qits","supportsEnvironments":false,"names":[{"application":"src","path":"/names"}]}`}
	if err := errors.Join(p.Project(ctx, f), p.ProjectSources(ctx, f)); err != nil {
		t.Fatal(err)
	}
	if err := p.StoreAttempt(ctx, projection.Attempt{Project: "qits", Source: projection.Source{Application: "src", Path: "/names"}, Asked: time.Now(),
		Names: []records.SourceName{
			{Name: "ci", Exposure: apigen.ExposurePrivate.String(), Service: "dev-qits-ci"},
			{Name: "mirror", Exposure: apigen.ExposurePrivate.String(), Service: "dev-qits-mirror"},
		}, Given: []string{"ci.qits", "mirror.qits"}}); err != nil {
		t.Fatal(err)
	}
	if err := p.MarkReachedHead(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.VIPs["dev-qits-ci"] = "10.231.0.7"
	env.VIPs["dev-qits-mirror"] = "10.231.0.9"
	if err := env.Engine.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	return env
}

func answers(t *testing.T, env *testkit.Env, bearer, fqdn string) (string, string) {
	t.Helper()
	res, body := env.Request(t, "GET", "/dns/api/records", bearer, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	var rows []struct {
		FQDN, Target string
		Answers      struct{ Tunnel, Overlay string }
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.FQDN == fqdn {
			return r.Target, r.Answers.Tunnel
		}
	}
	t.Fatalf("no %s in %s", fqdn, body)
	return "", ""
}

func TestTheRecordsOfOneApplication(t *testing.T) {
	env := start(t)
	agent := env.Idp.Mint(t, "qits:agent")
	names := func(query string) []string {
		res, body := env.Request(t, "GET", "/dns/api/records"+query, agent, "")
		var rows []struct{ FQDN string }
		if err := json.Unmarshal([]byte(body), &rows); err != nil || res.StatusCode != http.StatusOK || rows == nil {
			t.Fatalf("%s: %d %s", query, res.StatusCode, body)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.FQDN)
		}
		return out
	}
	if got := names("?application=qits-ci"); len(got) != 1 || got[0] != "ci.qits.wohlben.eu" {
		t.Error("qits-ci:", got)
	}
	if got := names("?application=nobody"); len(got) != 0 {
		t.Error("nobody:", got)
	}
	if all := names(""); len(all) < 2 || len(names("?application=")) != len(all) {
		t.Error("all:", all)
	}
}

// The target override is gone (qits-3261): its routes answer 404 to anyone,
// an old CLI included, and its table is dropped. Every private name answers
// its service.
func TestTheTargetOverrideIsGone(t *testing.T) {
	env := start(t)
	admin := env.Idp.Mint(t, "qits:admin")
	for _, tc := range []struct{ method, bearer, body string }{
		{"PUT", admin, `{"target":"service","reason":"x"}`},
		{"DELETE", admin, ""},
		{"PUT", "", `{"target":"service","reason":"x"}`},
		{"GET", admin, ""},
	} {
		if res, body := env.Request(t, tc.method, "/dns/api/targets/qits-ci", tc.bearer, tc.body); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s /dns/api/targets/qits-ci (bearer %v): %d %s, want 404", tc.method, tc.bearer != "", res.StatusCode, body)
		}
	}
	var table *string
	if err := env.DB.QueryRow(context.Background(), "select to_regclass('dns_target')::text").Scan(&table); err != nil {
		t.Fatal(err)
	}
	if table != nil {
		t.Errorf("the table %s is still there", *table)
	}
	if target, tunnel := answers(t, env, admin, "ci.qits.wohlben.eu"); target != "service" || tunnel != "A 10.231.0.7" {
		t.Fatal(target, tunnel)
	}
}

func TestTheRolesAreChecked(t *testing.T) {
	env := start(t)
	agent, none := env.Idp.Mint(t, "qits:agent"), env.Idp.Mint(t)
	for _, tc := range []struct {
		method, path, bearer, body string
		want                       int
	}{
		{"GET", "/dns/api/records", "", "", 401},
		{"GET", "/dns/api/records", none, "", 403},
		{"GET", "/dns/api/records", agent, "", 200},
		{"GET", "/dns/api/shadow", agent, "", 200},
	} {
		if res, got := env.Request(t, tc.method, tc.path, tc.bearer, tc.body); res.StatusCode != tc.want {
			t.Errorf("%s %s: %d %s, want %d", tc.method, tc.path, res.StatusCode, got, tc.want)
		}
	}
}

// The edges are gone (qits-3261): the shadow report has no comparison with
// them.
func TestNoEdgeComparison(t *testing.T) {
	env := start(t)
	system := env.Idp.Mint(t, "qits:system")
	res, body := env.Request(t, "GET", "/dns/api/shadow", system, "")
	if res.StatusCode != http.StatusOK {
		t.Fatal(res.StatusCode, body)
	}
	var shadow map[string]any
	if err := json.Unmarshal([]byte(body), &shadow); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"answers", "answersAt"} {
		if _, ok := shadow[key]; ok {
			t.Errorf("the shadow report still has %q: %s", key, body)
		}
	}
	if target, tunnel := answers(t, env, system, "ci.qits.wohlben.eu"); target != "service" || tunnel != "A 10.231.0.7" {
		t.Fatal(target, tunnel)
	}
}

// Before the projection has been read once, the records are away, and the answer says so in text.
func TestTheRecordsBeforeTheFirstRead(t *testing.T) {
	d := &api.Deps{Engine: &engine.Engine{}, Middleware: func(...string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return next }
	}}
	mux := http.NewServeMux()
	api.Register(mux, d)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dns/api/records", nil))
	if w.Code != http.StatusServiceUnavailable || w.Body.String() != "the projection has not been read yet\n" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("%d %q %v", w.Code, w.Body, w.Header())
	}
}
