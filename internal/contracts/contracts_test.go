// Package contracts_test holds this service's contracts to the platform's
// contract tooling (qits-integrations-golib contracts): the golden masters
// of its API, the OpenAPI document, its own consumer pacts and the call
// guard. This service declares; the library does the work.
package contracts_test

import (
	"net/http"
	"testing"

	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/certificate"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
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
// platform libraries: the idp calls of auth (with the gate's grant and
// introspection, qits-3260), and the bus's publish and the three durable
// listeners' catch-up reads.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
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
	}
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
