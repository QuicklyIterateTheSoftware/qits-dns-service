# qits-dns-service

The platform's DNS records (qits-3256). The application is `qits-dns`. It:

- projects the deployments, the projects and the private edge's tunnel address from the event log
  into its own database;
- keeps the public Hetzner zone. **The default zone mode is `shadow`: it reads the zone and reports
  the diff, and never writes.** It writes only with `QITS_DNS_ZONE_MODE=write`;
- answers DNS in two views: the overlay view on port 53, for containers on qits-private, and the
  tunnel view on port 5300, for WireGuard peers. UDP and TCP both.

The record model and the zone apply order are ported from qits-edge-service (`HostRecords`,
`HetznerAddressRecords`, `AddressRecords`, `TunnelDns`, `EnvironmentAuthority`, `PlatformApps`),
without the qits-2292 migration.

## Answers

| Name                         | Zone                 | Tunnel view (5300)  | Overlay view (53)                                   |
|------------------------------|----------------------|---------------------|-----------------------------------------------------|
| node, apex                   | A/AAAA node          | A node              | A node                                              |
| public host, door            | CNAME node.<domain>. | A node              | A node                                              |
| private host, target edge    | A tunnel address     | A tunnel address    | A VIP of `<env>-qits-edge-overlay`, else `-private` |
| private host, target service | A service VIP        | A service VIP, 10 s | A service VIP, 10 s                                 |
| unknown name in the zone     | (not touched)        | forwarded upstream  | REFUSED                                             |
| name outside the zone        |                      | forwarded upstream  | REFUSED                                             |

- Every other TTL in the views is 30 s. The zone's TTL is 60 s, Hetzner's floor.
- Until the projection has read to the head of the log once, every name in the zone is SERVFAIL.
- A record type other than A is NOERROR with no answer.
- The target is `service` when the deployment declares `ingress: direct`, or when an override set
  through the API says so. An override beats the declaration.
- `DeploymentActive.publicName: true` makes a private deployment's host public (a CNAME to node).
  That is qits-public's `public.qits.<domain>`: in both views it answers the node, as on the
  internet. Its internal address would be wrong: qits-public's VIP serves 8443, not 443, and the
  overlay edge routes only `/public` on that host, not the claimed paths. The edges do not know
  the key and serve the host as a private name, so the shadow report marks that difference
  `expected`.
- The tunnel address is the newest `PrivateEdgeAnnounced.tunnelAddress`, else
  `QITS_DNS_TUNNEL_ADDRESS`.
- The tunnel view forwards to the `nameserver` lines of its own `/etc/resolv.conf` (or
  `QITS_DNS_UPSTREAM`), over the transport the query came on. No answer in 2 s: SERVFAIL.

## Routes

All need an idp bearer. `qits:system` is admitted to every one.

| Method and path                         | Roles                    | What                                                |
|-----------------------------------------|--------------------------|-----------------------------------------------------|
| `GET /dns/api/records`                  | qits:agent, qits:admin   | Every name with its answers in the zone and views   |
| `GET /dns/api/shadow`                   | qits:agent, qits:admin   | The last zone diff and the answers that differ from the edges' |
| `PUT /dns/api/targets/{application}`    | qits:admin               | Override the target: `{environment?, target, reason}` |
| `DELETE /dns/api/targets/{application}` | qits:admin               | Clear an override (`?environment=`)                 |
| `GET /dns/q/health/live`, `/ready`      | none                     | Live: sockets bound, projection read. Ready adds the databases and the event catch-up |
| `GET /dns/q/openapi`                    | none                     | `docs/openapi.yml`                                  |

## Direct ingress (qits-3260)

With `tls: wildcard` in `.config/qits/deployments.yml` the deployer hands the service the platform
certificate (`QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`) and its names (`QITS_SERVED_HOSTS`). With
both files set, the HTTP API gets what the edge did in front of it (qits-integrations-golib
`tlsserve`, `auth.Normalizer`, `cors`; `internal/ingress`):

- **TLS on 443**, HTTP/2 offered. A TLS request for a name not in `QITS_SERVED_HOSTS` gets 421.
  Port 8080 stays and serves everything: the edge still proxies there until `ingress: direct`.
- **The certificate in memory** (qits-3258, `certificate_reload: memory`, `internal/certificate`):
  the service starts from the deployer's files, so it starts before qits-certificates on a cold
  boot. Then qits-integrations-golib `tlscert` fetches each new certificate from qits-certificates
  with the service's bearer (on `CertificateIssued` and `CertificateExpiring`, and 7 days before the
  held one ends) and serves it on the next handshake, with no redeploy. A new certificate that covers
  no served name the held one lacks is ignored. Readiness check `public-certificate`.
- **The gate**, on 443 and on 8080. Bearer JWT is checked offline; Bearer or Basic `qits_tok_` is
  introspected at idp with the service's own client; a Basic client id and secret is spent at idp.
  Each arrives at the routes as `Authorization: Bearer <JWT>`, and the roles under "Routes" still
  apply. A refusal is 401 with a Bearer and a Basic challenge; idp out of reach is 503 with
  `Retry-After`.
- **Open without a credential**, as today: `/dns/q/health`, `/dns/q/health/live`,
  `/dns/q/health/ready` and `/dns/q/openapi` (exact paths). A credential that is presented is
  always checked.
- **CORS** with the edge's rules; a preflight is answered before the gate.
- **The DNS ports** (53 and 5300, UDP and TCP) are not HTTP and do not change: no TLS, no gate.

Without the certificate nothing of this is on, and the service behaves as before. A missing idp
client still stops the start, as does one certificate file without the other. Settings turn parts
off without a release: `QITS_INGRESS_TLS_ENABLED=false` (all of it), `QITS_INGRESS_AUTH_ENABLED=false`
(the gate), `QITS_INGRESS_CORS_ENABLED=false`. `ingress_test.go` runs the whole service from its
environment and takes each caller's credential through the gate on both ports, and asks both DNS
views on UDP and TCP with the gate on.

## Events

It consumes, through local DTOs, from the epoch: `DeploymentActive` (`dns.deployment-active`),
`ProjectCreated`/`ProjectChanged`/`ProjectDeleted` (`dns.project-lifecycle`) and
`PrivateEdgeAnnounced` (`dns.private-edge-announced`). The upserts are "newest wins", so a replay or
a frame out of order changes nothing. It publishes no events.

## Zone writes

A pass runs 5 s after a change and every 10 minutes. It touches only A, AAAA and CNAME RRSets
labelled `qits-exposure=public|private`; never TXT or unlabelled records. Deletes wait until the
projection has read to the head of the log; before that, a seed pass writes only the node, the apex
and the platform names. A write pass holds the postgres advisory lock `qits-dns:zone`, so only one
task writes. In shadow mode every would-be change is logged as `zone record would ... (shadow,
nothing written)` and shown by `GET /dns/api/shadow`; in write mode as `zone record created`,
`updated` or `deleted`.

In write mode, a change that this service makes again within an hour means something put the
record back in between: a second writer, such as qits-edge-private while its writer is on. That
is a WARN, `zone record was changed back since this service last changed it`. Two writers with
different plans flap the record; turn one off.

## Shadow report

`GET /dns/api/shadow` and one log line per change say:

- `zone`: what the last zone pass wrote (write mode) or would write (shadow mode);
- `answers`: every known name whose answer differs from the edges'. The overlay view is compared
  with `<env>-qits-edge-overlay:53`, the tunnel view with `<env>-qits-edge-private:5300` (the
  private edge's tunnel view), every minute. An edge whose VIP is not known is skipped. Once an
  edge forwards to qits-dns, its comparison is with qits-dns itself and always empty.

An entry with `expected` is a known, accepted difference (today only the `public_name` host). The
zone-writer cutover waits for a report with no entry without `expected`.

## Configuration

| Setting                        | Default                                      | What |
|--------------------------------|----------------------------------------------|------|
| `QITS_DOMAIN`                  | (required)                                   | The zone |
| `QITS_ENVIRONMENT`             | `dev`                                        | The environment; names the wire aliases |
| `QITS_DNS_ZONE_MODE`           | `shadow`                                     | `shadow` or `write` |
| `QITS_EDGE_DNS_NODE_ADDRESS`   | (none)                                       | The node's addresses: a setting of qits-dns in qits-deployments |
| `QITS_DNS_TUNNEL_ADDRESS`      | `100.96.0.1`                                 | Tunnel address until an edge announces one |
| `QITS_DNS_OVERLAY_LISTEN`      | `:53`                                        | Overlay view |
| `QITS_DNS_TUNNEL_LISTEN`       | `:5300`                                      | Tunnel view |
| `QITS_DNS_UPSTREAM`            | `/etc/resolv.conf`                           | Forwarding resolvers, comma-separated |
| `QITS_DNS_UPSTREAM_TIMEOUT`    | `2s`                                         | One forwarded query |
| `QITS_DNS_HETZNER_API_URL`     | `http://<env>-qits-egress:8081/hetzner/v1/`  | The RRSet API |
| `QITS_DNS_HETZNER_TOKEN_FILE`  | (none)                                       | Direct mode (the seed): a Hetzner token instead of the idp bearer |
| `QITS_DNS_DB_RETRY_DEADLINE`   | `15s`                                        | How long a query waits for Postgres |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | `:8080`, `:443`                         | The plain and the TLS listen address |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`, `QITS_SERVED_HOSTS` | (none)            | Set by the deployer for `tls: wildcard`: see "Direct ingress" |
| `QITS_INGRESS_TLS_ENABLED`, `_AUTH_ENABLED`, `_CORS_ENABLED` | `true`              | Turn parts of direct ingress off |

The idp client, the database and the eventstream database come from the deployer's resources
(`.config/qits/deployments.yml`). The Hetzner grant is `.config/qits/egress.yml`.

## Building and tests

    go vet ./... && go test ./...

- No test skips. The tests that need Postgres start an embedded one per package (`pgtest`). They
  need `QITS_DOMAIN` and go's credential for qits-mirror; see `pgtest` in qits-integrations-golib's
  README.
- Tests use a fake idp that signs real tokens. There is no auth bypass.
- Queries are SQL in `internal/store/queries`, Go generated by sqlc 1.31.1 (`sqlc generate`,
  committed). Never edit an applied migration.
- The pact tests link libpact_ffi (CGO); see qits-integrations-golib's README.

## Contracts

Declared in `.config/qits/release.yml` and checked by `internal/contracts`: the golden masters of
the API (`golden-masters/`), the OpenAPI document, the entity docs (`docs/entities.json`,
`docs/database/`), and this service's own pacts with qits-idp-service and qits-events-service
(`pacts/`). The Hetzner call is excluded from the call guard: it is a third-party API. No
`provider:` yet: no consumer publishes a pact for this service until the CLI commands (qits-3256 C1).
