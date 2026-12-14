-- qits-3882: the outcome of each release image build, by the build's owner
-- ref (a hash of request, version, generation and image). A restart of the
-- service follows the lease it started, or answers the outcome it stored,
-- rather than building a pushed image again. A Republish bumps the
-- generation, so a retry is a new row.
--
-- state is BUILDING (lease_id names the IMAGE_BUILD lease, credential_id
-- its push token), BUILT (digest is what was pushed) or FAILED (detail
-- says why). A BUILT or FAILED row is never written again.
create table release_image_build (
    owner_ref     text          primary key,
    request_id    varchar(36)   not null references release_request (id) on delete cascade,
    version       text          not null,
    generation    bigint        not null,
    name          text          not null,
    lease_id      text,
    credential_id text,
    state         text          not null,
    detail        text          not null default '',
    digest        text          not null default '',
    created_at    timestamptz   not null,
    updated_at    timestamptz   not null
);

create index ix_release_image_build_request on release_image_build (request_id);
