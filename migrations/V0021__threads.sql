-- qits-3639: review threads on a release request. A thread is a list of
-- comments, may carry an anchor (path and lines of the fold it was made on)
-- and blocks approval while it is unresolved.
--
-- anchor_* is where the thread stands now: it follows the code across later
-- folds (anchor_sha is the fold it was last mapped onto). Once the anchored
-- lines change, it keeps its last position and anchor_outdated is set.
-- original_* is the anchor as it was made, never moved.
-- unattended_ticket is the MAINTENANCE ticket filed when nobody behind the
-- anchored branches could be told (ReleaseRequestThreadUnattended);
-- unattended_last is the comment:revision last reported on it, so a
-- redelivered event adds nothing.
create table release_thread (
    id                  varchar(36)   primary key,
    request_id          varchar(36)   not null references release_request (id) on delete cascade,
    started_by          varchar(255)  not null,
    started_at          timestamptz   not null,
    resolved            boolean       not null default false,
    resolved_by         varchar(255),
    resolved_at         timestamptz,
    anchor_path         varchar(4096),
    anchor_line_start   integer,
    anchor_line_end     integer,
    anchor_sha          varchar(40),
    anchor_outdated     boolean       not null default false,
    original_path       varchar(4096),
    original_line_start integer,
    original_line_end   integer,
    original_sha        varchar(40),
    unattended_ticket   varchar(80),
    unattended_last     varchar(100)
);

create index ix_release_thread_request on release_thread (request_id, started_at);

-- One comment of a thread. revision is 1 when written and grows by one with
-- each edit; edited_at is the newest edit.
create table release_thread_comment (
    id         varchar(36)   primary key,
    thread_id  varchar(36)   not null references release_thread (id) on delete cascade,
    author     varchar(255)  not null,
    body       text          not null,
    created_at timestamptz   not null,
    edited_at  timestamptz,
    revision   integer       not null default 1
);

create index ix_release_thread_comment_thread on release_thread_comment (thread_id, created_at, id);

-- What a reader has read: the revision of the comment it was listed at. A
-- comment is unread for a reader with no row or a row below its revision.
create table release_thread_comment_read (
    comment_id varchar(36)   not null references release_thread_comment (id) on delete cascade,
    reader     varchar(255)  not null,
    revision   integer       not null,
    read_at    timestamptz   not null,
    primary key (comment_id, reader)
);

create index ix_release_thread_comment_read_reader on release_thread_comment_read (reader);
