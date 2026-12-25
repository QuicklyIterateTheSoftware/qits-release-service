-- qits-5274: the id of the agent behind a name. A name is the subject of a
-- token: it holds only the start of an agent's id, and a renewed token has
-- another one. The id is a claim of the caller's token (agent_id, else agent);
-- null for a person, a service, and a token without it. It is for display and
-- links only: no rule reads it.
--
-- Nothing is backfilled (owner decision 2026-12-25): null in every row stored
-- before this version. The previous binary names the columns it writes and
-- reads, so it runs beside this schema and can be rolled back to: it stores
-- null in a new row, and leaves the id as it is where it writes another name
-- into an old one (deploy_hold_by, resolved_by, decided_by, asked_by).
set local lock_timeout = '5s';

alter table release_request_source      add column added_by_agent_id    varchar(36);
alter table release_request_participant add column agent_id             varchar(36);
alter table release_request_source_move add column moved_by_agent_id    varchar(36);
alter table release_approval            add column actor_agent_id       varchar(36);
alter table release_upstream_override   add column decided_by_agent_id  varchar(36);
alter table release_automation_waiver   add column actor_agent_id       varchar(36);
alter table release_automation_ask      add column asked_by_agent_id    varchar(36);
alter table release_thread              add column started_by_agent_id  varchar(36);
alter table release_thread              add column resolved_by_agent_id varchar(36);
alter table release_thread_comment      add column author_agent_id      varchar(36);
alter table release_request             add column deploy_hold_by_agent_id varchar(36);
