package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// entityDocs are this service's entity docs in @contracts/<application>:
// the ER diagram of its database and the entity exposure map, from the
// migrations and the sqlc models.
var entityDocs = entitydocs.Options{
	Units: []entitydocs.Unit{{Name: "dns", Schema: "migrations"}},
	Tables: map[string]entitydocs.Marking{
		"dns_deployment": entitydocs.Projection("qits-deployments:DeploymentActive"),
		"dns_project":    entitydocs.Projection("qits-projects:Project"),
		"dns_tunnel":     entitydocs.Projection("qits-edge:PrivateEdgeAnnounced"),
		"dns_target":     entitydocs.Domain("setTarget", "clearTarget"),
		"dns_state": entitydocs.Technical("When the event listeners last read to the head of the log: the gate " +
			"for zone deletes and answers in the zone, not product data"),
	},
}

// TestEntityDiagram keeps docs/database/dns.md current.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table
// marked.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
