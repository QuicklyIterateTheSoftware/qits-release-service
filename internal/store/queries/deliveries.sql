-- name: GetBranchDelivery :one
select project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
from branch_delivery
where repo_id = $1 and branch = $2;

-- name: UpsertBranchDelivery :exec
insert into branch_delivery (
    project_id, project_slug, repo_id, repo_name, branch, step,
    request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
) values (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10, $11, $12, $13
)
on conflict (repo_id, branch) do update set
    project_id = excluded.project_id,
    project_slug = coalesce(excluded.project_slug, branch_delivery.project_slug),
    repo_name = excluded.repo_name,
    step = excluded.step,
    request_id = excluded.request_id,
    qualified_id = excluded.qualified_id,
    fold_sha = excluded.fold_sha,
    fold_attempt = excluded.fold_attempt,
    run_id = excluded.run_id,
    version = excluded.version,
    changed_at = excluded.changed_at;

-- name: ListBranchDeliveriesByBranch :many
select project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
from branch_delivery
where branch = $1
order by repo_name, repo_id;

-- name: ListBranchDeliveriesOfFamily :many
-- The branch and every <branch>-<suffix>, in every project.
select project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
from branch_delivery
where branch = sqlc.arg(branch)::text
   or (starts_with(branch, sqlc.arg(branch)::text || '-') and length(branch) > length(sqlc.arg(branch)::text) + 1)
order by project_id, repo_name, repo_id, branch;

-- name: ListBranchDeliveriesByProjectAndBranch :many
select project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
from branch_delivery
where branch = $1 and (project_id = $2 or project_slug = $2)
order by repo_name, repo_id;

-- name: ListBranchDeliveriesOfRequest :many
select project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, fold_attempt, run_id, version, changed_at
from branch_delivery
where request_id = $1
order by branch;
