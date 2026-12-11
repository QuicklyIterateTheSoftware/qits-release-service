-- Branch delivery ledger (qits-1719, qits-1720, qits-3381): where each branch
-- stands in each repository on its way to production, backing
-- GET /release/api/branch-deliveries and BranchDeliveryChanged.
create table branch_delivery (
    project_id   varchar(36) not null,
    project_slug varchar(255),
    repo_id      varchar(36) not null,
    repo_name    varchar(255) not null,
    branch       varchar(512) not null,
    step         varchar(32) not null,
    request_id   varchar(36),
    qualified_id varchar(128),
    fold_sha     varchar(40),
    fold_attempt varchar(255),
    run_id       varchar(64),
    version      varchar(64),
    changed_at   timestamptz not null,
    primary key (repo_id, branch)
);

create index ix_branch_delivery_branch on branch_delivery (branch, project_id);
create index ix_branch_delivery_request on branch_delivery (request_id) where request_id is not null;
