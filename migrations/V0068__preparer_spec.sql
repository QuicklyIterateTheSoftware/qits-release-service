-- qits-5451: which spec the standing preparers are to run. qits-system takes a
-- new spec at once and its runners exchange the containers later, so a
-- preparer's step daemon says from which spec its container was made, and a
-- command waits while that is another one than this row's.
--
-- One row, written right before the spec is put:
--   mark        the hash of the spec, in its env as QITS_RELEASE_PREPARER_SPEC
--   spec_hash   qits-system's hash of it, once it accepted it; null until then,
--               and any process puts its spec again while it is null
--   put_at      since when a container may be of that spec
--   prior_hash, prior_put_at
--               the accepted spec this row replaced. A process that puts that
--               one back, because the new one never arrived, exchanges nothing,
--               and its put_at counts again.
--
-- A new table only: the previous binary does not name it, so it runs beside
-- this schema and can be rolled back to.
set local lock_timeout = '5s';

create table release_preparer_spec (
    id           smallint    primary key default 1 check (id = 1),
    mark         text        not null,
    spec_hash    text,
    put_at       timestamptz not null,
    prior_hash   text,
    prior_put_at timestamptz
);
