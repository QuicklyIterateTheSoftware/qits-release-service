-- qits-5285: a release that waited for its deployment, and whose artifacts
-- were missing in qits-artifacts, publishes them again. qits-deployments
-- starts nothing for a SoftwareRelease of a version it was told before, so it
-- is asked for the deployment once the artifacts are there: redeploy is true
-- from the rerun until it took that ask.
--
-- The previous binary neither names nor writes the column, so it runs beside
-- this schema and can be rolled back to; a rerun left true by it then waits
-- for a deployment nobody asks for (redeploy it with qits-deployments).
set local lock_timeout = '5s';

alter table release_release add column redeploy boolean not null default false;
