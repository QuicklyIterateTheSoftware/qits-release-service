-- qits-3721: what a person did about a parity entry from the parity view:
-- filed a ticket to add the operation to the app that lacks it (add), to
-- drop it from the app that makes it (remove), or had the exclusion
-- committed to the lacking app's release.yml on a maintenance branch and
-- put on a release request (ignore). One row per entry and kind, so a
-- second click answers the first one's row. state is pending while the
-- outside call runs, done once it answered.
create table release_parity_action (
    project_id           varchar(64)  not null,
    provider             varchar(128) not null,
    operation_id         varchar(256) not null,
    made_by              varchar(128) not null,
    kind                 varchar(16)  not null check (kind in ('add', 'remove', 'ignore')),
    state                varchar(16)  not null check (state in ('pending', 'done')),
    ticket               varchar(64),
    repo_id              varchar(64),
    branch               varchar(255),
    commit_sha           varchar(40),
    request_id           varchar(36),
    request_qualified_id varchar(64),
    reason               text,
    actor                varchar(255) not null,
    created_at           timestamptz  not null,
    updated_at           timestamptz  not null,
    primary key (project_id, provider, operation_id, made_by, kind)
);
