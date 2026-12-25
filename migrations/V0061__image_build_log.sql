-- qits-5234: the log of each command of a release's image builds (a check, the
-- build, its push, an export), kept when the command has ended, as its lease or
-- container goes and the log with it. Redacted before it is stored, and at most
-- about 1 MiB (imagekept.go); rows older than 14 days, and the oldest past
-- 512 MiB in all, are deleted by the checkout pass.
--
-- One row per command: each ends on its own, at another time and place. shared
-- tells apart the two logs one command id can have, its own and that of the
-- shared builder which took the build over. It names the request, not
-- release_image_build: a rerun deletes that row, and the log stays.
--
-- A new table alone: the previous binary neither reads nor writes it, so it runs
-- beside this schema and can be rolled back to. The foreign key locks
-- release_request against writes until the commit, milliseconds once held; it is
-- waited for 5 s at most, then the start fails and rolls back whole.
set local lock_timeout = '5s';

create table release_image_build_log (
    id         bigint       generated always as identity primary key,
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    version    text         not null,
    generation bigint       not null,
    name       text         not null,
    command    text         not null,
    shared     boolean      not null,
    text       text         not null,
    stored_at  timestamptz  not null,
    constraint uk_release_image_build_log unique (command, shared)
);

create index ix_release_image_build_log_request on release_image_build_log (request_id);
