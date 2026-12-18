-- qits-4154: the bump list a fold was decided under. The breaker counts
-- automation-only folds under one list (qits-3938); it read the list from
-- the fold's dependency-bump row, which a newer ask rewrites (qits-3933).
-- The fold keeps its own record, written once at its decision. Folds
-- decided before this read their bump row as it stands now.
alter table release_automation_fold
    add column ask jsonb;

update release_automation_fold f
set ask = a.changes
from release_automation a
where a.request_id = f.request_id and a.sha = f.sha and a.kind = 'dependency-bump';
