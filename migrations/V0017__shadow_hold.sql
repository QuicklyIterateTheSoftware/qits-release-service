-- qits-3380: a mirror whose Java request was released builds on to its own
-- verdict. When the Java request ended, and the version it released, so the
-- hold is bounded from stored time and the mirror's close can name it.
alter table shadow_pair add column java_ended_at timestamptz;
alter table shadow_pair add column java_version varchar(255);
