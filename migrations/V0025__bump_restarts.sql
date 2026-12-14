-- qits-3933: a newer ask of qits-maintenance replaces a request's bump list
-- and runs the bump again with it. restarts: how often such an ask made a
-- bump that had already run (or was running) run again; past the cap the
-- request keeps the list it has, and the newer versions wait for the next
-- request.
alter table release_dependency_bump
    add column restarts integer not null default 0;
