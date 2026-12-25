-- qits-5338: the step daemon in a release container. Each container that runs
-- the daemon holds a token of its own (kind release-daemon at qits-idp, no
-- platform role), its bearer on the door /release/daemon; the standing
-- preparers share one, owner ref `preparer`. The raw token is kept, as
-- qits-workspaces keeps its lease token on the workspace row, so asking for
-- the same container again gives it the same spec: it is never logged and
-- never answered.
--
-- A step offered to a daemon is a row of release_daemon_step, by the lease
-- of the container and the step's exec id (its key). The exec path keeps no
-- such row.
--
-- New tables only: the previous binary names neither, so it runs beside this
-- schema and can be rolled back to. A rollback leaves the tokens live at idp
-- until this version runs again and sweeps them (or a person deletes them).
set local lock_timeout = '5s';

create table release_daemon_token (
    owner_ref  text primary key,
    token_id   text not null,
    subject    text not null unique,
    token      text not null,
    lease_id   text,
    created_at timestamptz not null default now()
);

create index release_daemon_token_lease on release_daemon_token (lease_id);

create table release_daemon_step (
    lease_id            text not null,
    key                 text not null,
    state               text not null check (state in ('OFFERED', 'RUNNING', 'EXITED', 'CANCELLED', 'LOST')),
    exit_code           int,
    oom_killed          boolean not null default false,
    detail              text,
    started_at          timestamptz,
    ended_at            timestamptz,
    cancel_requested_at timestamptz,
    created_at          timestamptz not null default now(),
    primary key (lease_id, key)
);
