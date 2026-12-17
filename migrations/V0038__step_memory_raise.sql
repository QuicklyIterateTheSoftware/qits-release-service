-- qits-4034: a command that ran again at its declared figure after it ran
-- out of memory under a learned one, and exited 0. Its peak is the only
-- measure of what the step really needs: it raises what the step asks for
-- its next LearnRaiseRuns commands, and it is never a percentile sample.
alter table release_step_memory add column raise boolean not null default false;
