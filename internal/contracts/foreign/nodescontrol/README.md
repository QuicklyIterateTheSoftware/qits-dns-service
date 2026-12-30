# nodes-control golden masters (copy)

- Copy of the relevant golden masters (`listServices`, `listShares`) of `nodes-control-goservice`, release `2026.1229.233351`, project `nodes`.
- A copy, because no repository of project `qits` may name a module of another project in `go.mod` or `go.sum` (`qits-5177`).
- `nodes-control-goservice` verifies the published pact of `qits-dns-service` in its own release.
- What this service calls: `GET /nodes/api/services` and `GET /nodes/api/shares` (`internal/contracts/nodescontrol_pact_test.go`).
