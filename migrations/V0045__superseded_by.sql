-- Record the successor that superseded a red RELEASED request (OBSOLETE,
-- matching Java qits-1471 and ReleaseRequestDto.supersededBy).
alter table release_request add column superseded_by varchar(36) references release_request (id);
