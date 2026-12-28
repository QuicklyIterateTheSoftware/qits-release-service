-- qits-5594: what a failed test printed, redacted and at most 16 KiB with a
-- line that says what was cut, for the ticket of a flaky test. The log of the
-- failed attempt is gone by then: the retry replaces it. '' for a failure from
-- before this file and for a test whose runner printed nothing.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column. A constant default changes the catalog only: no row is
-- read or written.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_test_failure add column output text not null default '';
