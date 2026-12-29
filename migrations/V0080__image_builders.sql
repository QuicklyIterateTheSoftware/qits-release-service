-- qits-5760: the shared image builder of a node, which this service requests from
-- nodes-control (internal/imagebuilder).
--
-- release_image_builder is the setting and the state in one: a node is switched on
-- when it has a row with enabled. No row is made here, so nothing changes for any
-- node. container_id is the id of the container at nodes-control, stored before it
-- is asked for.
--   request_hash     the request nodes-control took last, without its memory
--   wanted_hash      the request as it should be now, since wanted_since
--   exchanging       no new build starts in it: it is about to be exchanged
--   ending           it is being given up, and no build starts in it any more, also
--                    when the node was switched on again since: it gets a new one
--   retry_at         after a refusal: not before then
--   disk_bytes       the size of the file system its store is on
--   clean_asked_at   a clean-up is owed since then; null when none is
--
-- release_shared_build is a build in such a builder. layers is null until it was
-- read after the end what the build used.
--
-- release_image_builder_key is what lets a client into the builder of the same
-- container_id over the network, and nobody else: the keys and certificates (PEM) of a
-- certificate authority of its own and of the builder. A build gets a certificate of
-- its own, which is stored nowhere. Like a step daemon's token they are never logged.
--
-- release_image_pins is what qits-maintenance answered last, each list by itself.
--
-- New tables only: the previous binary names none of them. If it comes back while
-- a node is switched on, its sweep deletes the token of the builder's step daemon;
-- this version then makes a new one and exchanges the container.
set local lock_timeout = '5s';

create table release_image_builder (
    node_id         varchar(64)   primary key,
    node_name       varchar(200)  not null,
    enabled         boolean       not null,
    memory_mb       integer       not null check (memory_mb between 1024 and 1048576),
    changed_at      timestamptz   not null,
    changed_by      varchar(200)  not null,
    container_id    varchar(64)   not null unique,
    requested_at    timestamptz,
    request_hash    varchar(64),
    wanted_hash     varchar(64),
    wanted_since    timestamptz,
    exchanging      boolean       not null default false,
    ending          boolean       not null default false,
    image_cache     varchar(200)  not null default '',
    state           varchar(40)   not null default '',
    problem         varchar(2000) not null default '',
    address         varchar(200)  not null default '',
    retry_at        timestamptz,
    clean_asked_at  timestamptz,
    clean_retry_at  timestamptz,
    cleaned_at      timestamptz,
    clean_result    varchar(2000) not null default '',
    disk_bytes      bigint        not null default 0,
    oom_kills       bigint        not null default 0
);

create table release_image_builder_key (
    container_id varchar(64) primary key,
    ca_cert      text        not null,
    ca_key       text        not null,
    cert         text        not null,
    key          text        not null
);

create table release_shared_build (
    lease_id     varchar(64)   not null,
    build_id     varchar(250)  not null,
    container_id varchar(64)   not null,
    request_id   varchar(36)   not null,
    image        varchar(1000) not null,
    started_at   timestamptz   not null,
    ended_at     timestamptz,
    layers       jsonb,
    reused       jsonb,
    primary key (lease_id, build_id)
);

create index ix_release_shared_build_container on release_shared_build (container_id);

create table release_image_pins (
    source  varchar(20) primary key,
    pins    jsonb       not null,
    read_at timestamptz not null
);
