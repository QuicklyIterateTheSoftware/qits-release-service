-- name: PutReport :exec
-- A fold's report of one kind; a step that runs again replaces it.
insert into release_request_report (request_id, sha, kind, repo_id, payload, created_at)
values (@request_id, @sha, @kind, @repo_id, @payload, @created_at)
on conflict (request_id, sha, kind) do update set payload = excluded.payload, created_at = excluded.created_at;

-- name: GetReport :one
select * from release_request_report where request_id = @request_id and sha = @sha and kind = @kind;

-- name: ListRequestReports :many
-- A request's reports at one fold commit, by kind.
select * from release_request_report where request_id = @request_id and sha = @sha order by kind;

-- name: GetReleasedReport :one
-- A repository's report of one kind at the release main held for
-- not_request: the fold commit of the newest real release that was tagged,
-- of another request. Once not_request has a tagged real release itself,
-- only releases tagged before its first one count, so a finished request
-- keeps the base its fold was built on rather than a later release.
select r.*, l.version from release_request_report r
join release_release l on l.request_id = r.request_id and l.fold_sha = r.sha
where r.repo_id = @repo_id and r.kind = @kind and l.mode = 'REAL' and l.tagged_at is not null
  and r.request_id <> @not_request::text
  and l.tagged_at < coalesce((select min(o.tagged_at) from release_release o
      where o.request_id = @not_request::text and o.mode = 'REAL' and o.tagged_at is not null), 'infinity'::timestamptz)
order by l.tagged_at desc, l.id desc
limit 1;

-- name: ListProjectReleasedReports :many
-- Each repository's report of one kind at its newest release, for a project.
select distinct on (r.repo_id) r.*, q.repo_name, q.project_id, l.version from release_request_report r
join release_release l on l.request_id = r.request_id and l.fold_sha = r.sha
join release_request q on q.id = r.request_id
where (q.project_id = @project::text or q.project_slug = @project::text) and r.kind = @kind
  and l.mode = 'REAL' and l.tagged_at is not null
order by r.repo_id, l.tagged_at desc, l.id desc;
