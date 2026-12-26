-- name: GetImageBuild :one
select * from release_image_build where owner_ref = $1;

-- name: UpsertImageBuildLease :exec
-- Records the lease of a BUILDING image build (qits-3882). A null
-- credential_id keeps the stored one; a BUILT or FAILED row stays as it is.
-- digest, while the preparer pushes the image (qits-4267), is the digest its
-- build made, which the push compares before it exits 0; a null one keeps
-- the stored digest.
insert into release_image_build (owner_ref, request_id, version, generation, name, lease_id, credential_id, digest, state, created_at, updated_at)
values (@owner_ref, @request_id, @version, @generation, @name, @lease_id, @credential_id, coalesce(sqlc.narg('digest')::text, ''), 'BUILDING', clock_timestamp(), clock_timestamp())
on conflict (owner_ref) do update
set lease_id = excluded.lease_id,
    credential_id = coalesce(excluded.credential_id, release_image_build.credential_id),
    digest = coalesce(sqlc.narg('digest')::text, release_image_build.digest),
    state = 'BUILDING',
    updated_at = excluded.updated_at
where release_image_build.state not in ('BUILT', 'FAILED');

-- name: FinishImageBuild :exec
-- Records the outcome, BUILT or FAILED, of an image build (qits-3882), with
-- or without a row before it. A BUILT or FAILED row stays as it is.
insert into release_image_build (owner_ref, request_id, version, generation, name, lease_id, state, detail, digest, created_at, updated_at)
values (@owner_ref, @request_id, @version, @generation, @name, @lease_id, @state, @detail, @digest, clock_timestamp(), clock_timestamp())
on conflict (owner_ref) do update
set lease_id = coalesce(excluded.lease_id, release_image_build.lease_id),
    state = excluded.state,
    detail = excluded.detail,
    digest = excluded.digest,
    updated_at = excluded.updated_at
where release_image_build.state not in ('BUILT', 'FAILED');

-- name: ListBuildingImageBuilds :many
-- The BUILDING image builds of a request (qits-3959): the pipeline reads
-- back the memory of those that run in the request's own container.
select * from release_image_build where request_id = $1 and state = 'BUILDING' order by owner_ref;

-- name: ListBuildingImagePushes :many
-- The BUILDING image builds a preparer pushes, or is asked to (qits-5444):
-- what may run in a preparer and is no step.
select * from release_image_build where state = 'BUILDING' and lease_id like 'imgp-%' order by created_at, owner_ref;

-- name: ListMovedImageBuilds :many
-- The BUILDING image builds of a release worktree that moved on since
-- (qits-5444): its images are asked under its newest generation only, so
-- nothing asks for these any more.
select b.* from release_image_build b
join release_worktree w on w.request_id = b.request_id and w.kind = 'RELEASE' and w.name = b.version
where b.state = 'BUILDING' and b.generation < w.generation
order by b.created_at, b.owner_ref;

-- name: DeleteBuildingImageBuilds :many
-- Drops the BUILDING image builds of a request (qits-3959): a rerun of its
-- publish phase asks each of them again from the start. BUILT and FAILED
-- rows stay.
delete from release_image_build where request_id = $1 and state = 'BUILDING' returning *;

-- name: GetImageBuildByLease :one
-- The image build whose lease or command is lease_id now (qits-5234): a
-- reader's log cursor names it, and only a request's own is read.
select * from release_image_build where lease_id = @lease_id::text order by updated_at desc limit 1;

-- name: KeepImageBuildLog :exec
-- Keeps the log of an image build's command (qits-5234). A command that ran
-- again under its id replaces what was kept of it; with was_read false text
-- only says why nothing was read, and replaces nothing.
insert into release_image_build_log (request_id, version, generation, name, command, shared, text, stored_at)
values (@request_id, @version, @generation, @name, @command, @shared, @text, clock_timestamp())
on conflict (command, shared) do update
set text = excluded.text, stored_at = excluded.stored_at
where @was_read::boolean;

-- name: ListImageBuildLogs :many
-- The kept logs of the image builds the steps of a worktree's move waited
-- for, in the order the commands ended.
select l.name, l.version, l.command, l.text from release_image_build_log l
join release_worktree w on w.request_id = l.request_id and w.name = l.version
where w.id = @worktree_id and l.generation = @generation
order by l.id;

-- name: PruneImageBuildLogs :execrows
-- Deletes at most batch logs stored before the instant before, or past
-- max_bytes in all, counted from the newest. octet_length reads no text.
with logs as (
    select id, stored_at, sum(octet_length(text)) over (order by stored_at desc, id desc) as total
    from release_image_build_log
)
delete from release_image_build_log where id in (
    select logs.id from logs
    where logs.stored_at < @before::timestamptz or logs.total > @max_bytes::bigint
    order by logs.id
    limit @batch::int
);
