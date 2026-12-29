-- What the live API (internal/feed, qits-5566) compares to see a change.

-- name: ListRequestPrints :many
-- A print of each watched request, and of the open and lately changed ones of
-- the watched projects (ids or slugs), or of all with @every_project: it differs once something a page shows
-- of the request was written, by whichever instance. A row's xmin changes with
-- every write of it, one that sets no time too; what a pass writes again
-- unchanged (gates, verdicts, volumes) goes in by its content.
select r.id, r.qualified_id, r.repo_id, r.project_id, coalesce(r.project_slug, '')::text as project_slug, r.state,
  md5(concat_ws('|', r.xmin::text,
    (select string_agg(concat_ws(',', g.kind, g.state, g.detail), ';' order by g.kind) from release_gate g where g.request_id = r.id and g.sha = r.merged_sha),
    (select string_agg(concat_ws(',', b.state, b.reason, b.detail, b.step_run_id), ';' order by b.sha) from release_build_verdict b where b.request_id = r.id and b.sha = r.merged_sha),
    (select concat_ws(',', v.state, v.target_id, v.synced_sha, v.attempts, v.detail) from release_volume v where v.request_id = r.id),
    (select string_agg(concat_ws(',', c.id, c.container_id, c.state), ';' order by c.id) from release_container c where c.request_id = r.id),
    (select concat_ws(',', count(*), sum(s.xmin::text::bigint)) from release_step_run s where s.request_id = r.id),
    (select concat_ws(',', count(*), sum(w.xmin::text::bigint)) from release_worktree w where w.request_id = r.id),
    (select concat_ws(',', count(*), sum(a.xmin::text::bigint)) from release_automation a where a.request_id = r.id),
    (select concat_ws(',', count(*), sum(l.xmin::text::bigint)) from release_release l where l.request_id = r.id),
    (select concat_ws(',', count(*), sum(i.xmin::text::bigint)) from release_image_build i where i.request_id = r.id),
    (select concat_ws(',', count(*), sum(o.xmin::text::bigint)) from release_request_source o where o.request_id = r.id),
    (select concat_ws(',', count(*), sum(p.xmin::text::bigint)) from release_request_participant p where p.request_id = r.id),
    (select concat_ws(',', count(*), sum(d.xmin::text::bigint)) from release_approval d where d.request_id = r.id),
    (select concat_ws(',', count(*), sum(h.xmin::text::bigint)) from release_thread h where h.request_id = r.id),
    (select count(*) from release_automation_waiver u where u.request_id = r.id)
  ))::text as print
from release_request r
where r.id = any(@requests::text[])
   or (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
      and not r.legacy and (r.state <> all(@ended::text[]) or r.updated_at >= @since)
order by r.id;
