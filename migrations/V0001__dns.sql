-- qits-dns: the record projection (qits-3256). Every table is written from events or the API with
-- idempotent "newest wins" upserts, so an event offered again after a crash changes nothing.

-- The newest DeploymentActive per (environment, application), by finished_at then event_id. A row
-- counts as a name only with a host and a non-empty endpoint snapshot (routed); a withdrawal is a
-- row with routed = false.
create table dns_deployment (
    environment text        not null,
    application text        not null,
    host        text,
    exposure    text        not null,
    ingress     text        not null default 'edge',
    public_name boolean     not null default false,
    routed      boolean     not null,
    event_id    text        not null,
    finished_at timestamptz not null,
    primary key (environment, application)
);

-- The project lifecycle, newest per slug by occurred_at then event_id. present = false is a
-- tombstone (ProjectDeleted).
create table dns_project (
    slug                  text        primary key,
    project_id            text        not null,
    present               boolean     not null,
    supports_environments boolean     not null,
    event_id              text        not null,
    occurred_at           timestamptz not null
);

-- The newest PrivateEdgeAnnounced.tunnelAddress per announcing application.
create table dns_tunnel (
    application    text        primary key,
    tunnel_address text        not null,
    event_id       text        not null,
    occurred_at    timestamptz not null
);

-- The break-glass override of a name's target (PUT /dns/api/targets/{application}). environment
-- '' is every environment; a row for the exact environment wins over it.
create table dns_target (
    application text        not null,
    environment text        not null default '',
    target      text        not null check (target in ('edge', 'service')),
    reason      text        not null,
    set_by      text        not null,
    set_at      timestamptz not null,
    primary key (application, environment)
);

-- One row: when the event listeners last read to the head of the log. Set once, the projection is
-- authoritative: zone deletes and answers in the zone are allowed.
create table dns_state (
    id              smallint    primary key default 1 check (id = 1),
    reached_head_at timestamptz
);
insert into dns_state (id) values (1);
