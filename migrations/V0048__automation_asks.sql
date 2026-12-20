-- qits-3831: an automation kind a request was asked for, which applies only
-- when asked (memory-limit). `qits release-request regenerate --kind
-- memory-limit` stores it; every later fold of the request then owes the
-- kind a run. One row per request and kind; a newer ask names its asker.
create table release_automation_ask (
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    kind       varchar(40)  not null,
    asked_by   varchar(255) not null,
    asked_at   timestamptz  not null,
    primary key (request_id, kind)
);
