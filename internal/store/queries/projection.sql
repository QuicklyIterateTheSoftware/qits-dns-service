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

-- name: ListDeployments :many
select environment, application, host, exposure, ingress, public_name, routed
from dns_deployment
order by environment, application;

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

-- name: ListProjects :many
select slug, supports_environments
from dns_project
where present
order by slug;

-- name: UpsertTunnel :execrows
insert into dns_tunnel (application, tunnel_address, event_id, occurred_at)
values (@application, @tunnel_address, @event_id, @occurred_at)
on conflict (application) do update
    set tunnel_address = excluded.tunnel_address,
        event_id       = excluded.event_id,
        occurred_at    = excluded.occurred_at
    where (excluded.occurred_at, excluded.event_id) > (dns_tunnel.occurred_at, dns_tunnel.event_id);

-- name: NewestTunnel :one
select tunnel_address
from dns_tunnel
order by occurred_at desc, event_id desc
limit 1;

-- name: ReachedHeadAt :one
select reached_head_at from dns_state where id = 1;

-- name: MarkReachedHead :exec
update dns_state set reached_head_at = @at where id = 1;
