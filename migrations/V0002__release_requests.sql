-- qits-3375: release requests, their sources and their folds. A fresh model
-- beside the Java flow (owner ruling 2026-12-07): nothing is imported.
--
-- A request is <short slug>-rr-<n>, numbered from 1 per repository. Its fold
-- is the branch rel/<qualified id>/fold in the githost.

-- One row per repository: the last request number given, and the row every
-- write on the repository's requests locks first, so two writes on one
-- repository run one after the other. It also keeps the feature-freeze
-- threshold the last placement read, and where it came from (REPOSITORY,
-- PROJECT or PLATFORM), so a read shows it without asking the githost.
create table repository_counter (
    repo_id          varchar(64) primary key,
    last_number      bigint      not null default 0,
    freeze_threshold integer     not null default 3,
    freeze_source    varchar(16) not null default 'PLATFORM'
);

-- A request. The repository's facts (project, name, short slug, main branch)
-- are copied from the githost row when the request opens, and stay as they
-- were then: a rename does not rewrite an old request.
--
-- state is a word, and the words grow with the features of epic qits-3367:
--   QUEUED          waits behind a frozen request; folds nothing
--   PENDING         open; no fold has landed since its sources last changed
--   FOLDED          the fold holds merged_sha
--   CONFLICTED      the fold conflicted; conflict names the source
--   SOURCE_MISSING  a source is not in the githost; detail names it
--   WITHDRAWN       ended; nothing more happens
create table release_request (
    id             varchar(36)   primary key,
    repo_id        varchar(64)   not null,
    project_id     varchar(64)   not null,
    project_slug   varchar(255),
    repo_name      varchar(255),
    short_slug     varchar(6)    not null,
    number         bigint        not null,
    qualified_id   varchar(80)   not null,
    fold_branch    varchar(255)  not null,
    main_branch    varchar(255)  not null,
    state          varchar(32)   not null,
    queued_behind  varchar(36)   references release_request (id),
    merged_sha     varchar(40),
    detail         varchar(4000),
    -- The githost's merge-conflict answer: {target, conflicts: [...]}.
    conflict       jsonb,
    -- A fold is owed since this time; null when none is. The folder clears
    -- it only when no newer cause came in while it folded.
    fold_owed_at   timestamptz,
    created_at     timestamptz   not null,
    updated_at     timestamptz   not null,
    constraint uk_release_request_number unique (repo_id, number)
);

create index ix_release_request_repo on release_request (repo_id, created_at);
create index ix_release_request_project on release_request (project_id, updated_at);
create index ix_release_request_qualified on release_request (lower(qualified_id));
create index ix_release_request_owed on release_request (fold_owed_at) where fold_owed_at is not null;

-- A branch on a request. main is a source of every request. feature: the
-- branch names a work item and counts toward the feature freeze.
-- explicit_join: it joined a frozen request by naming it.
-- head_sha: the branch's head in the last fold that used it.
create table release_request_source (
    request_id    varchar(36)  not null references release_request (id) on delete cascade,
    branch        varchar(255) not null,
    priority      varchar(16)  not null,
    added_by      varchar(255),
    added_at      timestamptz  not null,
    feature       boolean      not null,
    explicit_join boolean      not null,
    head_sha      varchar(40),
    primary key (request_id, branch)
);

create index ix_release_request_source_branch on release_request_source (branch);

-- Who took part: every caller that opened, joined or added to the request.
create table release_request_participant (
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    principal  varchar(255) not null,
    primary key (request_id, principal)
);

-- A source moved from one request to the one queued behind it.
create table release_request_source_move (
    id           bigserial     primary key,
    branch       varchar(255)  not null,
    from_request varchar(36)   not null references release_request (id) on delete cascade,
    to_request   varchar(36)   not null references release_request (id) on delete cascade,
    minted       boolean       not null,
    moved_by     varchar(255),
    reason       varchar(1000) not null,
    moved_at     timestamptz   not null
);

create index ix_release_request_source_move_from on release_request_source_move (from_request);
create index ix_release_request_source_move_to on release_request_source_move (to_request);

-- Every fold attempt and how it ended:
--   FOLDED          the githost made a new fold commit, or fast-forwarded
--   UNCHANGED       the fold was already what the sources make
--   CONFLICTED      the githost answered a merge conflict
--   SOURCE_MISSING  the githost has no such source
--   UNREACHABLE     no answer that decides anything; folded again later
create table release_request_fold (
    id             bigserial     primary key,
    request_id     varchar(36)   not null references release_request (id) on delete cascade,
    started_at     timestamptz   not null,
    finished_at    timestamptz   not null,
    outcome        varchar(32)   not null,
    sha            varchar(40),
    parents        text[]        not null,
    -- The sources folded, in fold order: [{branch, sha}], sha null where
    -- the githost left the source out because another one contains it.
    heads          jsonb         not null,
    conflict       jsonb,
    missing_source varchar(255),
    detail         varchar(4000)
);

create index ix_release_request_fold_request on release_request_fold (request_id, id);
