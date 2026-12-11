// Package config reads the service's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// The zone modes (QITS_DNS_ZONE_MODE).
const (
	// Shadow lists the zone and reports the diff it would make; it never
	// writes. The default.
	Shadow = "shadow"
	// Write converges the zone on the plan.
	Write = "write"
)

// Config is every setting the service reads. Load fills it from the
// environment; tests build it directly.
type Config struct {
	// Addr is where the HTTP server listens (QITS_HTTP_ADDR, default :8080).
	Addr string
	// TLSAddr is where the HTTPS server listens when the deployer hands over
	// a certificate (QITS_HTTPS_ADDR, default :443).
	TLSAddr string
	// Ingress says which parts of direct ingress (qits-3260) are on when the
	// deployer hands over a certificate.
	Ingress Ingress
	// Domain is the zone, QITS_DOMAIN, lower case and without a trailing
	// dot. Required.
	Domain string
	// Environment is the deployment's own environment (QITS_ENVIRONMENT,
	// default dev): the one environment whose names are composed, and the
	// prefix of every wire alias.
	Environment string
	// ZoneMode is Shadow or Write (QITS_DNS_ZONE_MODE, default shadow).
	ZoneMode string
	// NodeAddress is every value of QITS_DNS_NODE_ADDRESS, unparsed: the
	// node's public IPv4 and IPv6 addresses. Empty: no public record is
	// written and public names answer SERVFAIL.
	NodeAddress []string
	// NodeAddressSetting is the name NodeAddress was read from:
	// QITS_DNS_NODE_ADDRESS, or for one release (qits-3261) the old
	// QITS_EDGE_DNS_NODE_ADDRESS when the new one is empty; "" with neither.
	NodeAddressSetting string
	// OverlayListen is the overlay view's address, UDP and TCP
	// (QITS_DNS_OVERLAY_LISTEN, default :53).
	OverlayListen string
	// TunnelListen is the tunnel view's address, UDP and TCP
	// (QITS_DNS_TUNNEL_LISTEN, default :5300).
	TunnelListen string
	// Upstreams are the tunnel view's resolvers for names outside the zone
	// (QITS_DNS_UPSTREAM, comma-separated host[:port]). Empty: the
	// nameserver lines of /etc/resolv.conf.
	Upstreams []string
	// UpstreamTimeout bounds one forwarded query (QITS_DNS_UPSTREAM_TIMEOUT,
	// default 2s).
	UpstreamTimeout time.Duration
	// HetznerAPI is the RRSet API's base, ending in /v1/
	// (QITS_DNS_HETZNER_API_URL, default the qits-egress-goservice gateway's hetzner
	// route, http://<env>-qits-egress-goservice:8081/hetzner/v1/).
	HetznerAPI string
	// HetznerTokenFile, when set, holds a Hetzner token sent as the bearer
	// instead of the service's idp bearer (QITS_DNS_HETZNER_TOKEN_FILE): the
	// seed stack's direct mode, with QITS_DNS_HETZNER_API_URL set to
	// https://api.hetzner.cloud/v1/.
	HetznerTokenFile string
	// DBRetryDeadline is how long a database call waits out a database that
	// is not there yet (QITS_DNS_DB_RETRY_DEADLINE, default 15s).
	DBRetryDeadline time.Duration
}

// Ingress are the switches of direct ingress (qits-3260). They act only
// when the deployer sets QITS_TLS_CERT_FILE and QITS_TLS_KEY_FILE
// (`tls: wildcard`): without the certificate nothing of direct ingress is on,
// whatever they say. Each is a setting, so it can be turned off without a
// release (`qits deployments settings set`). The DNS ports are never part of
// it.
type Ingress struct {
	// TLS: false keeps all of direct ingress off, the certificate
	// notwithstanding (QITS_INGRESS_TLS_ENABLED, default true).
	TLS bool
	// Gate: the credential check in front of the HTTP API, on both ports
	// (QITS_INGRESS_AUTH_ENABLED, default true).
	Gate bool
	// CORS: the CORS rules the edge used to apply (QITS_INGRESS_CORS_ENABLED, default true).
	CORS bool
}

// The node address setting, and its name before qits-3261, read when the
// new one is empty. The old name goes in the release after the setting
// moved.
const (
	NodeAddressKey    = "QITS_DNS_NODE_ADDRESS"
	OldNodeAddressKey = "QITS_EDGE_DNS_NODE_ADDRESS"
)

// Load reads the configuration from the environment.
func Load() (Config, error) {
	env := get("QITS_ENVIRONMENT", "dev")
	c := Config{
		Addr:             get("QITS_HTTP_ADDR", ":8080"),
		TLSAddr:          get("QITS_HTTPS_ADDR", ":443"),
		Domain:           Domain(os.Getenv("QITS_DOMAIN")),
		Environment:      env,
		ZoneMode:         strings.ToLower(get("QITS_DNS_ZONE_MODE", Shadow)),
		OverlayListen:    get("QITS_DNS_OVERLAY_LISTEN", ":53"),
		TunnelListen:     get("QITS_DNS_TUNNEL_LISTEN", ":5300"),
		Upstreams:        list(os.Getenv("QITS_DNS_UPSTREAM")),
		HetznerAPI:       get("QITS_DNS_HETZNER_API_URL", "http://"+env+"-qits-egress-goservice:8081/hetzner/v1/"),
		HetznerTokenFile: strings.TrimSpace(os.Getenv("QITS_DNS_HETZNER_TOKEN_FILE")),
	}
	if c.Domain == "" {
		return c, fmt.Errorf("QITS_DOMAIN is empty: the service has no zone to answer for")
	}
	if c.ZoneMode != Shadow && c.ZoneMode != Write {
		return c, fmt.Errorf("QITS_DNS_ZONE_MODE: %q is neither %s nor %s", c.ZoneMode, Shadow, Write)
	}
	for _, key := range []string{NodeAddressKey, OldNodeAddressKey} {
		if v := list(os.Getenv(key)); len(v) > 0 {
			c.NodeAddress, c.NodeAddressSetting = v, key
			break
		}
	}
	if !strings.HasSuffix(c.HetznerAPI, "/") {
		c.HetznerAPI += "/"
	}
	var err error
	if c.UpstreamTimeout, err = duration("QITS_DNS_UPSTREAM_TIMEOUT", 2*time.Second); err != nil {
		return c, err
	}
	if c.DBRetryDeadline, err = duration("QITS_DNS_DB_RETRY_DEADLINE", 15*time.Second); err != nil {
		return c, err
	}
	if c.Ingress.TLS, err = boolean("QITS_INGRESS_TLS_ENABLED", true); err != nil {
		return c, err
	}
	if c.Ingress.Gate, err = boolean("QITS_INGRESS_AUTH_ENABLED", true); err != nil {
		return c, err
	}
	if c.Ingress.CORS, err = boolean("QITS_INGRESS_CORS_ENABLED", true); err != nil {
		return c, err
	}
	return c, nil
}

// Domain normalises a domain: lower case, no surrounding space, no trailing
// dot.
func Domain(v string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(v)), ".")
}

func get(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func duration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimPrefix(strings.ToLower(v), "pt"))
	if err != nil || d <= 0 {
		return def, fmt.Errorf("%s: %q is not a positive duration such as 2s", name, v)
	}
	return d, nil
}

func boolean(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s: %q is neither true nor false", name, v)
	}
	return b, nil
}

func list(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
