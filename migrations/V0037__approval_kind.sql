-- qits-4032: an approval holds for one fold (SHA, as every approval did
-- before) or for the release request (REQUEST): a REQUEST approval recorded
-- at one fold still counts at every later fold of the same request, for as
-- long as the approval carry policy keeps it. Only the decision carries; the
-- build verdict, the automations and every other gate stay per fold.
alter table release_approval add column kind varchar(16) not null default 'SHA';
alter table release_approval add constraint ck_release_approval_kind check (kind in ('SHA', 'REQUEST'));
