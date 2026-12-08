-- name: InsertShadowPair :exec
-- A pair for a Java request, once: the first event's facts stay.
insert into shadow_pair (java_request_id, java_qualified_id, repo_id, repo_name, project_id, java_opened_at,
                         created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $7)
on conflict (java_request_id) do nothing;

-- name: GetShadowPair :one
select * from shadow_pair where java_request_id = $1;

-- name: SetShadowJavaState :exec
-- The Java request's newest state, its names, and its end once it ended.
update shadow_pair
set java_state = @state::text,
    java_qualified_id = coalesce(sqlc.narg(qualified_id)::text, java_qualified_id),
    repo_name = coalesce(sqlc.narg(repo_name)::text, repo_name),
    java_ended_state = coalesce(sqlc.narg(ended_state)::text, java_ended_state),
    java_ended_at = coalesce(java_ended_at, case when sqlc.narg(ended_state)::text is not null then @at::timestamptz end),
    java_version = coalesce(sqlc.narg(version)::text, java_version),
    updated_at = @at::timestamptz
where java_request_id = $1;

-- name: SetShadowMirror :exec
-- The request of this service that mirrors the Java one, and why the
-- mirror is not whole, when it is not.
update shadow_pair
set release_request_id = $2, release_qualified_id = $3, detail = $4, updated_at = @at::timestamptz
where java_request_id = $1;

-- name: InsertShadowJavaFold :exec
-- A Java fold, at the first time it was announced.
insert into shadow_java_fold (java_request_id, sha, folded_at) values ($1, $2, $3)
on conflict (java_request_id, sha) do nothing;

-- name: SetShadowJavaFold :exec
-- A newer Java fold: Java's verdict on the older one no longer counts.
update shadow_pair
set java_fold_sha = @sha::text, java_fold_at = sqlc.narg(folded_at)::timestamptz,
    java_verdict = null, java_verdict_sha = null, java_verdict_at = null, updated_at = @at::timestamptz
where java_request_id = $1 and java_fold_sha is distinct from @sha::text;

-- name: SetShadowJavaVerdict :exec
-- Java's verdict on its newest fold; the newest run's verdict wins.
update shadow_pair
set java_verdict = @verdict::text, java_verdict_sha = @sha::text, java_verdict_at = @verdict_at::timestamptz,
    updated_at = @at::timestamptz
where java_request_id = $1 and java_fold_sha = @sha::text;

-- name: ListShadowComparisons :many
-- Every pair, newest first, with both sides' fold, verdict and fold time.
-- This service's side is read from its request: its current fold, the
-- build verdict of that fold and the time the fold first landed.
select p.java_request_id, p.java_qualified_id, p.repo_id, p.repo_name, p.project_id, p.java_opened_at,
       p.java_state, p.java_ended_state, p.java_fold_sha, p.java_verdict, p.java_verdict_sha, p.java_verdict_at,
       jf.folded_at as java_verdict_fold_at, p.detail,
       p.release_request_id, p.release_qualified_id,
       r.state as release_state, r.merged_sha as release_fold_sha, r.created_at as release_created_at,
       v.state as release_build_state, v.updated_at as release_verdict_at,
       f.finished_at as release_fold_at
from shadow_pair p
left join shadow_java_fold jf on jf.java_request_id = p.java_request_id and jf.sha = p.java_verdict_sha
left join release_request r on r.id = p.release_request_id
left join release_build_verdict v on v.request_id = r.id and v.sha = r.merged_sha
left join release_request_fold f
    on f.request_id = r.id and f.sha = r.merged_sha and f.outcome in ('FOLDED', 'UNCHANGED')
    and not exists (select 1 from release_request_fold e
                    where e.request_id = f.request_id and e.sha = f.sha and e.outcome in ('FOLDED', 'UNCHANGED')
                      and e.id < f.id)
where sqlc.narg(repo_id)::text is null or p.repo_id = sqlc.narg(repo_id)::text
order by p.java_opened_at desc, p.java_request_id
limit sqlc.narg(max_rows)::bigint;

-- name: ListHeldShadowPairs :many
-- The mirrors that build on after their Java request was released: still
-- open, with the build verdict of their current fold.
select p.java_request_id, p.java_qualified_id, p.repo_id, p.java_ended_state,
       coalesce(p.java_ended_at, p.updated_at)::timestamptz as ended_at, p.java_version,
       r.id as release_request_id, v.state as build_state
from shadow_pair p
join release_request r on r.id = p.release_request_id
left join release_build_verdict v on v.request_id = r.id and v.sha = r.merged_sha
where p.java_ended_state = any(@held::text[]) and r.state = any(@open::text[])
order by ended_at
limit 100;
