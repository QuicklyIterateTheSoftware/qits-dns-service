-- name: UpsertDeployment :execrows
insert into dns_deployment (environment, application, host, exposure, ingress, public_name, routed, event_id, finished_at)
values (@environment, @application, @host, @exposure, @ingress, @public_name, @routed, @event_id, @finished_at)
on conflict (environment, application) do update
    set host        = excluded.host,
        exposure    = excluded.exposure,
        ingress     = excluded.ingress,
        public_name = excluded.public_name,
        routed      = excluded.routed,
        event_id    = excluded.event_id,
        finished_at = excluded.finished_at
    where (excluded.finished_at, excluded.event_id) > (dns_deployment.finished_at, dns_deployment.event_id);

-- name: UpsertProject :execrows
insert into dns_project (slug, project_id, present, supports_environments, event_id, occurred_at)
values (@slug, @project_id, @present, @supports_environments, @event_id, @occurred_at)
on conflict (slug) do update
    set project_id            = excluded.project_id,
        present               = excluded.present,
        supports_environments = excluded.supports_environments,
        event_id              = excluded.event_id,
        occurred_at           = excluded.occurred_at
    where (excluded.occurred_at, excluded.event_id) > (dns_project.occurred_at, dns_project.event_id);

-- name: ReachedHeadAt :one
select reached_head_at from dns_state where id = 1;

-- name: MarkReachedHead :exec
update dns_state set reached_head_at = @at where id = 1;

-- name: UpsertProjectSources :execrows
insert into dns_project_sources (slug, project_id, sources, event_id, occurred_at)
values (@slug, @project_id, @sources, @event_id, @occurred_at)
on conflict (slug) do update
    set project_id  = excluded.project_id,
        sources     = excluded.sources,
        event_id    = excluded.event_id,
        occurred_at = excluded.occurred_at
    where (excluded.occurred_at, excluded.event_id) > (dns_project_sources.occurred_at, dns_project_sources.event_id);

-- name: ListProjectSources :many
-- Every present project; sources is null while none are known for it. A project that was deleted
-- and made again under its slug has another id, and nothing of the old one counts.
select p.slug, s.sources
from dns_project p
left join dns_project_sources s on s.slug = p.slug and s.project_id = p.project_id
where p.present
order by p.slug;

-- name: ListSourceLists :many
select project, application, path, names, asked_at, tried_at, error
from dns_source_list
order by project, application, path;

-- name: StoreSourceList :exec
-- The list and the names it gives, in one statement: a name counts as given only with its list.
with stored as (
    insert into dns_source_list (project, application, path, names, asked_at, tried_at, error)
    values (@project, @application, @path, @names, @asked_at, @asked_at, '')
    on conflict (project, application, path) do update
        set names    = excluded.names,
            asked_at = excluded.asked_at,
            tried_at = excluded.tried_at,
            error    = ''
        where dns_source_list.asked_at is null or excluded.asked_at > dns_source_list.asked_at
    returning project
)
insert into dns_given_name (name, project, application, first_given_at)
select unnest(@given::text[]), @project, @application, @asked_at
from stored
on conflict (name) do nothing;

-- name: StoreSourceFailure :exec
-- A failed attempt: the list stays.
insert into dns_source_list (project, application, path, tried_at, error)
values (@project, @application, @path, @tried_at, @error)
on conflict (project, application, path) do update
    set tried_at = excluded.tried_at,
        error    = excluded.error
    where excluded.tried_at > dns_source_list.tried_at;

-- name: ListGivenNames :many
select name from dns_given_name order by name;

-- name: DeleteUnusedSourceLists :execrows
-- The lists of a project that is gone, and of a source no longer stated once every stated one has a
-- list.
delete from dns_source_list l
where not exists (select 1 from dns_project p where p.slug = l.project and p.present)
   or exists (
       select 1
       from dns_project p
       join dns_project_sources s on s.slug = p.slug and s.project_id = p.project_id
       where p.slug = l.project
         and not s.sources @> jsonb_build_array(jsonb_build_object('application', l.application, 'path', l.path))
         and not exists (
             select 1
             from jsonb_array_elements(s.sources) stated
             where not exists (
                 select 1
                 from dns_source_list g
                 where g.project = l.project
                   and g.application = stated ->> 'application'
                   and g.path = stated ->> 'path'
                   and g.names is not null)));
