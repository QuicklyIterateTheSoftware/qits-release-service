-- The release requests whose containers are nodes-control's (qits-5342, internal/nodehome).

-- name: ListReleaseNodes :many
select * from release_node order by position;

-- name: LockReleaseNodes :exec
-- One writer of the list at a time; readers go on.
lock table release_node in share row exclusive mode;

-- name: DeleteReleaseNodes :exec
delete from release_node where not (node_id = any(@keep::text[]));

-- name: PutReleaseNode :exec
-- A node that was listed before keeps who added it, and when.
insert into release_node (node_id, node_name, position, added_at, added_by)
values (@node_id, @node_name, @position, @added_at, @added_by)
on conflict (node_id) do update set node_name = excluded.node_name, position = excluded.position;

-- name: ListNodeVolumes :many
-- Every place of a request on a node, those given back too while something is left.
select * from release_node_volume order by held_at, id;

-- name: GetNodeVolume :one
-- The place a request has.
select * from release_node_volume where work_key = $1 and left_at is null;

-- name: LockNode :exec
-- One placement on a node at a time, to the end of the transaction.
select pg_advisory_xact_lock(hashtextextended(current_schema() || ':release-node-place:' || @node_id::text, 0));

-- name: CountNodeVolumes :one
-- Those with a place there; left are the ones of the work key itself that are given
-- back and not gone yet.
select count(*) filter (where left_at is null)::int as held,
       count(*) filter (where left_at is not null and work_key = @work_key::text)::int as left
from release_node_volume where node_id = @node_id;

-- name: AddNodeVolume :exec
insert into release_node_volume (work_key, node_id, node_name, requires, held_at) values (@work_key, @node_id, @node_name, @requires::text[], @held_at);

-- name: LeaveNodeVolume :many
-- The request gives its place back; its containers end with it.
with gone as (
    update release_node_volume set left_at = @now::timestamptz where work_key = @work_key and left_at is null returning id
), ended as (
    update release_node_container set ending_at = coalesce(ending_at, @now::timestamptz),
        ending_why = case when ending_at is null then 'the request left the node' else ending_why end
    where volume_id in (select id from gone)
)
select id from gone;

-- name: LoseNodeVolume :many
-- The node was away for too long: the place is lost, and its containers are given up. It
-- answers the place also when it had no container.
with lost as (
    update release_node_volume v set lost = true
    where v.id = @id and v.left_at is null and not v.lost and v.away_since is not null and v.away_since <= @before::timestamptz
    returning v.id
), ended as (
    update release_node_container set ending_at = coalesce(ending_at, @now::timestamptz),
        ending_why = case when ending_at is null then 'its node was away for too long' else ending_why end
    where volume_id in (select id from lost)
)
select id from lost;

-- name: SeeNodeAway :exec
-- Its node is away. A look that is older than @stale says nothing about the time since.
update release_node_volume
set away_since = case when away_since is null or away_seen < @stale::timestamptz then @now::timestamptz else away_since end, away_seen = @now::timestamptz
where id = @id and left_at is null;

-- name: ListVolumesWithACommand :many
-- The places whose request has a command with no stored end in one of these preparers: a
-- step's, or the push of an image. What such a command is called is stored before it starts.
-- One whose end nobody heard of counts as long as in CountNodeCommands.
select v.id from release_node_volume v
join release_volume w on w.work_key = v.work_key
where v.left_at is null and exists (
    select 1 from release_daemon_step d
    where d.lease_id = any(@preparers::text[]) and d.ended_at is null and not (d.state = 'OFFERED' and d.unheld_at is not null)
      and coalesce(d.started_at, d.offered_at, d.created_at) > clock_timestamp() - make_interval(secs => sqlc.arg('longest_seconds')::int)
      and (exists (select 1 from release_step_run s where s.request_id = w.request_id and s.owner_ref = d.key)
        or exists (select 1 from release_image_build b where b.request_id = w.request_id and b.lease_id = d.key)));

-- name: SeeNodeBack :exec
update release_node_volume set away_since = null, away_seen = null where id = @id and away_since is not null and not lost;

-- name: RankNodeVolume :execrows
update release_node_volume set priority = @priority where id = (select volume_id from release_node_container where container_id = @container_id and ending_at is null);

-- name: DeleteLeftNodeVolume :execrows
-- The last thing of a request that left the node.
delete from release_node_volume v where v.id = @id and v.left_at is not null
  and not exists (select 1 from release_node_container c where c.volume_id = v.id);

-- name: HasReleaseVolumeAt :one
-- Whether the request holds a volume now, and its name: a directory's of the nodes
-- begins with a slash.
select volume_name, target_id from release_volume where work_key = $1 and volume_name is not null and state = 'HELD';

-- name: HeldReleaseVolume :one
-- The name of the volume that the request has or gives back (HasReleaseVolumeAt says the rest).
select volume_name from release_volume where work_key = $1;

-- name: ListNodeContainers :many
select c.*, v.work_key, v.node_id, v.node_name, v.requires, v.held_at, v.priority, v.peak_mb, v.failures, v.failed_at, v.lost, v.left_at
from release_node_container c join release_node_volume v on v.id = c.volume_id order by c.created_at, c.container_id;

-- name: GetNodeContainer :one
select c.*, v.work_key, v.node_id, v.node_name, v.requires, v.held_at, v.priority, v.peak_mb, v.failures, v.failed_at, v.lost, v.left_at
from release_node_container c join release_node_volume v on v.id = c.volume_id where c.container_id = $1;

-- name: GetNodeContainerOf :one
select c.*, v.work_key, v.node_id, v.node_name, v.requires, v.held_at, v.priority, v.peak_mb, v.failures, v.failed_at, v.lost, v.left_at
from release_node_container c join release_node_volume v on v.id = c.volume_id where c.owner_ref = $1;

-- name: AddNodeContainer :execrows
-- Nothing when another process was faster, or the request left the node meanwhile.
insert into release_node_container (container_id, volume_id, owner_ref, request, created_at)
select @container_id, v.id, @owner_ref, @request, @created_at::timestamptz
from release_node_volume v where v.id = @volume_id and v.left_at is null and not v.lost for share
on conflict (owner_ref) do nothing;

-- name: EndLeftNodeContainers :execrows
-- One that was stored while its request left.
update release_node_container c set ending_at = @now::timestamptz, ending_why = 'the request left the node'
from release_node_volume v where v.id = c.volume_id and (v.left_at is not null or v.lost) and c.ending_at is null;

-- name: AskNodeContainer :execrows
-- Right before nodes-control is asked for it; nothing when it is to end, or was taken.
update release_node_container set requested_at = @now::timestamptz where container_id = @container_id and ending_at is null and generation is null;

-- name: TakeNodeContainer :execrows
-- nodes-control has it. Nothing when another process wrote that down already.
update release_node_container set generation = @generation::bigint, unfit_since = null, room_mb = null, room_at = null
where container_id = @container_id and generation is null;

-- name: HoldNodeContainer :one
-- nodes-control does not have it, for want of room (@room_mb), as its node is unfit, or for
-- another reason. No row when it was taken meanwhile: then what was heard is old.
update release_node_container set room_mb = sqlc.narg('room_mb')::int,
    room_at = case when sqlc.narg('room_mb')::int is not null then @now::timestamptz end,
    unfit_since = case when @unfit::boolean then coalesce(unfit_since, @now::timestamptz) end
where container_id = @container_id and generation is null
returning unfit_since;

-- name: EndNodeContainer :execrows
update release_node_container set ending_at = @now::timestamptz, ending_why = @why where container_id = @container_id and ending_at is null;

-- name: CountNodeFailure :exec
update release_node_volume set failures = failures + 1, failed_at = @now::timestamptz, failed_why = @why where id = @id;

-- name: ClearNodeFailures :exec
update release_node_volume set failures = 0, failed_at = null, failed_why = '' where id = @id and failures > 0;

-- name: DeleteNodeContainer :exec
with gone as (delete from release_node_memory m where m.container_id = @container_id)
delete from release_node_container c where c.container_id = @container_id;

-- name: ListNodeMemory :many
select * from release_node_memory where node_id = $1;

-- name: GetNodeMemory :one
select * from release_node_memory where container_id = $1;

-- name: AskNodeMemory :one
-- asked_at stays while it asks for as much or more: its turn is by when it began.
insert into release_node_memory (container_id, node_id, preparer, asked_mb, asked_at)
values (@container_id, @node_id, @preparer, @asked_mb, @now::timestamptz)
on conflict (container_id) do update
set asked_mb = excluded.asked_mb,
    asked_at = case when excluded.asked_mb <= release_node_memory.asked_mb then release_node_memory.asked_at else excluded.asked_at end,
    refused = case when excluded.asked_mb = release_node_memory.asked_mb then release_node_memory.refused else '' end,
    needed_mb = case when excluded.asked_mb = release_node_memory.asked_mb then release_node_memory.needed_mb end,
    tried_at = case when excluded.asked_mb = release_node_memory.asked_mb then release_node_memory.tried_at end
returning *;

-- name: RaiseNodePeak :exec
update release_node_volume v set peak_mb = greatest(v.peak_mb, @mb::int)
where v.id = (select c.volume_id from release_node_container c where c.container_id = @container_id);

-- name: TookNodeMemory :exec
-- nodes-control took a limit under that number.
update release_node_memory set change = @change::bigint, set_mb = @set_mb where container_id = @container_id and change <= @change::bigint;

-- name: SayNodeMemory :exec
-- Why an ask waits, or '' once it does not. tried_at only when nodes-control was asked.
update release_node_memory set refused = @refused, needed_mb = sqlc.narg('needed_mb')::bigint,
    tried_at = case when @tried::boolean then @now::timestamptz else tried_at end
where container_id = @container_id;

-- name: DeleteStrayNodeMemory :exec
-- Of preparers that are none any more.
delete from release_node_memory where preparer and node_id = @node_id and not (container_id = any(@keep::text[]));

-- name: ListLeaseHomeTargets :many
-- The nodes where a request still has a container in a lease.
select distinct v.target_id::text as target_id from release_container c join release_volume v on v.request_id = c.request_id
where c.state = 'LIVE' and c.container_id is not null and v.target_id is not null
  and not exists (select 1 from release_node_container n where n.container_id = c.container_id);

-- name: CountLeaseHomeRequests :many
-- How many requests still have a container in a lease, by node.
select v.target_id::text as target_id, count(distinct v.request_id)::int as requests
from release_container c join release_volume v on v.request_id = c.request_id
where c.state = 'LIVE' and c.container_id is not null and v.target_id is not null
  and not exists (select 1 from release_node_container n where n.container_id = c.container_id)
group by v.target_id;

-- name: ListAllNodeMemory :many
select * from release_node_memory;
