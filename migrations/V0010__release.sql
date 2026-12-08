-- qits-3379: the release of a request whose fold passed every gate. The
-- Java states after READY: RELEASED (the tag is cut; publish and deploy are
-- gates on it), FINALIZED (main holds the tag), FAILED (the release did not
-- happen; retryable says a later pass tries again) and OBSOLETE (a later
-- release superseded a red one). The request keeps the version and its
-- deploy hold, as Java's row does.
alter table release_request add column version            varchar(64);
alter table release_request add column retryable          boolean not null default false;
alter table release_request add column deploy_hold        boolean not null default false;
alter table release_request add column deploy_hold_by     varchar(255);
alter table release_request add column deploy_hold_at     timestamptz;
alter table release_request add column deploy_hold_reason varchar(120);

-- One release of one fold commit. A new fold makes a new row; a retry of
-- the same fold keeps its row and stamps a new version.
--
-- mode is SHADOW (the plan only: nothing leaves the service) or REAL.
-- stage is where it stands:
--   PLANNED     the version, tag, manifest edits and artifacts are decided;
--               a SHADOW release ends here
--   COMMITTING  the release commit is being written onto the fold branch
--   TAGGED      the tag is cut and the request is RELEASED
--   PUBLISHING  the publish phase runs on the request's volume
--   DEPLOYING   waits for the deployment verdict of the tag
--   MERGING     the tag is being merged into main
--   FINALIZED   main holds the tag
--   FAILED      it did not release; detail says why
--   SUPERSEDED  the request moved to another fold before the tag
create table release_release (
    id              bigserial     primary key,
    request_id      varchar(36)   not null references release_request (id) on delete cascade,
    fold_sha        varchar(40)   not null,
    mode            varchar(8)    not null,
    stage           varchar(16)   not null,
    version         varchar(64)   not null,
    go_version      varchar(64),
    tag             varchar(80)   not null,
    -- The plan as the API shows it: {message, edits: [{path, bytes, sha256}],
    -- artifacts: [{type, name, path, publish, wouldPublish, why}], lastRelease}.
    plan            jsonb         not null,
    attempts        integer       not null default 0,
    release_sha     varchar(40),
    tagged_at       timestamptz,
    publish_state   varchar(16),
    publish_detail  varchar(4000),
    deploy_state    varchar(16),
    deploy_detail   varchar(4000),
    merged_sha      varchar(40),
    merged_at       timestamptz,
    detail          varchar(4000),
    due_at          timestamptz,
    created_at      timestamptz   not null,
    updated_at      timestamptz   not null,
    constraint uk_release_release_fold unique (request_id, fold_sha)
);

create index ix_release_release_live on release_release (stage)
    where stage not in ('FINALIZED', 'FAILED', 'SUPERSEDED');
