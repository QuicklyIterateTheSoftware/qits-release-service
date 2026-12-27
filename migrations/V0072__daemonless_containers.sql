-- qits-5338: a request's container whose step daemon stays away while a step
-- waits for it is ended, and a new one is made.
--   daemon_connected_at  when its daemon was first seen connected; null while it
--                        never was
--   daemon_given_up_at   when it was decided to end the container for its
--                        daemon. It is written under a lock of the row that
--                        every offer of a step takes too, so no step is offered
--                        to the container after it, and none is out before it.
-- How many new containers in a row had no daemon is counted from these rows, so
-- a restart does not forget it.
--
-- A step's row says what is known of its newest offer. Only the row of a step
-- that its daemon certainly does not have may go, or stop holding the container:
--   offer                the id of the offer, a new one each time it is offered;
--                        null from the version before, and until the first
--   offered_at           when that was stored, by the clock of the database
--   unheld_at            when it was certain that the daemon has not taken it,
--                        for a row that stays for its image build
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the columns. Nullable columns with no default change the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table release_container
    add column daemon_connected_at timestamptz,
    add column daemon_given_up_at  timestamptz;

alter table release_daemon_step
    add column offer      text,
    add column offered_at timestamptz,
    add column unheld_at  timestamptz;
