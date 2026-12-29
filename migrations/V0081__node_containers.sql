-- qits-5342: release requests whose containers are nodes-control's, beside those in
-- leases of qits-system (internal/nodehome).
--
-- release_node is the list of nodes where a new request gets its containers from
-- nodes-control. It is empty: nothing changes for any node. node_id is the id of the
-- node's target in qits-system.
--
-- release_node_volume is the place of a request on such a node: its home, for as long as
-- it stays there, also when the node was taken off the list since.
--   requires    the capabilities that its release.yml asks for
--   held_at     when it was placed there
--   peak_mb     the most memory it asked for at once
--   failures    how many of its containers in a row never ran, the last at failed_at,
--               for failed_why
--   away_since  its node is away since then, as last seen at away_seen
--   lost        given up, as the node was away for too long: the request has to go elsewhere
--   left_at     given back; the row goes with its last container
--
-- release_node_container is a container of a request at nodes-control. container_id is
-- stored before it is asked for.
--   request       what was asked, without anything secret: a lost answer is repaired by
--                 asking for exactly the same again
--   requested_at  right before it was asked for last
--   generation    the one nodes-control took; null until then. Another one is not ours
--   unfit_since   since when nodes-control says that the node is there and cannot run it
--   room_mb       the memory that it waits for before nodes-control takes it, as last seen
--                 at room_at; null when it waits for no room
--   ending_at     to be given up, for ending_why, until nodes-control does not know it
--
-- release_node_memory is the memory that is asked for a container, those of the nodes'
-- preparers too. An ask that nodes-control refused is kept nowhere but here.
--   asked_at   since when it asks for more than it has
--   refused    why it waits, for people; tried_at when nodes-control was asked last, and
--              needed_mb the free memory that it named then
--   set_mb     the limit that nodes-control took last, and change its number: what is read
--              with a lower number is from before it
--
-- release_step_run.wait_room_mb is the memory that a waiting step needs of its node, null
-- when it waits for something else, or in a lease, whose words say it.
--
-- New tables and a column that may be null: the previous binary names none of them. It must not come back while
-- a row is in release_node_volume, as it would look for these requests at qits-system.
set local lock_timeout = '5s';

create table release_node (
    node_id   varchar(64)  primary key,
    node_name varchar(200) not null,
    position  integer      not null,
    added_at  timestamptz  not null,
    added_by  varchar(200) not null
);

create table release_node_volume (
    id         bigserial    primary key,
    work_key   varchar(100) not null,
    node_id    varchar(64)  not null,
    node_name  varchar(200) not null,
    requires   text[]       not null,
    held_at    timestamptz  not null,
    priority   integer      not null default 0,
    peak_mb    integer      not null default 0,
    failures   integer      not null default 0,
    failed_at  timestamptz,
    failed_why varchar(1000) not null default '',
    away_since timestamptz,
    away_seen  timestamptz,
    lost       boolean      not null default false,
    left_at    timestamptz
);

create unique index uk_release_node_volume_live on release_node_volume (work_key) where left_at is null;

create table release_node_container (
    container_id varchar(64)   primary key,
    volume_id    bigint        not null references release_node_volume (id),
    owner_ref    varchar(100)  not null unique,
    request      jsonb         not null,
    created_at   timestamptz   not null,
    requested_at timestamptz,
    generation   bigint,
    unfit_since  timestamptz,
    room_mb      integer,
    room_at      timestamptz,
    ending_at    timestamptz,
    ending_why   varchar(1000) not null default ''
);

create index ix_release_node_container_volume on release_node_container (volume_id);

create table release_node_memory (
    container_id varchar(64)   primary key,
    node_id      varchar(64)   not null,
    preparer     boolean       not null,
    asked_mb     integer       not null default 0,
    asked_at     timestamptz   not null,
    tried_at     timestamptz,
    needed_mb    bigint,
    refused      varchar(2000) not null default '',
    set_mb       integer       not null default 0,
    change       bigint        not null default 0
);

alter table release_step_run add column wait_room_mb integer;
