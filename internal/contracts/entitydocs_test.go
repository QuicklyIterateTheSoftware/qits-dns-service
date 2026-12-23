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
		"dns_deployment":      entitydocs.Projection("qits-deployments:DeploymentActive"),
		"dns_project":         entitydocs.Projection("qits-projects:Project"),
		"dns_project_sources": entitydocs.Projection("qits-projects:Project"),
		"dns_source_list": entitydocs.Technical("The last valid list of each name source a project's wrapper states, " +
			"so that a source that is away keeps its names, and how the last read went"),
		"dns_given_name": entitydocs.Technical("Every name a name source ever gave: only these may be removed " +
			"because no source gives them any more"),
		"dns_ignored_statement": entitydocs.Technical("That an event said the platform's own project has no name " +
			"source or was deleted, which is shown and not followed"),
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
