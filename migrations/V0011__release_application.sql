-- qits-3379: the application a released tag deploys as (deployments.yml's
-- application:, else the repository's name), so a deployment verdict of
-- qits-deployments finds its release by application and version.
alter table release_release add column application varchar(255);
