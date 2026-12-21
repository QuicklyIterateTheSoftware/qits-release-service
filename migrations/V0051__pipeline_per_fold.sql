-- qits-4251: a fold has one pipeline. A pipeline was one move of one
-- worktree (V0019); it is now the request's fold commit, and each move of
-- any worktree of that fold (the fold, a source, an automation, the release
-- commit, the release, a replan, a volume held anew) appends its jobs to it.
-- The worktree, its move and the commit it runs at go down to the job.
--
-- Which fold an earlier pipeline belongs to:
--   FOLD, AUTOMATION         its commit (always the fold commit)
--   RELEASE_COMMIT, RELEASE  the fold of the release its worktree names
--                            (by version), else of the release it tagged
--   SOURCE, anything else    the newest FOLD pipeline of the request made at
--                            or before it, else the oldest, else the
--                            request's fold now, else its own commit
-- The earlier pipelines of one fold merge into its earliest, which keeps its
-- id; their jobs move to it in the order (old pipeline, position), and the
-- steps keep their job. The CLI version kept is the earliest FOLD move's,
-- else the earliest one recorded.
--
-- Rollout: this release deploys stop-first (.config/qits/deployments.yml),
-- so the previous binary has exited before this runs. Should it still be
-- running, its writes fail on the new not-null columns rather than write a
-- pipeline of no fold. worktree_id, generation and sha of release_pipeline,
-- and uk_release_pipeline, stay for that one release, null on every row; the
-- next release drops them.
--
-- The first deploy of this script (qrels-rr-244) hung 69 s and froze every
-- release write meanwhile: its alter table queued for an exclusive lock
-- behind a transaction of the previous binary, and every write queued behind
-- it. A lock is now waited for 5 s at most, and a statement runs 30 s at
-- most (the whole script took 2 to 4 s on a copy of the live volume, 19,630
-- pipelines and 98,150 jobs): the start fails and rolls back instead.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_pipeline
    add column fold_sha varchar(40),
    alter column worktree_id drop not null,
    alter column generation drop not null,
    alter column sha drop not null;

alter table release_job
    add column worktree_id bigint references release_worktree (id) on delete cascade,
    add column generation  bigint,
    add column sha         varchar(40),
    add column kind        varchar(16),
    add column created_at  timestamptz;

-- Each earlier pipeline, its worktree's kind and its fold where the kind
-- names it.
create temp table pipeline_fold as
select p.id, p.request_id, p.worktree_id, p.generation, p.sha, p.created_at, p.cli_version, w.kind,
       case
           when w.kind in ('FOLD', 'AUTOMATION') then p.sha
           when w.kind in ('RELEASE_COMMIT', 'RELEASE') then coalesce(
               (select r.fold_sha from release_release r where r.request_id = p.request_id and r.version = w.name
                order by r.id desc limit 1),
               (select r.fold_sha from release_release r
                where r.request_id = p.request_id and (r.release_sha = p.sha or r.tagging_sha = p.sha)
                order by r.id desc limit 1))
       end::varchar(40) as fold_sha
from release_pipeline p
join release_worktree w on w.id = p.worktree_id;

create index on pipeline_fold (request_id, created_at, id) where kind = 'FOLD';
analyze pipeline_fold;

update pipeline_fold f
set fold_sha = coalesce(
    (select g.fold_sha from pipeline_fold g
     where g.request_id = f.request_id and g.kind = 'FOLD' and g.created_at <= f.created_at
     order by g.created_at desc, g.id desc limit 1),
    (select g.fold_sha from pipeline_fold g
     where g.request_id = f.request_id and g.kind = 'FOLD'
     order by g.created_at, g.id limit 1),
    (select r.merged_sha from release_request r where r.id = f.request_id),
    f.sha)
where f.fold_sha is null;

-- The pipeline each one merges into: the fold's earliest.
create temp table pipeline_merge as
select f.id, first_value(f.id) over (partition by f.request_id, f.fold_sha order by f.created_at, f.id) as survivor
from pipeline_fold f;

create unique index on pipeline_merge (id);
analyze pipeline_merge;

-- The jobs move to their fold's pipeline, appended in the order they ran,
-- each taking its move from its old pipeline.
alter table release_job drop constraint uk_release_job;

update release_job j
set pipeline_id = n.survivor,
    position    = n.position,
    worktree_id = f.worktree_id,
    generation  = f.generation,
    sha         = f.sha,
    kind        = f.kind,
    created_at  = f.created_at
from (select j2.id, j2.pipeline_id as old_pipeline, m.survivor,
             (row_number() over (partition by m.survivor order by j2.pipeline_id, j2.position, j2.id))::integer as position
      from release_job j2
      join pipeline_merge m on m.id = j2.pipeline_id) n
join pipeline_fold f on f.id = n.old_pipeline
where j.id = n.id;

alter table release_job add constraint uk_release_job unique (pipeline_id, position);

update release_pipeline p
set fold_sha    = a.fold_sha,
    created_at  = a.created_at,
    cli_version = a.cli_version,
    worktree_id = null,
    generation  = null,
    sha         = null
from (select m.survivor, min(f.fold_sha) as fold_sha, min(f.created_at) as created_at,
             (array_agg(f.cli_version order by f.kind <> 'FOLD', f.created_at, f.id) filter (where f.cli_version is not null))[1] as cli_version
      from pipeline_merge m
      join pipeline_fold f on f.id = m.id
      group by m.survivor) a
where p.id = a.survivor;

delete from release_pipeline p
using pipeline_merge m
where m.id = p.id and m.survivor <> m.id;

alter table release_pipeline
    alter column fold_sha set not null,
    add constraint uk_release_pipeline_fold unique (request_id, fold_sha);

alter table release_job
    alter column worktree_id set not null,
    alter column generation set not null,
    alter column sha set not null,
    alter column kind set not null,
    alter column created_at set not null;

-- A move's jobs, for the CLI version of the move's pipeline.
create index ix_release_job_move on release_job (worktree_id, generation);

drop table pipeline_merge;
drop table pipeline_fold;
