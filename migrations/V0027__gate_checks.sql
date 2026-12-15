-- qits-3942: the checks of a gate, the rows a reader can act on one by one.
-- The upstream-in-flight gate lists the qualified ids of the upstream
-- requests that hold it (PENDING) or were overridden (PASSED), each the value
-- its override takes as upstreamRequestId. Every other gate lists none.
alter table release_gate add column checks text[] not null default '{}';
