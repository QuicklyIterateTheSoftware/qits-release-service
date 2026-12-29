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

-- name: EndForgottenNodeDirectories :execrows
-- A Prepare that ended after its request left the node made a directory that nobody ends:
-- the row of the request on the node is there before the directory is, until after its end.
update release_node_directory d set ended_at = @now::timestamptz
where d.node_id = @node_id and d.ended_at is null and d.created_at < @before::timestamptz
  and not exists (select 1 from release_node_volume v where v.node_id = d.node_id and v.work_key = d.work_key);

-- name: GetNodeDirectoryByID :one
select * from release_node_directory where id = $1;

-- name: LargestStepMemory :one
-- The most memory, in MB, that a step of the repository's latest requests asked for.
select coalesce(max(s.memory_mb), 0)::int
from release_step_run s
where s.request_id in (
    select r.id from release_request r
    where r.repo_id = (select o.repo_id from release_volume v join release_request o on o.id = v.request_id where v.work_key = @work_key::text limit 1)
    order by r.created_at desc limit 20);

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

-- name: ListNodeStandings :many
select * from release_node_standing order by node_id, kind;

-- name: GetNodeStanding :one
select * from release_node_standing where node_id = $1 and kind = $2;

-- name: FindNodeStanding :one
select * from release_node_standing where container_id = $1;

-- name: AddNodeStanding :exec
insert into release_node_standing (node_id, kind, node_name, container_id) values (@node_id, @kind, @node_name, @container_id)
on conflict (node_id, kind) do nothing;

-- name: SeeNodeStanding :exec
-- What nodes-control says of it now. While it waits after a refusal, that is the problem.
update release_node_standing
set state = @state, problem = case when retry_at > @now::timestamptz then problem else @problem::text end
where container_id = @container_id;

-- name: ProveNodeImage :exec
update release_node_standing set proven_image = image, failed_image = '', failed_at = null
where container_id = @container_id and request_hash = @request_hash and (proven_image <> image or failed_image <> '');

-- name: FailNodeImage :exec
update release_node_standing set failed_image = image, failed_at = @failed_at::timestamptz
where container_id = @container_id and image <> proven_image;

-- name: WantNodeStanding :one
-- Notes the request as it should be now, and since when it is so.
update release_node_standing
set wanted_since = case when wanted_hash = @wanted_hash then wanted_since else @now::timestamptz end, wanted_hash = @wanted_hash
where container_id = @container_id
returning *;

-- name: SetNodeStandingExchanging :exec
update release_node_standing set exchanging = @exchanging where container_id = @container_id;

-- name: AskNodeStanding :exec
-- Right before nodes-control is asked for it.
update release_node_standing set requested_at = @requested_at::timestamptz where container_id = @container_id;

-- name: AcceptNodeStanding :exec
-- nodes-control took the request. A command starts once a container of it is connected.
update release_node_standing
set request_hash = @request_hash, image = @image, exchanging = false, state = @state, problem = @problem, retry_at = sqlc.narg('retry_at')::timestamptz
where container_id = @container_id;

-- name: RefuseNodeStanding :exec
update release_node_standing set problem = @problem, retry_at = sqlc.narg('retry_at')::timestamptz where container_id = @container_id;

-- name: SweptNodeCaches :exec
update release_node_standing set swept_at = @swept_at::timestamptz where container_id = @container_id;

-- name: RenewNodeStanding :execrows
-- The container was given up: the node gets another one.
update release_node_standing
set container_id = @new_id, requested_at = null, request_hash = '', wanted_hash = '', wanted_since = null, exchanging = false,
    state = '', problem = '', retry_at = null
where container_id = @container_id;

-- name: DeleteNodeStanding :exec
delete from release_node_standing where container_id = $1;

-- name: CountNodeCommands :one
-- The commands that run in a container, or may have been taken by its step daemon. One
-- whose end nobody heard of does not hold up an exchange for ever (qits-5444).
select count(*) from release_daemon_step
where lease_id = sqlc.arg('container_id') and ended_at is null
  and (state = 'RUNNING' and coalesce(started_at, offered_at, created_at) > clock_timestamp() - make_interval(secs => sqlc.arg('longest_seconds')::int)
    or state = 'OFFERED' and unheld_at is null and coalesce(offered_at, created_at) > clock_timestamp() - interval '30 seconds');

-- name: JoinNodeCommand :one
-- The run of a command that somebody waits for already, or else the new one.
insert into release_node_command as c (container_id, command, run, begun_at) values (@container_id, @command, @run, @begun_at)
on conflict (container_id, command) do update set run = c.run
returning run;

-- name: SeeNodeCommandRun :one
-- It runs on though a caller stops waiting for it: since when that is so.
update release_node_command set running_since = coalesce(running_since, @now::timestamptz)
where container_id = @container_id and command = @command and run = @run
returning running_since::timestamptz;

-- name: EndNodeCommand :exec
-- The end of the run was read. Only of this one: another reader may have ended it, and
-- the next one may be under way.
delete from release_node_command where container_id = @container_id and command = @command and run = @run;

-- name: DropNodeCommands :many
-- Runs that nobody came back for, such as of a request that ended meanwhile.
delete from release_node_command where container_id = @container_id and begun_at < @before::timestamptz
returning command, run;
