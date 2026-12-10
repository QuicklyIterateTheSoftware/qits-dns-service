package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T) *testkit.Env {
	env := testkit.Start(t, testkit.NewZone())
	ctx := context.Background()
	p := env.Projection
	if err := p.Project(ctx, eventstream.Frame{ID: "0", Name: "ProjectCreated", OccurredAt: time.Now(),
		Payload: `{"projectId":"p-qits","slug":"qits","supportsEnvironments":false}`}); err != nil {
		t.Fatal(err)
	}
	if err := p.Deployment(ctx, eventstream.Frame{ID: "1", Name: "DeploymentActive", OccurredAt: time.Now(),
		Payload: `{"applicationName":"qits-ci","environmentName":"dev","browserHost":"ci","exposure":"private","finishedAt":"2026-01-01T00:00:00Z","endpoints":[{"path":"/ci"}]}`}); err != nil {
		t.Fatal(err)
	}
	if err := p.MarkReachedHead(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.VIPs["dev-qits-ci"] = "10.231.0.7"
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

// The target routes stay for the CLI (qits-3261), but a stored override
// changes no answer: every private name answers its service.
func TestATargetSetThroughTheAPIChangesNoAnswer(t *testing.T) {
	env := start(t)
	admin := env.Idp.Mint(t, "qits:admin")
	check := func(when string) {
		t.Helper()
		if target, tunnel := answers(t, env, admin, "ci.qits.wohlben.eu"); target != "service" || tunnel != "A 10.231.0.7" {
			t.Fatal(when, target, tunnel)
		}
	}
	check("before")
	res, body := env.Request(t, "PUT", "/dns/api/targets/qits-ci", admin, `{"target":"service","reason":"the edge is down"}`)
	if res.StatusCode != http.StatusNoContent {
		t.Fatal(res.StatusCode, body)
	}
	if err := env.Engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("with an override")
	res, _ = env.Request(t, "DELETE", "/dns/api/targets/qits-ci", admin, "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatal(res.StatusCode)
	}
	_ = env.Engine.Reload(context.Background())
	check("after")
}

func TestTheRolesAreChecked(t *testing.T) {
	env := start(t)
	agent, system, none := env.Idp.Mint(t, "qits:agent"), env.Idp.Mint(t, "qits:system"), env.Idp.Mint(t)
	body := `{"target":"service","reason":"x"}`
	for _, tc := range []struct {
		method, path, bearer, body string
		want                       int
	}{
		{"GET", "/dns/api/records", "", "", 401},
		{"GET", "/dns/api/records", none, "", 403},
		{"GET", "/dns/api/records", agent, "", 200},
		{"GET", "/dns/api/shadow", agent, "", 200},
		{"PUT", "/dns/api/targets/qits-ci", agent, body, 403},
		{"DELETE", "/dns/api/targets/qits-ci", agent, "", 403},
		{"PUT", "/dns/api/targets/qits-ci", system, body, 204},
		{"PUT", "/dns/api/targets/qits-ci", system, `{"target":"elsewhere","reason":"x"}`, 400},
		{"PUT", "/dns/api/targets/qits-ci", system, `{"target":"edge"}`, 400},
		{"PUT", "/dns/api/targets/Not_An_App", system, body, 400},
	} {
		if res, got := env.Request(t, tc.method, tc.path, tc.bearer, tc.body); res.StatusCode != tc.want {
			t.Errorf("%s %s: %d %s, want %d", tc.method, tc.path, res.StatusCode, got, tc.want)
		}
	}
}

// The edges are gone (qits-3261): a target "edge" is refused, and the
// shadow report has no comparison with them.
func TestNoEdgeTargetAndNoEdgeComparison(t *testing.T) {
	env := start(t)
	system := env.Idp.Mint(t, "qits:system")
	if res, body := env.Request(t, "PUT", "/dns/api/targets/qits-ci", system, `{"target":"edge","reason":"x"}`); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("target edge: %d %s", res.StatusCode, body)
	}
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
