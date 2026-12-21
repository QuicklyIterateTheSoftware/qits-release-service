-- qits-4251: the end of one pipeline per fold.
--
-- 1. What V0051 left of release_pipeline for one release goes: the move columns
--    worktree_id, generation and sha, null on every row, and
--    uk_release_pipeline. The previous binary names the columns it reads and
--    writes, and none of these is among them, so it runs beside this schema and
--    can be rolled back to on it.
-- 2. release_jobless_move: a move that planned no step, as one whose plan does
--    not compose or whose branch is no safe name. It has no job to be read from,
--    and GET builds lists it with none. The previous binary neither reads nor
--    writes it: a move it plans meanwhile stays unlisted.
--
-- This deploys start-first, beside live writers. The drops only change the
-- catalog: no row is read or written, so the locks last milliseconds once held.
-- Dropping worktree_id's foreign key locks release_worktree too; both locks are
-- taken first, in the order a plan's transaction takes them. While they are
-- waited for every later write of the two tables waits behind: 6 s at most, then
-- the start fails and rolls back whole.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

lock table release_pipeline, release_worktree in access exclusive mode;

alter table release_pipeline
    drop constraint uk_release_pipeline,
    drop column worktree_id,
    drop column generation,
    drop column sha;

-- The ids are release_job's: a move and a job never share one, and they sort in
-- the order they were planned.
create table release_jobless_move (
    id          bigint      primary key default nextval('release_job_id_seq'),
    pipeline_id bigint      not null references release_pipeline (id) on delete cascade,
    worktree_id bigint      not null references release_worktree (id) on delete cascade,
    generation  bigint      not null,
    sha         varchar(40) not null,
    created_at  timestamptz not null,
    constraint uk_release_jobless_move unique (worktree_id, generation)
);

create index ix_release_jobless_move_pipeline on release_jobless_move (pipeline_id, id);
