package contracts_test

// The message pacts of the durable listeners (qits-5245): per event each listener subscribes to,
// what its handler reads of the payload the provider recorded, handed to the service's real
// handler.

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	"qits.wohlben.eu/qits-dns-service/internal/certificate"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
)

// certificateEventsPact is what the certificate listener reads of the two qits-certificates
// events it subscribes to (certificate.Events), through the service's real listener
// (certificate.Listener) and the tlscert.Holder behind it, which reads kind, serial and names of
// CertificateIssued and kind, serial and currentSerial of CertificateExpiring
// (tlscert.Holder.HandleEvent). kind is bound exactly: the holder ignores any kind but "public".
//
// The provider is named as its consumers pact against it, qits-certificates-service. The pact
// is the service's own, pacts/qits-dns-service_qits-certificates-service.json, beside the tlscert
// kit's file, which Merge cannot join to it (another Via).
func certificateEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service")
	return gm.EventPact(t, "qits-dns-service",
		contracts.GoldenEvent{
			Event: tlscert.EventIssued, Scenario: "a-public-certificate-is-issued", Listener: certificate.ListenerID,
			Consumes: []string{"kind", "serial", "names"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventIssued),
		},
		contracts.GoldenEvent{
			Event: tlscert.EventExpiring, Scenario: "a-holder-keeps-a-superseded-certificate", Listener: certificate.ListenerID,
			Consumes: []string{"kind", "serial", "currentSerial"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventExpiring),
		},
	)
}

// handleCertificateEvent gives the payload to certificate.Listener over a holder that starts with
// the placeholder and never runs: HandleEvent only asks Run to fetch (Refresh), so nothing is
// fetched and the URL is never dialled. It names every option New would otherwise read from the
// environment.
func handleCertificateEvent(t *testing.T, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		holder, err := tlscert.New(tlscert.Options{
			URL:               "https://certificates.invalid/certificates/api/public-certificate",
			Tokens:            noTokens{},
			ServedHosts:       []string{"dns.qits.example.test"},
			StartWithoutFiles: true,
			Log:               slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		return certificate.Listener(holder).Handle(ctx, nil, eventstream.Frame{ID: "contract-event", Name: name, Payload: string(payload)})
	}
}

// noTokens is a TokenSource for a holder that never fetches.
type noTokens struct{}

func (noTokens) Token(context.Context) (string, error) { return "", nil }

// deploymentActivePact is what dns.deployment-active reads of DeploymentActive
// (projection.deploymentActive), from the recording that carries every one of its fields. Of the
// endpoints only whether there is one counts. projectId is not in the payload, and is not read.
func deploymentActivePact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	return gm.EventPact(t, "qits-dns-service", contracts.GoldenEvent{
		Event: projection.DeploymentActive, Scenario: "a-release-is-deployed", Listener: projection.DeploymentsConsumer,
		Consumes: []string{
			"applicationName", "environmentName", "browserHost", "endpoints", "exposure", "ingress",
			"publicName", "finishedAt",
		},
		Handle: handleProjection(t, projection.DeploymentsConsumer, projection.DeploymentActive),
	})
}

// projectEventsPact is what the two listeners of the project events read of them:
// dns.project-lifecycle the id, the slug and whether the project has environments
// (projection.project; ProjectDeleted carries no supportsEnvironments), and
// dns.project-name-sources the id, the slug and the name sources (Projection.ProjectSources),
// from the recordings whose wrapper states sources.
func projectEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	event := func(listener, name, state, op string, consumes ...string) contracts.GoldenEvent {
		return contracts.GoldenEvent{
			Event: name, State: state, OperationID: op, Listener: listener,
			Consumes: consumes, Handle: handleProjection(t, listener, name),
		}
	}
	// names keeps its two recorded sources: the listener refuses two equal ones as unusable.
	sourcesOf := func(e contracts.GoldenEvent) contracts.GoldenEvent {
		e.KeepsElements = []string{"names"}
		return e
	}
	lifecycle := []string{"projectId", "slug", "supportsEnvironments"}
	sources := []string{"projectId", "slug", "names[].application", "names[].path"}
	return gm.EventPact(t, "qits-dns-service",
		event(projection.ProjectsConsumer, projection.ProjectCreated, "a project slug that names no project", "createProject", lifecycle...),
		event(projection.ProjectsConsumer, projection.ProjectChanged, "a project exists", "reconcileProject", lifecycle...),
		event(projection.ProjectsConsumer, projection.ProjectDeleted, "a project exists", "deleteProject", "projectId", "slug"),
		sourcesOf(event(projection.SourcesConsumer, projection.ProjectCreated, "a project slug whose wrapper states name sources", "createProject", sources...)),
		sourcesOf(event(projection.SourcesConsumer, projection.ProjectChanged, "a project whose wrapper states name sources", "reconcileProject", sources...)),
	)
}

// handleProjection gives the payload to the listener of Projection.Listeners with this consumer
// id, on a database of its own, and holds that it moved a row (Projection.Changed), and that
// dns.project-name-sources stored both recorded sources. A ProjectDeleted of a project no event
// created moves its row too: it is recorded as absent.
func handleProjection(t *testing.T, consumer, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		moved := 0
		p := &projection.Projection{DB: testkit.Database(t), Log: slog.New(slog.DiscardHandler), Changed: func() { moved++ }}
		for _, l := range p.Listeners() {
			if l.ConsumerID != consumer {
				continue
			}
			f := eventstream.Frame{ID: "contract-event", Name: name, OccurredAt: time.Now(), Payload: string(payload)}
			if err := l.Handle(ctx, nil, f); err != nil {
				return err
			}
			if moved == 0 {
				return fmt.Errorf("%s moved no row on %s", consumer, payload)
			}
			if consumer == projection.SourcesConsumer {
				var stored int
				if err := p.DB.QueryRow(ctx, "select jsonb_array_length(sources) from dns_project_sources").Scan(&stored); err != nil {
					return err
				}
				if stored != 2 {
					return fmt.Errorf("%s stored %d sources on %s, want both", consumer, stored, payload)
				}
			}
			return nil
		}
		t.Fatalf("Projection.Listeners has no listener %s", consumer)
		return nil
	}
}
