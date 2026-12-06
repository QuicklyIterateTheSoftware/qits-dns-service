-- name: ListTargets :many
select application, environment, target, reason, set_by, set_at
from dns_target
order by application, environment;

-- name: PutTarget :exec
insert into dns_target (application, environment, target, reason, set_by, set_at)
values (@application, @environment, @target, @reason, @set_by, @set_at)
on conflict (application, environment) do update
    set target = excluded.target,
        reason = excluded.reason,
        set_by = excluded.set_by,
        set_at = excluded.set_at;

-- name: DeleteTarget :exec
delete from dns_target where application = @application and environment = @environment;
