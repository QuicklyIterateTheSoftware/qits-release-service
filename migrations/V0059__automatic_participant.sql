-- qits-5142: who takes part in a request only for the platform. automatic says
-- that nobody asked: the platform opened or joined the request by itself, such
-- as qits-maintenance for a dependency bump or a memory limit. A request whose
-- every participant is automatic is one that nobody asked for.
--
-- Only the platform may ask for a dependency bump, so whoever ever asked for one
-- is it, and its other requests, the memory limits, are automatic too.
--
-- The schema is safe beside the previous binary, which names the two columns it
-- writes and reads: a participant it adds is not automatic, as if asked for.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_request_participant add column automatic boolean not null default false;

update release_request_participant set automatic = true
where principal in (select asked_by from release_dependency_bump);
