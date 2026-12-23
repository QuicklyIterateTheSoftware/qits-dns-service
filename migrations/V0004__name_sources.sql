-- Names from the sources a project's wrapper lists (qits-4994). Only new tables: the version before
-- this one runs on the same database.

-- The newest known `names` of a project's events, in the wrapper's order: [{application, path}].
-- [] is a project that states no source. An event that does not say (null, or no such field) writes
-- nothing here, so the last known sources stay.
create table dns_project_sources (
    slug        text        primary key,
    project_id  text        not null,
    sources     jsonb       not null,
    event_id    text        not null,
    occurred_at timestamptz not null
);

-- One source of one project: the last valid list it gave, and how the last attempt went. names is
-- null until the source gave one. asked_at is when that list was asked for, and only a later one
-- replaces it, whichever task asked.
create table dns_source_list (
    project     text        not null,
    application text        not null,
    path        text        not null,
    names       jsonb,
    asked_at    timestamptz,
    tried_at    timestamptz not null,
    error       text        not null default '',
    primary key (project, application, path)
);

-- Every name, relative to the zone, that a source ever gave. The zone's records do not say who
-- wrote them: only a name in here may be removed because no source gives it any more. One the
-- bootstrap wrote is not in here until a source gives it.
create table dns_given_name (
    name           text        primary key,
    project        text        not null,
    application    text        not null,
    first_given_at timestamptz not null
);
