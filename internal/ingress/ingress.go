// Package ingress puts what the platform edge did in front of the HTTP API,
// for when callers reach it without the edge (qits-3260): the credential
// gate (qits-integrations-golib auth.Normalizer) and CORS. TLS and 421 are
// tlsserve's, in main. The DNS ports are not HTTP and never pass here.
//
// It is on only when the deployer hands the service a certificate
// (`tls: wildcard`). Without one, Wrap returns the handler unchanged: the
// service behaves exactly as before.
package ingress

import (
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// HealthPaths are the deployer's probes under /dns/q. The gate lets them
// through with no credential, on an exact match.
var HealthPaths = []string{
	"/dns/q/health",
	"/dns/q/health/live",
	"/dns/q/health/ready",
}

// OpenPaths are the other exact paths that answer without a credential
// today, and so must after the gate too: /dns/q/openapi, the API document.
// Every /dns/api route needs a bearer, as before.
var OpenPaths = []string{
	"/dns/q/openapi",
}

// Options say what to put in front of the handler.
type Options struct {
	// Gate is the credential check; nil for none.
	Gate *auth.Normalizer
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain; QITS_DOMAIN when empty.
	Domain string
}

// Wrap puts the gate and CORS in front of h:
//
//	CORS (preflight answered before the gate)
//	  -> the gate
//	  -> h
func Wrap(h http.Handler, o Options) http.Handler {
	out := h
	if o.Gate != nil {
		o.Gate.HealthPaths = append(append([]string{}, HealthPaths...), OpenPaths...)
		out = o.Gate.Middleware(h)
	}
	if o.CORS {
		out = cors.Middleware(o.Domain)(out)
	}
	return out
}
