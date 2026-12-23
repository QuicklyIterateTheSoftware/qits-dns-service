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
- **The record model is this service's own.** It was ported from qits-edge, which is retired
  (qits-3261).
- **A name source is not trusted.** Everything it says goes through `names.Parse` and
  `records.ZoneName`; reading it never holds up an answer or a zone pass.
- **The VIP must not move.** `.config/qits/deployments.yml` declares no volumes, publishes,
  aliases or networks (`deployments_test.go`).
- **Events through local DTOs** (`internal/projection`); never a vocabulary module.
- **No auth bypass**, not even in tests: the fake idp signs real tokens. Roles, not client lists.
- **Contracts are the library's.** A new outbound call needs a pact row or an exclusion with a
  reason (`TestEveryCallHasAPact`); a new route needs its operation in `docs/openapi.yml` and a
  golden master.
- Never edit an applied migration; add `V<next>__<name>.sql`, mark any new table in
  `internal/contracts/entitydocs_test.go`, and rewrite the entity docs with `QITS_GOLDEN_UPDATE=true`.
- The domain is never built into addresses; they come from the environment.
