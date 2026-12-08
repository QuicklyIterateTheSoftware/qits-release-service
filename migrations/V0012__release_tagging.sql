-- qits-3379: the commit a release is about to tag, stored before the tag
-- call leaves the service. Only a tag of the release's name on exactly this
-- commit is adopted as the release's own. failure says why a release row
-- FAILED: GATE (a gate refused), GITHOST (the githost did not answer or
-- write), REFUSED (the fold cannot be released) or TAKEN (every stamped
-- version was tagged by someone else).
alter table release_release add column tagging_sha varchar(64);
alter table release_release add column failure varchar(16);
