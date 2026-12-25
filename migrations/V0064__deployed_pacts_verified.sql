-- qits-5294: which deployed pacts a build verified. A provider's pact test
-- reads them anew in every QA run, so two runs of one commit may verify other
-- pacts, and red then green is then no flaky test. The value is the SHA-256 of
-- the sorted paths of the fetched pacts (deployedpacts.SetPrefix); null when
-- it is not known, as for everything from before this file.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the columns. A nullable column with no default changes the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

-- On the run of `fetch deployed pacts`: the pacts it fetched.
alter table release_step_run add column deployed_pacts text;

-- The pacts the build step verified when the test failed.
alter table release_test_failure add column deployed_pacts text;
