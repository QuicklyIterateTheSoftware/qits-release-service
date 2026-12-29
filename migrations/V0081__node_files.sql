-- qits-5342: what a release has on a node of nodes-control beside its container
-- (internal/releasefiles). No row is made here: nothing is used while no node is on the
-- list of nodes.
--
-- release_node_directory is a request's directory below /srv/qits/releases of a node. The
-- row is there before the directory is, and until it is deleted, also while the node is
-- away. A request that comes back to the node after its end gets a new row.
--   made_at      the directory is there, with its owner and the pnpm store
--   ended_at     nothing needs it any more
--   moved_at     it is out of the way of a later one with the same name
--   git_objects  the node's mirror held the repository at the last look: the request's
--                container mounts its objects
--   socket       the node's image builder had a socket at that look: the container
--                mounts it
--
-- release_node_container are the standing containers of a node: the PREPARER, and the
-- KEEPER, which makes and deletes the directories. container_id is the id at
-- nodes-control, stored before it is asked for.
--   request_hash   the request nodes-control took last, without its memory; the step
--                  daemon in the container names it (daemonproto.EnvPreparerSpec)
--   wanted_hash    the request as it should be now, since wanted_since
--   exchanging     no command starts in it: it is about to be exchanged or given up
--   image          the image of that request
--   proven_image   the image that last ran here, and so is on the node
--   failed_image   the one that did not run, at failed_at: not tried again at once
--   retry_at       after a refusal: not before then
--   swept_at       when the caches of the node were cleaned last
--
-- New tables, and a column that the previous binary does not name.
set local lock_timeout = '5s';

create table release_node_directory (
    id          varchar(36)   primary key,
    node_id     varchar(64)   not null,
    work_key    varchar(100)  not null,
    created_at  timestamptz   not null,
    made_at     timestamptz,
    ended_at    timestamptz,
    moved_at    timestamptz,
    git_objects boolean       not null default false,
    socket      boolean       not null default false,
    problem     varchar(2000) not null default ''
);

create unique index ux_release_node_directory on release_node_directory (node_id, work_key) where ended_at is null;

create table release_node_container (
    node_id      varchar(64)   not null,
    kind         varchar(16)   not null check (kind in ('PREPARER', 'KEEPER')),
    node_name    varchar(200)  not null,
    container_id varchar(64)   not null unique,
    requested_at timestamptz,
    request_hash varchar(64)   not null default '',
    wanted_hash  varchar(64)   not null default '',
    wanted_since timestamptz,
    exchanging   boolean       not null default false,
    image        varchar(1000) not null default '',
    proven_image varchar(1000) not null default '',
    failed_image varchar(1000) not null default '',
    failed_at    timestamptz,
    state        varchar(40)   not null default '',
    problem      varchar(2000) not null default '',
    retry_at     timestamptz,
    swept_at     timestamptz,
    primary key (node_id, kind)
);

-- The request that nodes-control took last had the builder make its socket too.
alter table release_image_builder add column socket boolean not null default false;
