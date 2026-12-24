-- name: ClaimParityAction :one
-- Claims an entry's action of one kind; no row when it is claimed already.
insert into release_parity_action (project_id, provider, operation_id, made_by, kind, state, reason, actor, created_at, updated_at)
values (@project_id, @provider, @operation_id, @made_by, @kind, 'pending', @reason, @actor, @at, @at)
on conflict do nothing
returning *;

-- name: GetParityAction :one
select * from release_parity_action
where project_id = @project_id and provider = @provider and operation_id = @operation_id and made_by = @made_by and kind = @kind;

-- name: RetakeParityAction :one
-- Takes over a pending claim that went stale (its attempt died), only while
-- it is still the claim that was read.
update release_parity_action set reason = @reason, actor = @actor, created_at = @at, updated_at = @at
where project_id = @project_id and provider = @provider and operation_id = @operation_id and made_by = @made_by and kind = @kind
  and state = 'pending' and created_at = @was
returning *;

-- name: DropParityAction :exec
-- Drops a pending claim whose outside call failed, so a retry starts clean.
delete from release_parity_action
where project_id = @project_id and provider = @provider and operation_id = @operation_id and made_by = @made_by and kind = @kind
  and state = 'pending';

-- name: FinishParityAction :one
update release_parity_action set state = 'done', ticket = @ticket, repo_id = @repo_id, branch = @branch, commit_sha = @commit_sha,
    request_id = @request_id, request_qualified_id = @request_qualified_id, updated_at = @at
where project_id = @project_id and provider = @provider and operation_id = @operation_id and made_by = @made_by and kind = @kind
returning *;

-- name: ListParityActions :many
-- The project's actions, with the name of the repository an ignore changed:
-- its request has it.
select sqlc.embed(a), r.repo_name
from release_parity_action a left join release_request r on r.id = a.request_id
where a.project_id = @project_id order by a.provider, a.operation_id, a.made_by, a.kind;
