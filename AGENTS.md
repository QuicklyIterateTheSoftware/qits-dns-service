# AGENTS.md: qits-dns-service

The platform's DNS records. README.md says what it does; this file is the rules for changing it.

## Build

    go vet ./... && go test ./...

No test skips. The Postgres tests start an embedded Postgres; a test package that needs one calls
`testkit.Main` from its `TestMain`. After editing `internal/store/queries/*.sql` or a migration, run
`sqlc generate` and `sqlc vet` and commit the generated code.

## Rules

- **Shadow is the default.** The zone is written only with `QITS_DNS_ZONE_MODE=write`. Every zone
  call that writes goes through the recorder in `internal/zone/reconcile.go`.
- **The zone is shared.** Touch only A, AAAA and CNAME RRSets labelled `qits-exposure`. Never TXT,
  never unlabelled records.
- **No name is made up here.** The node and the apex come from `QITS_DNS_NODE_ADDRESS`, every other name
  from a name source (qits-4994). Never compose one from a deployment or a code list.
- **Delete only what a source gave.** Only a name in `dns_given_name` may lose its record; the bootstrap
  writes records with this service's label before any source gives them.
- **The project `qits` never loses all its names to one statement** (`records.PlatformProject`; README,
  "Name sources").
- **Reading a source needs nothing of qits-dns.** It goes to the wire alias, which docker answers. Never
  through a name of the zone, a certificate or a token.
- **A name source is not trusted.** Everything it says goes through `names.Parse` and
  `records.ZoneName`; reading it never holds up an answer or a zone pass.
- **The VIP must not move.** `.config/qits/deployments.yml` declares no volumes, publishes,
  aliases or networks (`deployments_test.go`).
- **Events through local DTOs** (`internal/projection`); never a vocabulary module.
- **No auth bypass**, not even in tests: the fake idp signs real tokens. Roles, not client lists.
- **`docs/openapi.yml` is the source of the API.** `internal/apigen`, the types and routes, is generated
  from it: `go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`, committed with it
  (qits-4859). The release refuses stale code, and any route registered by hand that `openapigen.yaml`
  does not name with a reason.
- **Contracts are the library's.** A new outbound call needs a pact row or an exclusion with a
  reason (`TestEveryCallHasAPact`); a new route needs its operation in `docs/openapi.yml` and a
  golden master.
- Never edit an applied migration; add `V<next>__<name>.sql`, mark any new table in
  `internal/contracts/entitydocs_test.go`, and rewrite the entity docs with `QITS_GOLDEN_UPDATE=true`.
- The domain is never built into addresses; they come from the environment.
