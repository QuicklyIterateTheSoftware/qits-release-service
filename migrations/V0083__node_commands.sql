-- qits-5342: the runs of the commands in a node's standing containers
-- (internal/releasefiles). A step daemon never runs a key again, also after it was told to
-- forget it: a command that is run more than once needs a key of its own each time.
--
-- release_node_command is the run of a command that somebody waits for, in whichever
-- process: run is the end of its key. The row goes once the end of the run was read, and
-- the next one has another run.
--   running_since  when it was seen to run on after a caller had stopped waiting
--
-- A new table: the previous binary does not name it.
set local lock_timeout = '5s';

create table release_node_command (
    container_id  varchar(64)  not null,
    command       varchar(100) not null,
    run           varchar(36)  not null,
    begun_at      timestamptz  not null,
    running_since timestamptz,
    primary key (container_id, command)
);
