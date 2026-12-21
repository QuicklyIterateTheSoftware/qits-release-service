-- qits-4314: V0049 imported the old qits-projects history from the staging
-- schema legacy_projects, and the live import is checked. The staging copy
-- is no longer needed.
drop schema if exists legacy_projects cascade;
