-- qits-4314: the release history of the retired Java qits-projects service
-- (2026-09-10 to 2026-12-11), imported once. Owner decision 2026-12-21: the
-- one exception, for history, to "nothing is ported or imported".
--
-- An operator copied the old tables unchanged into the schema
-- legacy_projects of this database. This file reads them into the service's
-- tables as legacy rows: ended requests only, with their refs marked deleted,
-- so no sweep, fold, gate, queue or release ever takes one up. Pipeline runs,
-- releases, tag and merge records, build statuses and notices are left out.
--
-- Old numbers collide with the new ones (numbering restarted per repository),
-- so a number is unique among non-legacy rows only; a legacy row is unique
-- by its qualified id (<repo name>-rr-<n>).
alter table release_request add column legacy boolean not null default false;

alter table release_request drop constraint uk_release_request_number;
create unique index uk_release_request_number on release_request (repo_id, number) where not legacy;
create unique index uk_release_request_legacy_qualified on release_request (lower(qualified_id)) where legacy;

do $$
declare
    -- The requests the old database held (ticket qits-4314).
    want_requests constant bigint := 11757;
    staged  bigint;
    got     bigint;
    n       bigint;
begin
    if to_regnamespace('legacy_projects') is null then
        -- No staging: a fresh database (tests, a new estate) has nothing to
        -- import. A database that already holds older requests is the live
        -- one with the staging step not done: stop.
        if exists (select 1 from release_request where created_at < timestamptz '2026-12-12T00:00:00Z') then
            raise exception 'qits-4314: schema legacy_projects is missing, but release_request has rows from before 2026-12-12: stage the old qits_projects tables first';
        end if;
        return;
    end if;

    -- The requests. A state the service treats as open becomes WITHDRAWN:
    -- the service that ran them is gone.
    insert into release_request (
        id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
        fold_branch, main_branch, state, queued_behind, merged_sha, detail, conflict, fold_owed_at,
        created_at, updated_at, refs_deleted_at, refs_attempts, refs_due_at, version, retryable,
        deploy_hold, deploy_hold_by, deploy_hold_at, deploy_hold_reason,
        attempt_started_at, attempt_finished_at, state_since, stalled_at, timing_valid, superseded_by, legacy)
    select o.id, o.repo_id, o.project_id, 'qits', o.repo_name,
           coalesce((select n.short_slug from release_request n
                     where n.repo_id = o.repo_id and not n.legacy
                     order by n.created_at desc, n.id limit 1), ''),
           o.number, o.qualified_id, o.backing_branch, 'main',
           case when o.state in ('FINALIZED', 'WITHDRAWN', 'OBSOLETE') then o.state else 'WITHDRAWN' end,
           null, o.merged_sha,
           left(case when o.state in ('FINALIZED', 'WITHDRAWN', 'OBSOLETE') then d.detail
                     else 'Ended when qits-projects retired (2026-12-11); was ' || o.state || coalesce(': ' || d.detail, '')
                end, 4000),
           null, null,
           o.created_at, o.updated_at, o.updated_at, 0, null, o.version, false,
           coalesce(o.deploy_hold, false), o.deploy_hold_by, o.deploy_hold_at, left(o.deploy_hold_reason, 120),
           o.created_at, o.updated_at, o.updated_at, null, false,
           case when exists (select 1 from legacy_projects.release_request s where s.id = o.superseded_by)
                then o.superseded_by end,
           true
    from legacy_projects.release_request o
    cross join lateral (
        -- The old detail, then the old conflict detail.
        select nullif(concat_ws(E'\n', nullif(o.detail, ''), nullif(o.conflict_detail, '')), '') as detail
    ) d
    on conflict do nothing;

    select count(*) into staged from legacy_projects.release_request;
    select count(*) into got from release_request where legacy;
    if got < greatest(staged, want_requests) then
        raise exception 'qits-4314: % legacy requests imported, want % (staged %)', got, greatest(staged, want_requests), staged;
    end if;
    if exists (select 1 from release_request where legacy and state not in ('FINALIZED', 'WITHDRAWN', 'OBSOLETE')) then
        raise exception 'qits-4314: a legacy request is in an open state';
    end if;

    -- Each child table: rows of imported requests only, every one of them.
    insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join, head_sha)
    select s.request_id, s.name, coalesce(s.priority, 'MEDIUM'), s.added_by, coalesce(s.added_at, r.created_at),
           coalesce(s.feature, false), coalesce(s.explicit_join, false), null
    from legacy_projects.release_request_source s
    join release_request r on r.id = s.request_id and r.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_source;
    if n <> staged then
        raise exception 'qits-4314: % of % sources imported', n, staged;
    end if;

    insert into release_request_participant (request_id, principal)
    select p.request_id, p.principal
    from legacy_projects.release_request_participant p
    join release_request r on r.id = p.request_id and r.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_participant;
    if n <> staged then
        raise exception 'qits-4314: % of % participants imported', n, staged;
    end if;

    -- An old decision was on one fold: kind SHA. Its roles were one
    -- space-separated text.
    insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind)
    select a.id, a.request_id, a.merged_sha, a.decision, a.actor,
           coalesce(regexp_split_to_array(nullif(btrim(a.approver_roles), ''), '[\s,]+'), '{}'),
           left(a.note, 4000), a.decided_at, 'SHA'
    from legacy_projects.release_request_approval a
    join release_request r on r.id = a.request_id and r.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_approval;
    if n <> staged then
        raise exception 'qits-4314: % of % approvals imported', n, staged;
    end if;

    insert into release_approval_notice (request_id, sha, requirement_id, state, announced_at)
    select x.request_id, x.merged_sha, x.requirement_id, x.state, x.announced_at
    from legacy_projects.release_request_approval_notice x
    join release_request r on r.id = x.request_id and r.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_approval_notice;
    if n <> staged then
        raise exception 'qits-4314: % of % approval notices imported', n, staged;
    end if;

    -- The requirements of each request's last fold, from the notices
    -- announced on it and not voided there, with their reading: the
    -- request's approval is then computed from stored rows. A request with
    -- no such notice (notices began 2026-10-22) gets no reading, so its
    -- approval stays unknown rather than "not required". Positions follow
    -- the service's requirement order (internal/requests).
    insert into release_approval_requirement (request_id, sha, requirement_id, position, reason, admits, excludes_authors, detail)
    select distinct on (x.request_id, x.requirement_id)
           x.request_id, x.merged_sha, x.requirement_id,
           case when x.requirement_id = 'manual-review' then 100
                when x.requirement_id = 'config-directory' then 200
                when x.requirement_id = 'artifact-declarations' then 300
                when x.requirement_id = 'no-changes' then 400
                when x.requirement_id like 'contract:%' then 500
                when x.requirement_id like 'automation:%' then 600
                else 700 end,
           left(coalesce(x.reason, ''), 1000),
           coalesce(regexp_split_to_array(nullif(btrim(x.admits), ''), '[\s,]+'), '{}'),
           coalesce(x.excludes_authors, false),
           coalesce(string_to_array(nullif(x.detail, ''), ', '), '{}')
    from legacy_projects.release_request_approval_notice x
    join release_request r on r.id = x.request_id and r.legacy and r.merged_sha = x.merged_sha
    where x.state <> 'VOID'
      and not exists (select 1 from legacy_projects.release_request_approval_notice v
                      where v.request_id = x.request_id and v.merged_sha = x.merged_sha
                        and v.requirement_id = x.requirement_id and v.state = 'VOID')
    order by x.request_id, x.requirement_id, x.announced_at desc
    on conflict do nothing;

    insert into release_approval_reading (request_id, sha, read_at)
    select q.request_id, q.sha, min(x.announced_at)
    from release_approval_requirement q
    join release_request r on r.id = q.request_id and r.legacy
    join legacy_projects.release_request_approval_notice x
      on x.request_id = q.request_id and x.merged_sha = q.sha and x.requirement_id = q.requirement_id
    group by q.request_id, q.sha
    on conflict do nothing;

    insert into release_request_source_move (branch, from_request, to_request, minted, moved_by, reason, moved_at)
    select m.branch, m.from_request_id, m.to_request_id, false, m.moved_by, left(coalesce(m.reason, ''), 1000), m.moved_at
    from legacy_projects.release_request_source_move m
    join release_request f on f.id = m.from_request_id and f.legacy
    join release_request t on t.id = m.to_request_id and t.legacy
    order by m.moved_at, m.id;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_source_move;
    if n <> staged then
        raise exception 'qits-4314: % of % source moves imported', n, staged;
    end if;

    insert into release_upstream_override (request_id, upstream_request_id, decided_by, decided_at, note)
    select u.request_id, u.upstream_request_id, u.decided_by, u.decided_at, left(u.note, 4000)
    from legacy_projects.release_request_upstream_override u
    join release_request r on r.id = u.request_id and r.legacy
    join release_request p on p.id = u.upstream_request_id and p.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_upstream_override;
    if n <> staged then
        raise exception 'qits-4314: % of % upstream overrides imported', n, staged;
    end if;

    insert into release_automation_waiver (id, request_id, merged_sha, actor, reason, waived_at)
    select w.id, w.request_id, w.merged_sha, w.actor, left(coalesce(w.reason, ''), 4000), w.waived_at
    from legacy_projects.release_request_automation_waiver w
    join release_request r on r.id = w.request_id and r.legacy
    on conflict do nothing;
    get diagnostics n = row_count;
    select count(*) into staged from legacy_projects.release_request_automation_waiver;
    if n <> staged then
        raise exception 'qits-4314: % of % automation waivers imported', n, staged;
    end if;

    -- A branch's last delivery: only for a (repository, branch) the
    -- service has not recorded itself.
    insert into branch_delivery (project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id,
                                 fold_sha, fold_attempt, run_id, version, changed_at)
    select b.project_id, 'qits', b.repo_id, coalesce(b.repo_name, ''), b.branch, b.step, b.request_id, b.qualified_id,
           b.fold_sha, left(b.fold_attempt, 255), b.run_id, b.version, b.changed_at
    from legacy_projects.branch_delivery b
    on conflict (repo_id, branch) do nothing;
end
$$;
