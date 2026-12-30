# qits-dns-service

The platform's DNS records (qits-3256). The application is `qits-dns`. It:

- takes each project's names from the name sources that the project's wrapper lists (see "Name
  sources"), and keeps their last valid lists in its own database;
- keeps the public Hetzner zone. **The default zone mode is `shadow`: it reads the zone and reports
  the diff, and never writes.** It writes only with `QITS_DNS_ZONE_MODE=write`;
- answers DNS in two views: the overlay view on port 53, for containers on qits-private, and the
  tunnel view on port 5300, for WireGuard peers. UDP and TCP both.

The zone apply order was ported from qits-edge-service, which is retired (qits-3261). The names are no
longer composed here from the deployments (qits-4994).

## Answers

| Name                       | Target      | Zone                 | Tunnel view (5300)  | Overlay view (53)   |
|----------------------------|-------------|----------------------|---------------------|---------------------|
| node, apex                 | `node`      | A/AAAA node          | A node              | A node              |
| CNAME to node.<domain>     | `node`      | CNAME node.<domain>. | A node              | A node              |
| service                    | `service`   | A service VIP        | A service VIP, 10 s | A service VIP, 10 s |
| addresses                  | `addresses` | A/AAAA the addresses | the addresses       | the addresses       |
| any other CNAME            | `cname`     | CNAME its target     | A/AAAA at its end   | A/AAAA at its end   |
| unknown name in the zone   |             | (not touched)        | forwarded upstream  | REFUSED             |
| name outside the zone      |             |                      | forwarded upstream  | REFUSED             |

The node and the apex are this service's own: `QITS_DNS_NODE_ADDRESS`. Every other name comes from a
name source, a project's own domain (`@`) too.

- Every other TTL in the views is 30 s. The zone's TTL is 60 s, Hetzner's floor.
- Until the projection has read to the head of the log once, every name in the zone is SERVFAIL.
- A record type other than A is NOERROR with no answer. AAAA answers the IPv6 addresses that a name
  source stated.
- A name whose service VIP is not known yet is SERVFAIL in the views and is neither
  written nor deleted in the zone.
- A service that runs twice, in two swarms, answers with the copy that runs, then with the newest
  request. A copy with the service label `qits.platform.deployments.name-waits: true` comes last,
  whatever the state of the other: qits-deployments has not tested it yet (qits-5938). It answers only
  when no other copy has an address.
- There is no override of a target (qits-3261): `/dns/api/targets` answers 404, and V0003 dropped
  its table.
- The tunnel view forwards to the `nameserver` lines of its own `/etc/resolv.conf` (or
  `QITS_DNS_UPSTREAM`), over the transport the query came on. No answer in 2 s: SERVFAIL.

## Routes

All need an idp bearer. `qits:system` is admitted to every one.

| Method and path                         | Roles                    | What                                                |
|-----------------------------------------|--------------------------|-----------------------------------------------------|
| `GET /dns/api/records`                  | qits:agent, qits:admin   | Every name with its answers in the zone and views   |
| `GET /dns/api/shadow`                   | qits:agent, qits:admin   | The last zone diff                                  |
| `GET /dns/q/health/live`, `/ready`      | none                     | Live: sockets bound, projection read. Ready adds the databases and the event catch-up |
| `GET /dns/q/openapi`                    | none                     | `docs/openapi.yml`                                  |

## Direct ingress (qits-3260)

With `tls: wildcard` in `.config/qits/deployments.yml` the deployer hands the service the platform
certificate (`QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`) and its names (`QITS_SERVED_HOSTS`). With
both files set, the HTTP API gets what the retired edge did in front of it (qits-integrations-golib
`tlsserve`, `auth.Normalizer`, `cors`; `internal/ingress`):

- **TLS on 443**, HTTP/2 offered. A TLS request for a name not in `QITS_SERVED_HOSTS` gets 421.
  Port 8080 stays and serves everything.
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
- **CORS** with the rules the edge applied; a preflight is answered before the gate.
- **The DNS ports** (53 and 5300, UDP and TCP) are not HTTP and do not change: no TLS, no gate.

Without the certificate nothing of this is on, and the service behaves as before. A missing idp
client still stops the start, as does one certificate file without the other. Settings turn parts
off without a release: `QITS_INGRESS_TLS_ENABLED=false` (all of it), `QITS_INGRESS_AUTH_ENABLED=false`
(the gate), `QITS_INGRESS_CORS_ENABLED=false`. `ingress_test.go` runs the whole service from its
environment and takes each caller's credential through the gate on both ports, and asks both DNS
views on UDP and TCP with the gate on.

## Events

It consumes, through local DTOs, from the epoch: `DeploymentActive` (`dns.deployment-active`, only a
reason to read the sources again),
`ProjectCreated`/`ProjectChanged`/`ProjectDeleted` (`dns.project-lifecycle`) and the `names` of
`ProjectCreated`/`ProjectChanged` (`dns.project-name-sources`). The upserts are "newest wins", so a replay or
a frame out of order changes nothing. It publishes no events.

## Zone writes

A pass runs 5 s after a change and every 10 minutes. It touches only A, AAAA and CNAME RRSets
labelled `qits-exposure=public|private`; never TXT or unlabelled records. Deletes wait until the
projection has read to the head of the log; before that, a seed pass writes only the node and the
apex. **Only a name that a source gave before is ever deleted** (`dns_given_name`). A labelled record at
any other name, such as one the bootstrap wrote, stays as it is and is listed as `kept`. A write pass holds the postgres advisory lock `qits-dns:zone`, so only one
task writes. In shadow mode every would-be change is logged as `zone record would ... (shadow,
nothing written)` and shown by `GET /dns/api/shadow`; in write mode as `zone record created`,
`updated` or `deleted`.

In write mode, a change that this service makes again within an hour means something put the
record back in between: a second writer. That
is a WARN, `zone record was changed back since this service last changed it`. Two writers with
different plans flap the record; turn one off.

## Shadow report

`GET /dns/api/shadow` and one log line per change say what the last zone pass wrote (write mode)
or would write (shadow mode). `zone.kept` are the
records that no source gives and none ever gave. `names` says how the sources do.

## Name sources (qits-4994)

A project's wrapper lists the services that know the names under its domain
(`.config/qits/project.yml`, `names`). The project events carry the list, and every source answers
the format in `docs/name-sources.md` of qits-deployments-goservice. The names in the last valid list of each source are what is
served and written, and nothing else is, beside the node and the apex.

- **Reading** (`internal/names`): every 3 minutes, on every handled deployment or project event, and
  sooner after a failure. One source has 10 s, 1 MiB and 300 names; its redirects are not followed.
- **Where**: `http://<env>-<application>:8080<path>?project=<slug>`, the source's wire alias, with no
  credential. `application` is the exact name the application is deployed under. Docker's embedded
  resolver answers the alias on qits-private, where both services are, so the read needs neither the
  zone, nor an answer of qits-dns, nor a certificate, nor idp. It is plain HTTP: no certificate holds
  the alias, and on a cold boot the deployer has none.
- **Only a 200 with a whole, valid list changes the names.** On anything else the last list stays, in
  the database (`dns_source_list`), so across restarts too. A project event without `names`, or with
  null, keeps the known sources; `[]` states none.
- **A name goes** when its source gives a valid list without it, when the wrapper no longer lists the
  source, or when the project is deleted. A wrapper that replaces one source with another takes nothing
  away until every source it lists has given a list: until then the former list stays (`listed: false`).
- **The platform's own project, `qits`, is different**: its names lead to the services that are needed to
  repair a mistake (git host, idp, deployer), so no single statement takes them all away. An event with no
  source, a `ProjectDeleted` and a list without a usable name are not followed: the last sources and lists
  stay, with a WARN, and the report shows them (`ignored` of the project, `error` of the source). A
  shorter list still removes names.
- **Refused**: a full name, a wildcard, a label with an underscore (`_acme-challenge`), an address no
  other host can reach, and `node.<domain>`. The source listed first wins a clash.
- **A CNAME** answers the addresses at its end in both views. Its target outside the zone is looked
  up with the container's resolver. A loop, more than 8 steps or a target without an address is
  SERVFAIL in the views, and the zone's record stays as it is.
- `dns_given_name` holds every name a source ever gave. The zone does not say who wrote a record
  (the bootstrap uses this service's label), so this table is what tells them apart. A name that is
  missing here is never deleted: until a source gives it, its record stays and the views leave it to the
  public zone. **Do not empty this table**: old records would then stay for good.
- `dns_deployment` is still written, though no name comes from it, so that the version before the switch
  can run again. A later release drops it.

`names` of `GET /dns/api/shadow` has each source with its last read, its last error and its number of
names, and the names that are not used: `refused` and `clashes`. Each of those is one WARN in the log.

## Configuration

| Setting                        | Default                                      | What |
|--------------------------------|----------------------------------------------|------|
| `QITS_DOMAIN`                  | (required)                                   | The zone |
| `QITS_ENVIRONMENT`             | `dev`                                        | The environment; names the wire aliases |
| `QITS_DNS_ZONE_MODE`           | `shadow`                                     | `shadow` or `write` |
| `QITS_DNS_NODE_ADDRESS`        | (none)                                       | The node's addresses, comma-separated: a setting of qits-dns in qits-deployments. Empty: no record that leads to the node is written, no public one is deleted, and those names are SERVFAIL |
| `QITS_EDGE_DNS_NODE_ADDRESS`   | (none)                                       | The old name of `QITS_DNS_NODE_ADDRESS`, read for one release when the new one is empty (a WARN at start says so) |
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

    go run qits.wohlben.eu/qits-integrations-golib/openapigen generate   # after a change in docs/openapi.yml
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
`docs/database/`), and this service's own pacts with qits-idp-service, qits-events-service,
qits-certificates-service and qits-deployments-goservice (`pacts/`). The last is written against a copy
of the deployer's recorded answers in `internal/contracts/testdata`, until a released
qits-deployments-goservice-golden-masters holds them. The Hetzner call is excluded from the call guard: it is a third-party API. No
`provider:` yet: no consumer publishes a pact for this service until the CLI commands (qits-3256 C1).
