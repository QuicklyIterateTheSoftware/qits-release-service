-- What a release has on a node of nodes-control (qits-5342, internal/releasefiles).

-- name: AddNodeDirectory :exec
insert into release_node_directory (id, node_id, work_key, created_at) values (@id, @node_id, @work_key, @created_at)
on conflict (node_id, work_key) where ended_at is null do nothing;

-- name: GetNodeDirectory :one
select * from release_node_directory where node_id = $1 and work_key = $2 and ended_at is null;

-- name: ListEndedNodeDirectories :many
-- To be deleted on a node, those first that are still in the way.
select * from release_node_directory
where node_id = @node_id and ended_at is not null and (sqlc.narg('work_key')::text is null or work_key = sqlc.narg('work_key')::text)
order by moved_at is not null, ended_at, id;

-- name: ListDirectoryNodes :many
select distinct node_id from release_node_directory order by node_id;

-- name: MadeNodeDirectory :exec
update release_node_directory set made_at = @made_at::timestamptz, problem = '' where id = @id;

-- name: SeeNodeDirectory :exec
-- What the next container of the request can mount.
update release_node_directory set git_objects = @git_objects, socket = @socket where id = @id;

-- name: EndNodeDirectory :execrows
update release_node_directory set ended_at = @ended_at::timestamptz where node_id = @node_id and work_key = @work_key and ended_at is null;

-- name: MovedNodeDirectory :exec
update release_node_directory set moved_at = coalesce(moved_at, @moved_at::timestamptz), problem = '' where id = @id;

-- name: FailNodeDirectory :exec
update release_node_directory set problem = @problem where id = @id;

-- name: DeleteNodeDirectory :exec
delete from release_node_directory where id = $1 and ended_at is not null;

-- name: NodeContainerSocket :one
-- Whether a request's container mounts the socket of its node's image builder. No row:
-- it is no container of nodes-control. A build of one that ended may still have to be ended.
select d.socket
from release_container c
join release_volume v on v.request_id = c.request_id
join release_node_directory d on d.work_key = v.work_key and d.node_id = v.target_id
where c.container_id = @container_id::text
order by d.ended_at is null desc, d.ended_at desc limit 1;

-- name: ListNodeContainers :many
select * from release_node_container order by node_id, kind;

-- name: GetNodeContainer :one
select * from release_node_container where node_id = $1 and kind = $2;

-- name: FindNodeContainer :one
select * from release_node_container where container_id = $1;

-- name: AddNodeContainer :exec
insert into release_node_container (node_id, kind, node_name, container_id) values (@node_id, @kind, @node_name, @container_id)
on conflict (node_id, kind) do nothing;

-- name: SeeNodeContainer :exec
-- What nodes-control says of it now. While it waits after a refusal, that is the problem.
update release_node_container
set state = @state, problem = case when retry_at > @now::timestamptz then problem else @problem::text end
where container_id = @container_id;

-- name: ProveNodeImage :exec
update release_node_container set proven_image = image, failed_image = '', failed_at = null
where container_id = @container_id and request_hash = @request_hash and (proven_image <> image or failed_image <> '');

-- name: FailNodeImage :exec
update release_node_container set failed_image = image, failed_at = @failed_at::timestamptz
where container_id = @container_id and image <> proven_image;

-- name: WantNodeContainer :one
-- Notes the request as it should be now, and since when it is so.
update release_node_container
set wanted_since = case when wanted_hash = @wanted_hash then wanted_since else @now::timestamptz end, wanted_hash = @wanted_hash
where container_id = @container_id
returning *;

-- name: SetNodeContainerExchanging :exec
update release_node_container set exchanging = @exchanging where container_id = @container_id;

-- name: AskNodeContainer :exec
-- Right before nodes-control is asked for it.
update release_node_container set requested_at = @requested_at::timestamptz where container_id = @container_id;

-- name: AcceptNodeContainer :exec
-- nodes-control took the request. A command starts once a container of it is connected.
update release_node_container
set request_hash = @request_hash, image = @image, exchanging = false, state = @state, problem = @problem, retry_at = sqlc.narg('retry_at')::timestamptz
where container_id = @container_id;

-- name: RefuseNodeContainer :exec
update release_node_container set problem = @problem, retry_at = sqlc.narg('retry_at')::timestamptz where container_id = @container_id;

-- name: SweptNodeCaches :exec
update release_node_container set swept_at = @swept_at::timestamptz where container_id = @container_id;

-- name: RenewNodeContainer :execrows
-- The container was given up: the node gets another one.
update release_node_container
set container_id = @new_id, requested_at = null, request_hash = '', wanted_hash = '', wanted_since = null, exchanging = false,
    state = '', problem = '', retry_at = null
where container_id = @container_id;

-- name: DeleteNodeContainer :exec
delete from release_node_container where container_id = $1;

-- name: CountNodeCommands :one
-- The commands that run in a container, or may have been taken by its step daemon. One
-- whose end nobody heard of does not hold up an exchange for ever (qits-5444).
select count(*) from release_daemon_step
where lease_id = sqlc.arg('container_id') and ended_at is null
  and (state = 'RUNNING' and coalesce(started_at, offered_at, created_at) > clock_timestamp() - make_interval(secs => sqlc.arg('longest_seconds')::int)
    or state = 'OFFERED' and unheld_at is null and coalesce(offered_at, created_at) > clock_timestamp() - interval '30 seconds');
