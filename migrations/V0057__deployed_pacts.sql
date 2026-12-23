-- qits-4846: the repositories this platform once had a deployed consumer's pact
-- for, and since when it is known. Until then an empty list of deployed pacts
-- is right for a provider; from then on it may be a fault of qits-maintenance,
-- and fails the provider's build.
--
-- A repository released before this file counts as having had one, the imported
-- history too (V0049), so no gate that was shut opens.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes any of it.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

create table release_deployed_pacts (
    repo_id  varchar(64)  primary key,
    seen_at  timestamptz  not null
);

insert into release_deployed_pacts (repo_id, seen_at)
select distinct repo_id, now() from release_request where state = 'FINALIZED';
