-- The shared image builders of the nodes (qits-5760, internal/imagebuilder).

-- name: ListImageBuilders :many
select b.*, (select count(*) from release_shared_build i where i.container_id = b.container_id and i.ended_at is null)::int as builds
from release_image_builder b order by b.node_name, b.node_id;

-- name: ListWantedImageBuilders :many
-- The memory of the builders that stand on the nodes that are switched on. accepted is
-- false while nodes-control has not taken the container yet.
select node_id, container_id, memory_mb, (request_hash is not null)::boolean as accepted from release_image_builder where enabled;

-- name: GetImageBuilder :one
select * from release_image_builder where node_id = $1;

-- name: HasImageBuilderContainer :one
-- Also a standing container of internal/releasefiles: neither is a lease of qits-system.
select (exists (select 1 from release_image_builder b where b.container_id = $1)
    or exists (select 1 from release_node_standing n where n.container_id = $1))::boolean;

-- name: EnableImageBuilder :exec
-- Switches a node on, or changes its memory. A row that is there keeps its
-- container. container_id is the one of a new row.
insert into release_image_builder (node_id, node_name, enabled, memory_mb, changed_at, changed_by, container_id)
values (@node_id, @node_name, true, coalesce(sqlc.narg('memory_mb')::int, @default_mb::int), @changed_at, @changed_by, @container_id)
on conflict (node_id) do update
set node_name = excluded.node_name, enabled = true, changed_at = excluded.changed_at, changed_by = excluded.changed_by,
    memory_mb = coalesce(sqlc.narg('memory_mb')::int, release_image_builder.memory_mb), retry_at = null;

-- name: DisableImageBuilder :execrows
update release_image_builder set enabled = false, changed_at = @changed_at, changed_by = @changed_by, retry_at = null
where node_id = @node_id;

-- name: WantImageBuilder :one
-- Notes the request as it should be now, and since when it is so.
update release_image_builder
set wanted_since = case when wanted_hash = @wanted_hash::text then wanted_since else @now::timestamptz end,
    wanted_hash = @wanted_hash::text
where node_id = @node_id and container_id = @container_id
returning *;

-- name: SetImageBuilderCache :exec
update release_image_builder set image_cache = @image_cache where node_id = @node_id;

-- name: LockImageBuilder :one
-- Held to the end of the transaction: a build is let in, or the builder is taken
-- for an exchange, never both.
select * from release_image_builder where node_id = $1 for update;

-- name: SetImageBuilderExchanging :exec
update release_image_builder
set exchanging = @exchanging::boolean, exchanging_since = case when @exchanging::boolean then coalesce(exchanging_since, @now::timestamptz) end
where node_id = @node_id and container_id = @container_id;

-- name: EndImageBuilder :exec
-- It is about to be given up: no build starts in it any more, whatever the setting says.
update release_image_builder set ending = true where node_id = @node_id and container_id = @container_id;

-- name: AddImageBuilderKey :exec
insert into release_image_builder_key (container_id, ca_cert, ca_key, cert, key) values (@container_id, @ca_cert, @ca_key, @cert, @key)
on conflict (container_id) do nothing;

-- name: GetImageBuilderKey :one
select * from release_image_builder_key where container_id = $1;

-- name: DeleteImageBuilderKey :exec
delete from release_image_builder_key where container_id = $1;

-- name: OpenSharedBuildKey :one
-- What a build in a builder needs to get in, and the project whose cache it uses.
select k.*, r.project_id
from release_shared_build i
join release_image_builder_key k on k.container_id = i.container_id
join release_request r on r.id = i.request_id
where i.lease_id = @lease_id and i.build_id = @build_id and i.ended_at is null;

-- name: CountOpenSharedBuilds :one
select count(*) from release_shared_build where container_id = $1 and ended_at is null;

-- name: AskImageBuilder :execrows
-- Right before nodes-control is asked for the container. Nothing when the node was
-- switched off meanwhile.
update release_image_builder set requested_at = @requested_at::timestamptz where node_id = @node_id and container_id = @container_id and enabled;

-- name: AcceptImageBuilder :exec
-- nodes-control took the request. The container has no address until it runs.
update release_image_builder
set request_hash = @request_hash::text, socket = @socket, exchanging = false, state = @state, problem = @problem, address = '', retry_at = null,
    exchanging_since = coalesce(exchanging_since, @now::timestamptz)
where node_id = @node_id and container_id = @container_id;

-- name: RefuseImageBuilder :exec
-- nodes-control refused something, or could not be asked. It keeps its state.
update release_image_builder set problem = @problem, retry_at = sqlc.narg('retry_at')::timestamptz
where node_id = @node_id and container_id = @container_id;

-- name: SeeImageBuilder :exec
-- What nodes-control says of the container now. Without an address it keeps the one it has.
-- While it waits after a refusal, the refusal is the problem.
-- exchanging_since ends with any address, on purpose also with the old one of a builder that
-- is to be exchanged and waits for its last builds. That can take an hour, and no build is to
-- wait for it: the time counts from when the container is really away (AcceptImageBuilder).
update release_image_builder
set state = @state, address = coalesce(sqlc.narg('address')::text, address), problem = case when retry_at > @now::timestamptz then problem else @problem::text end,
    exchanging_since = case when coalesce(sqlc.narg('address')::text, address) = '' then exchanging_since end
where node_id = @node_id and container_id = @container_id;

-- name: RenewImageBuilder :execrows
-- The container was given up behind this service's back: a new one, by a new id.
update release_image_builder
set container_id = @new_id, request_hash = null, requested_at = null, exchanging = false, ending = false, state = '', address = '', retry_at = null,
    cleaned_at = null, clean_asked_at = null, clean_retry_at = null, clean_result = '', disk_bytes = 0, oom_kills = 0
where node_id = @node_id and container_id = @container_id;

-- name: DeleteImageBuilder :execrows
-- Only while the node is still switched off.
delete from release_image_builder where node_id = @node_id and container_id = @container_id and not enabled;

-- name: DeleteSharedBuildsOf :exec
delete from release_shared_build where container_id = $1;

-- name: SharedBuildPlace :one
-- The request of a release container and the node that holds its volume.
select c.request_id, v.target_id
from release_container c join release_volume v on v.request_id = c.request_id
where c.container_id = @lease_id::text;

-- name: GetSharedBuild :one
select * from release_shared_build where lease_id = @lease_id and build_id = @build_id;

-- name: BeginSharedBuild :exec
insert into release_shared_build (lease_id, build_id, container_id, request_id, image, started_at)
values (@lease_id, @build_id, @container_id, @request_id, @image, @started_at);

-- name: ForgetSharedBuild :exec
delete from release_shared_build where lease_id = @lease_id and build_id = @build_id and ended_at is null;

-- name: EndSharedBuild :many
-- Answers the builder whose clean-up is owed now; nothing for a build that ended
-- already or never ran in one.
with ended as (
    update release_shared_build set ended_at = @ended_at::timestamptz
    where lease_id = @lease_id and build_id = @build_id and ended_at is null
    returning container_id
)
update release_image_builder b set clean_asked_at = @ended_at::timestamptz
from ended where b.container_id = ended.container_id
returning b.node_id;

-- name: EndStraySharedBuilds :execrows
-- The builds whose step is gone, or over with its end said: nobody ends them any
-- more. A step's row is there before its build begins (BeginDaemonBuild).
update release_shared_build i set ended_at = @now::timestamptz
where i.container_id = @container_id and i.ended_at is null and i.started_at < @before::timestamptz
  and not exists (
    select 1 from release_daemon_step s
    where s.lease_id = i.lease_id and s.build_begun_at is not null and s.build_ended_at is null
      and i.build_id = case when s.build_seq > 1 then s.key || '.' || s.build_seq else s.key end);

-- name: ListSharedBuilds :many
-- The builds in a builder, oldest first, each with whether its request is open.
select i.*, exists (
    select 1 from release_request r where r.id = i.request_id and r.state not in ('WITHDRAWN', 'FINALIZED', 'OBSOLETE')) as open
from release_shared_build i where i.container_id = $1 order by i.started_at, i.lease_id, i.build_id;

-- name: NoteSharedBuild :exec
update release_shared_build set layers = @layers, reused = @reused where lease_id = @lease_id and build_id = @build_id and ended_at is not null;

-- name: DeleteSharedBuild :exec
delete from release_shared_build where lease_id = @lease_id and build_id = @build_id and ended_at is not null;

-- name: AskImageClean :exec
-- A clean-up is owed on a node, or with no node on every one.
update release_image_builder set clean_asked_at = @asked_at::timestamptz
where sqlc.narg('node_id')::text is null or node_id = sqlc.narg('node_id')::text;

-- name: DoneImageClean :exec
-- The clean-up that asked_at owed is done; one asked for since is still owed.
update release_image_builder
set clean_asked_at = case when clean_asked_at = @asked_at::timestamptz then null else clean_asked_at end,
    clean_retry_at = null, cleaned_at = @cleaned_at::timestamptz, clean_result = @clean_result
where node_id = @node_id and container_id = @container_id;

-- name: FailImageClean :exec
update release_image_builder set clean_retry_at = @retry_at::timestamptz, clean_result = @clean_result
where node_id = @node_id and container_id = @container_id;

-- name: LookedAtImageStore :exec
update release_image_builder set disk_bytes = @disk_bytes, oom_kills = @oom_kills where node_id = @node_id and container_id = @container_id;

-- name: ListImagePins :many
select * from release_image_pins order by source;

-- name: SaveImagePins :exec
insert into release_image_pins (source, pins, read_at) values (@source, @pins, @read_at)
on conflict (source) do update set pins = excluded.pins, read_at = excluded.read_at;
