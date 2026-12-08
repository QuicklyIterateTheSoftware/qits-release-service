-- qits-3378: the automations of a request. Each kind runs as steps in its own
-- worktree of the request's volume (auto/<kind>-<hash>), at the fold commit.
-- What it changes is committed by a platform step, pushed to
-- rel/<qualified id>/auto/<kind>, and folded in by the next fold.

-- One kind at one fold of a request. A run again (regenerate) reuses the row.
--   REQUESTED   owed a run; its worktree is moved to the fold next
--   RUNNING     its steps run
--   COMMITTED   its commit is pushed; the next fold takes it in
--   FRESH       nothing to regenerate at this fold
--   FAILED      a step failed, its output broke a rule, or the push was refused
--   SUPERSEDED  the request moved to another fold before it ended
--   WAITING     a derived kind waits for the source kinds to be FRESH
--   DEFERRED    QA checks this kind's output; it runs only on demand
-- trigger: FOLD (a new fold owed it) or MANUAL (regenerate).
-- generation: the move of the kind's worktree that runs it.
-- result_sha: the commit pushed. folded_sha: the fold that took it in.
-- changes: what a dependency bump or the estate pins applied.
create table release_automation (
    id          varchar(36)   primary key,
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    sha         varchar(40)   not null,
    kind        varchar(40)   not null,
    state       varchar(16)   not null,
    detail      varchar(4000),
    trigger     varchar(16)   not null,
    attempt     integer       not null default 1,
    generation  bigint,
    result_sha  varchar(40),
    paths       text[]        not null default '{}',
    failure     jsonb,
    folded_sha  varchar(40),
    changes     jsonb,
    created_at  timestamptz   not null,
    updated_at  timestamptz   not null,
    constraint uk_release_automation unique (request_id, sha, kind)
);

create index ix_release_automation_live on release_automation (state)
    where state in ('REQUESTED', 'RUNNING', 'COMMITTED', 'WAITING');

-- That the kinds of a fold were decided, and against which earlier fold.
-- automation_only: the fold only took in automation commits.
create table release_automation_fold (
    request_id      varchar(36)  not null references release_request (id) on delete cascade,
    sha             varchar(40)  not null,
    previous_sha    varchar(40),
    automation_only boolean      not null,
    decided_at      timestamptz  not null,
    primary key (request_id, sha)
);

-- A person or the delivery desk lets one fold ship without its automations.
create table release_automation_waiver (
    id          varchar(36)   primary key,
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    merged_sha  varchar(40)   not null,
    actor       varchar(255)  not null,
    reason      varchar(4000) not null,
    waived_at   timestamptz   not null
);

create index ix_release_automation_waiver on release_automation_waiver (request_id, merged_sha);

-- The dependency bump qits-maintenance asked for: the changes it owes the
-- request's repository. opened: the ask opened the request, so a bump that
-- finds nothing withdraws it again.
create table release_dependency_bump (
    request_id  varchar(36)   primary key references release_request (id) on delete cascade,
    changes     jsonb         not null,
    asked_by    varchar(255)  not null,
    asked_at    timestamptz   not null,
    opened      boolean       not null
);
