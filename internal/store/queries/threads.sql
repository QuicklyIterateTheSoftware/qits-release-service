-- name: InsertThread :one
insert into release_thread (id, request_id, started_by, started_at, anchor_path, anchor_line_start, anchor_line_end, anchor_sha,
    original_path, original_line_start, original_line_end, original_sha, started_by_agent_id)
values (@id, @request_id, @started_by, @started_at, @anchor_path, @anchor_line_start, @anchor_line_end, @anchor_sha,
    @anchor_path, @anchor_line_start, @anchor_line_end, @anchor_sha, @started_by_agent_id)
returning *;

-- name: GetThread :one
select * from release_thread where id = $1;

-- name: ListThreads :many
-- A request's threads, oldest first.
select * from release_thread where request_id = $1 order by started_at, id;

-- name: ListUnresolvedThreads :many
select * from release_thread where request_id = $1 and not resolved order by started_at, id;

-- name: ListThreadsToReanchor :many
-- The threads whose anchor follows the fold: unresolved, anchored, not
-- outdated, and on another fold than sha.
select * from release_thread
where request_id = @request_id and not resolved and not anchor_outdated and anchor_path is not null
  and anchor_sha is distinct from @sha::text
order by started_at, id;

-- name: MoveAnchor :execrows
-- Moves a thread's anchor onto a new fold, only from the fold it was read on.
update release_thread
set anchor_path = @path, anchor_line_start = @line_start, anchor_line_end = @line_end, anchor_sha = @sha::text,
    anchor_outdated = @outdated
where id = @id and anchor_sha = @from_sha::text and not anchor_outdated;

-- name: SetThreadResolved :one
update release_thread set resolved = @resolved, resolved_by = @resolved_by, resolved_by_agent_id = @resolved_by_agent_id, resolved_at = @resolved_at
where id = @id
returning *;

-- name: SetUnattendedTicket :exec
update release_thread set unattended_ticket = @ticket, unattended_last = @last where id = @id;

-- name: InsertComment :one
insert into release_thread_comment (id, thread_id, author, author_agent_id, body, created_at, revision)
values (@id, @thread_id, @author, @author_agent_id, @body, @created_at, 1)
returning *;

-- name: GetComment :one
select * from release_thread_comment where id = $1;

-- name: EditComment :one
update release_thread_comment set body = @body, edited_at = @edited_at, revision = revision + 1
where id = @id
returning *;

-- name: ListComments :many
-- The comments of a thread, in the order they were written.
select * from release_thread_comment where thread_id = $1 order by created_at, id;

-- name: ListCommentsOfThreads :many
select * from release_thread_comment where thread_id = any(@thread_ids::text[]) order by created_at, id;

-- name: ListReadsOf :many
-- What reader read of the comments named.
select * from release_thread_comment_read where reader = @reader and comment_id = any(@comment_ids::text[]);

-- name: MarkRead :exec
-- Marks a comment read at a revision; an older revision never overwrites a newer one.
insert into release_thread_comment_read (comment_id, reader, revision, read_at)
values (@comment_id, @reader, @revision, @read_at)
on conflict (comment_id, reader) do update
set revision = greatest(release_thread_comment_read.revision, excluded.revision), read_at = excluded.read_at;

-- name: DeleteReadsOf :execrows
-- A removed agent's read state (AgentRemoved).
delete from release_thread_comment_read where reader = $1;
