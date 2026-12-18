-- qits-4007: the memory probe. A step whose peak tracks its limit (a JVM
-- sizes its heap from it) never learns it fits in less; where its plan
-- probes, it asks for less than it learned now and then. The run says it
-- asked a probe figure (release_step_run.memory_probe, set when it is
-- sized), and the command it measured is recorded as a probe: one that
-- exited 0 lowers what the step asks, one that ran out of memory forbids
-- another probe for LearnWindow commands.
alter table release_step_run add column memory_probe boolean not null default false;
alter table release_step_memory add column probe boolean not null default false;
