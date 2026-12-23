-- What an event said of the platform's own project and qits-dns did not follow (qits-4994): that it
-- has no name source ('no-source'), or that it was deleted ('deleted'). Following it would take
-- every name of the platform away. Shown until a newer event says otherwise. Only a new table: the
-- version before this one runs on the same database.
create table dns_ignored_statement (
    project     text        not null,
    statement   text        not null,
    event_id    text        not null,
    occurred_at timestamptz not null,
    primary key (project, statement)
);
