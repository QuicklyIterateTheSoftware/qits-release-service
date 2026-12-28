-- qits-5338: a step of the step daemon that builds an image asks for its
-- node's shared builder first, and says when the build is over. Its row holds:
--   build_seq        how many such builds it asked for; 0 is none. The build's
--                    id is the step's key, and from the second on key.<seq>, as
--                    an id that ended gets no builder again.
--   build_begun_at   when the last one was asked for, written before the call
--   build_offered    false from the first ask until the step is offered to the
--                    daemon: until then it can still run as an exec
--   build_ended_at   when its end was said; null while that is owed
--   build_end_tries, build_end_after
--                    how often its end was tried, and when it is tried next
--
-- The schema is safe beside the previous binary: new columns only, with
-- constant defaults, which rewrite no row. That binary may delete an offered
-- row whose build began; the runner then ends the build with its container.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table release_daemon_step
    add column build_seq       int         not null default 0,
    add column build_begun_at  timestamptz,
    add column build_offered   boolean     not null default true,
    add column build_ended_at  timestamptz,
    add column build_end_tries int         not null default 0,
    add column build_end_after timestamptz;
