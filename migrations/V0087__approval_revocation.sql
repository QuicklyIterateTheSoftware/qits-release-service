-- qits-6100: revoking an approval marks it revoked without deleting the row so
-- the audit trail on GET .../approvals is preserved. The columns are nullable
-- and written only by revocation, so the previous binary runs beside this
-- schema and can be rolled back to safely.
set local lock_timeout = '5s';

alter table release_approval add column revoked_at          timestamptz;
alter table release_approval add column revoked_by          varchar(255);
alter table release_approval add column revoked_by_agent_id varchar(36);
