-- qits-3380: the shadow run. While the Java flow runs release requests, this
-- service mirrors each one and keeps both verdicts, so the owner can compare
-- them. Temporary: removed with the shadow code (qits-3382).

-- One row per Java request: the Java side as its events told it, and the
-- request of this service that mirrors it. This service's verdict is not
-- copied here: it is read from its own request, fold and build verdict.
--   java_state        the newest state the Java flow announced
--   java_ended_state  its terminal state (WITHDRAWN, FINALIZED, OBSOLETE,
--                     RELEASED, FAILED), null while it is open
--   java_fold_sha     the newest Java fold (ReleaseRequestChanged mergedSha)
--   java_verdict      GREEN or RED: qits-ci's QA run on java_verdict_sha,
--                     null while there is none on the newest fold
--   detail            why the mirror could not be made, when it could not
create table shadow_pair (
    java_request_id      varchar(64)   primary key,
    java_qualified_id    varchar(255),
    repo_id              varchar(64)   not null,
    repo_name            varchar(255),
    project_id           varchar(255)  not null,
    release_request_id   varchar(36),
    release_qualified_id varchar(80),
    java_opened_at       timestamptz   not null,
    java_state           varchar(32),
    java_ended_state     varchar(32),
    java_fold_sha        varchar(40),
    java_fold_at         timestamptz,
    java_verdict         varchar(8),
    java_verdict_sha     varchar(40),
    java_verdict_at      timestamptz,
    detail               varchar(4000),
    created_at           timestamptz   not null,
    updated_at           timestamptz   not null
);

create index ix_shadow_pair_opened on shadow_pair (java_opened_at desc);
create index ix_shadow_pair_repo on shadow_pair (repo_id, java_opened_at desc);

-- Each Java fold and when the Java flow announced it first, so a verdict on
-- an older fold still finds its fold's time.
create table shadow_java_fold (
    java_request_id varchar(64)  not null references shadow_pair (java_request_id) on delete cascade,
    sha             varchar(40)  not null,
    folded_at       timestamptz  not null,
    primary key (java_request_id, sha)
);
