-- qits-4251: a release runs in its fold's worktree. The fold's row is LENT to
-- the release's while the release holds the directory, so two rows name one
-- path; a row that LEFT holds none. A path is still held by one row at a time.
--
-- The schema is safe beside the previous binary: it writes no two rows of one
-- path, and no insert of it names the constraint. The previous binary is not
-- safe beside this one: it plans a lent release with the ordinary checkout and
-- builds over the fold's output, so the version that brings this file deploys
-- stop-first (.config/qits/deployments.yml).
--
-- ROLLBACK to a version before this file: stop this version, run the statements
-- below on qits_release, then start the older one, which knows no LENT and
-- gives each release a directory of its own. Without them no lent release
-- publishes. In this order: the index holds one row to a path. The index stays;
-- rolling forward again needs nothing.
--
-- rollback:begin
--   update release_worktree set path = '/workspace/rel/' || name where kind = 'RELEASE' and path = '/workspace/fold';
--   update release_worktree set state = 'READY', detail = null where state = 'LENT';
-- rollback:end
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_worktree drop constraint uk_release_worktree_path;

create unique index uk_release_worktree_path on release_worktree (request_id, path)
    where state not in ('LEFT', 'LENT');
