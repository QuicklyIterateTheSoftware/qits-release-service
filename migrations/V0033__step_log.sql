-- qits-4008: the log a step wrote, kept when its container goes, for every
-- step that ended with an exit code (passed or failed), not only a failed
-- step's tail (release_step_run.log_tail, which the summaries still read).
-- Whole up to the service's bound; past it its head, its error lines and its
-- end, with a line of its own where lines were left out (cut). Apart from the
-- step run, so a list of runs never reads it.
create table release_step_log (
    step_run_id bigint       primary key references release_step_run (id) on delete cascade,
    text        text         not null,
    cut         boolean      not null,
    stored_at   timestamptz  not null
);
