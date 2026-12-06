// Package server is the service's HTTP surface: the REST API under
// /dns/api, health and the OpenAPI document under /dns/q.
package server

import (
	"net/http"

	"qits.wohlben.eu/qits-dns-service/docs"
	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// New builds the whole handler.
func New(d *api.Deps, probes *health.Registry) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes)
	return httpx.Middleware(mux)
}

// Register registers every route on mux: health and the OpenAPI document
// under /dns/q, and the API.
func Register(mux api.Mux, d *api.Deps, probes *health.Registry) {
	q := http.NewServeMux()
	probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	mux.Handle("/dns/q/", http.StripPrefix("/dns", q))
	api.Register(mux, d)
}
