-- qits-3721: the reports a request's folds submit, one per fold commit and
-- kind. The first kind is `parity`, the pact parity check's report: what
-- one of two mirrored consumers makes and the other does not. payload is
-- the kind's JSON as the API answers it; repo_id lets a repository's
-- newest released report be found without walking its requests.
create table release_request_report (
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    sha        varchar(40)  not null,
    kind       varchar(32)  not null,
    repo_id    varchar(64)  not null,
    payload    jsonb        not null,
    created_at timestamptz  not null,
    primary key (request_id, sha, kind)
);

create index ix_release_request_report_repo on release_request_report (repo_id, kind);
