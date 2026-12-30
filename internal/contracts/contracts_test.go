// Package contracts_test holds this service's contracts to the platform's
// contract tooling (qits-integrations-golib contracts): the golden masters
// of its API, the OpenAPI document, its own consumer pacts and the call
// guard. This service declares; the library does the work.
package contracts_test

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/certificate"
	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

func start(t *testing.T) (*testkit.Env, *states, func(*http.Request)) {
	z := testkit.NewZone()
	env := testkit.Start(t, z)
	bearer := env.Idp.Mint(t, "qits:admin")
	return env, &states{t: t, env: env, zone: z}, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+bearer) }
}

// TestGoldenMasters keeps golden-masters/ current: the answers of this
// service's API that the consumers (the qits CLI, qits-3256 C1) write their
// pacts against.
func TestGoldenMasters(t *testing.T) {
	env, s, prepare := start(t)
	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
		BaseURL: env.URL,
		Prepare: prepare,
		Setup:   s.setUp,
	})
}

// setUp empties the service and brings it into one state of the golden masters.
func (s *states) setUp(t *testing.T, state string) map[string]any {
	setup, ok := s.handlers()[state]
	if !ok {
		t.Fatalf("no provider state %q", state)
	}
	s.t = t
	s.reset()
	return setup()
}

// TestRoles holds the roles docs/openapi.yml names to the running service.
func TestRoles(t *testing.T) {
	env, s, _ := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: env.URL, Setup: s.setUp},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.Mint(t, roles...)
		},
	})
}

// TestOpenAPI keeps docs/openapi.yml in step with the routes.
func TestOpenAPI(t *testing.T) {
	env, _, _ := start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(m contracts.Mux) { env.Register(api.Mux(m)) }})
}

// listeners are the durable listeners, as the catch-up rows read them.
func listeners() []contracts.CatchUpListener {
	var out []contracts.CatchUpListener
	for _, l := range (&projection.Projection{}).Listeners() {
		out = append(out, contracts.CatchUpListener{ConsumerID: l.ConsumerID, Names: l.Names, ReplayFromEpoch: l.ReplayFromEpoch})
	}
	// The certificate held in memory (qits-3258).
	return append(out, contracts.CatchUpListener{ConsumerID: certificate.ListenerID, Names: certificate.Events})
}

// ownPacts are this service's calls to other services, all made by the
// platform libraries but the last: the idp calls of auth (with the gate's grant and
// introspection, qits-3260), the bus's publish and the durable listeners'
// catch-up reads, and the read of the name sources.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return contracts.Merge(t,
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate (qits-3260): a caller's client pair, and a qits_tok_ value.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: listeners(),
		}),
		// The certificate held in memory (qits-3258).
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
		namesPact(t),
		nodesControlPact(t),
		// The events the durable listeners read (qits-5245).
		certificateEventsPact(t),
		deploymentActivePact(t),
		projectEventsPact(t),
	)
}

// deployerMasters are the deployer's recorded answers of listNames, copied from
// golden-masters/ of its branch epic/qits-4981-names (qits-4992): no released
// qits-deployments-goservice-golden-masters holds them yet. Once one does,
// require that module here and delete the copy.
//
//go:embed all:testdata/deployments/golden-masters
var deployerMasters embed.FS

// namesPact is the read of a name source (qits-4994), with the deployer as the
// one every project has. The lists are bound as they are, since the reader
// takes an answer only as a whole.
func namesPact(t *testing.T) contracts.ConsumerPact {
	masters, err := fs.Sub(deployerMasters, "testdata/deployments")
	if err != nil {
		t.Fatal(err)
	}
	ask := func(ctx context.Context, base string, op contracts.Operation) ([]records.SourceName, error) {
		r := &names.Reader{Domain: "wohlben.eu", Environment: "dev", Base: func(string) string { return base }}
		return r.Ask(ctx, op.Params["project"], projection.Source{Application: "qits-deployments-goservice", Path: op.Path})
	}
	list := func(trigger contracts.Trigger, state string, want int) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "listNames", Client: "internal/names.fetch",
			Consumes: []string{"project"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := ask(ctx, base, op)
				if err == nil && len(got) != want {
					err = fmt.Errorf("the names read %+v", got)
				}
				return err
			}}
	}
	none := func(state, code string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: contracts.OnSchedule("names.Reader.Run"), State: state, OperationID: "listNames", Client: "internal/names.fetch",
			Consumes: []string{"code"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				if got, err := ask(ctx, base, op); err == nil || !strings.Contains(err.Error(), code) {
					return fmt.Errorf("names %+v, error %v, want %s", got, err, code)
				}
				return nil
			}}
	}
	golden := contracts.MustReadGoldenMasters(t, masters, "qits-deployments-goservice")
	p := golden.Pact(t, "qits-dns-service", nil,
		list(contracts.OnEvent("DeploymentActive"), "a project with names", 3),
		list(contracts.OnSchedule("names.Reader.Run"), "a project with no names", 0),
		none("a project whose names are not all known", "unavailable"),
		none("no project of that slug", "unknown-project"),
	)
	// A golden row matches an array by its first element's shape; here each
	// element has another target.
	for i, state := range []string{"a project with names", "a project with no names"} {
		op, err := golden.Operation(state, "listNames")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := fs.ReadFile(masters, "golden-masters/"+op.File)
		if err != nil {
			t.Fatal(err)
		}
		var answer map[string]any
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatal(err)
		}
		p.Rows[i].Exchange = func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
			return i.WithRequest(consumer.Method(op.Method), op.Path, func(b *consumer.V4RequestBuilder) {
				b.Query("project", matchers.FromProviderState("${project}", op.Params["project"]))
			}).WillRespondWith(op.Status, func(b *consumer.V4ResponseBuilder) {
				b.Header("Content-Type", matchers.Term("application/json", "application/json.*"))
				b.JSONBody(answer)
			})
		}
	}
	return p
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
		Excluded: map[string]string{
			"internal/zone.Hetzner.call": "the RRSet API of api.hetzner.cloud, a third-party API, reached through the " +
				"qits-egress gateway that relays it and reads only the bearer; the edge's HetznerAddressRecords is " +
				"excluded the same way (@RawHttpClient)",
		},
	})
}
