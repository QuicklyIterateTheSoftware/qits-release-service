-- qits-3962: when qits-system last held the request's volume. A volume held
-- anew (its node went offline, or the preparer could not reach it) starts
-- empty, so a step that only fills the volume (a dependency fetch, the qits
-- CLI) counts as done only when it succeeded since then.
alter table release_volume add column held_at timestamptz;
