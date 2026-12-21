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
-- The first two deploys of this script (qrels-rr-244, qrels-rr-245) were
-- rolled back. The second one hit its statement timeout, not its lock
-- timeout, and on a generated copy the delete of the merged pipelines runs for
-- minutes, holding every release write: most likely that was both. Each deleted pipeline cascades to release_job by
-- pipeline_id, and the only index on that column, uk_release_job, had just
-- been built in this same transaction. When the update before it moved even
-- one job within its page (a HOT update, which needs a page with free space),
-- Postgres marks such an index indcheckxmin and does not use it in the
-- transaction that built it: every deleted pipeline then scanned the whole of
-- release_job. So here no statement depends on an index of a permanent table
-- built by this script: the foreign key goes before the jobs move and comes
-- back, checked once for the whole table, after the delete.
--
-- Every lock is taken first. A lock is waited for 5 s at most and a statement
-- runs 30 s at most, else the start fails and rolls back whole. On a
-- generated copy of the live volume (about 23,000 pipelines, 80,000 jobs) no
-- statement takes 2 s. Each phase is announced as a notice, which the service
-- logs: the last one logged before a failure names what failed.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

create function pg_temp.v0051_phase(phase text) returns void language plpgsql as $$
begin
    raise notice 'V0051 at % ms: %', round(extract(epoch from clock_timestamp() - transaction_timestamp()) * 1000), phase;
end $$;

select pg_temp.v0051_phase('lock the tables');
lock table release_pipeline, release_job in access exclusive mode;
lock table release_worktree in share row exclusive mode;

select pg_temp.v0051_phase('add the columns');
alter table release_pipeline
    add column fold_sha varchar(40),
    alter column worktree_id drop not null,
    alter column generation drop not null,
    alter column sha drop not null;

alter table release_job
    add column worktree_id bigint,
    add column generation  bigint,
    add column sha         varchar(40),
    add column kind        varchar(16),
    add column created_at  timestamptz,
    drop constraint release_job_pipeline_id_fkey,
    drop constraint uk_release_job;

-- The plans below do not depend on when autovacuum last came by.
select pg_temp.v0051_phase('analyze');
analyze release_pipeline (id, request_id, worktree_id), release_job (id, pipeline_id, position);

-- Each earlier pipeline, its worktree's kind and its fold where the kind
-- names it.
select pg_temp.v0051_phase('find each pipeline''s fold');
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
select pg_temp.v0051_phase('choose the pipeline each merges into');
create temp table pipeline_merge as
select f.id, first_value(f.id) over (partition by f.request_id, f.fold_sha order by f.created_at, f.id) as survivor
from pipeline_fold f;

create unique index on pipeline_merge (id);
analyze pipeline_merge;

-- The jobs move to their fold's pipeline, appended in the order they ran,
-- each taking its move from its old pipeline.
select pg_temp.v0051_phase('move the jobs');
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

select pg_temp.v0051_phase('give the kept pipelines their fold');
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

select pg_temp.v0051_phase('delete the merged pipelines');
delete from release_pipeline p
using pipeline_merge m
where m.id = p.id and m.survivor <> m.id;

select pg_temp.v0051_phase('constrain the pipelines');
alter table release_pipeline
    alter column fold_sha set not null,
    add constraint uk_release_pipeline_fold unique (request_id, fold_sha);

select pg_temp.v0051_phase('constrain the jobs');
alter table release_job
    alter column worktree_id set not null,
    alter column generation set not null,
    alter column sha set not null,
    alter column kind set not null,
    alter column created_at set not null,
    add constraint uk_release_job unique (pipeline_id, position);

alter table release_job
    add constraint release_job_pipeline_id_fkey foreign key (pipeline_id) references release_pipeline (id) on delete cascade;

alter table release_job
    add constraint release_job_worktree_id_fkey foreign key (worktree_id) references release_worktree (id) on delete cascade;

-- A move's jobs, for the CLI version of the move's pipeline.
create index ix_release_job_move on release_job (worktree_id, generation);

drop table pipeline_merge;
drop table pipeline_fold;
select pg_temp.v0051_phase('done');
drop function pg_temp.v0051_phase(text);
