-- The signing keys, sealed (qits-4180). A sealed value is passed as
-- base64 text and decoded here: Open cleans every []byte argument as
-- jsonb, which would mangle sealed bytes.

-- name: SigningKey :one
select * from signing_key where kind = $1;

-- name: InsertSigningKey :execrows
-- Stores the kind's key unless it has one: a key is never replaced.
insert into signing_key (kind, keystore_sealed, password_sealed, certificate_sha256, source, created_at, created_by)
values (@kind, decode(@keystore_sealed_base64::text, 'base64'), decode(@password_sealed_base64::text, 'base64'),
        @certificate_sha256, @source, @created_at, @created_by)
on conflict (kind) do nothing;

-- name: SealingCheck :one
select check_sealed from sealing_check where id;

-- name: InsertSealingCheck :exec
-- Stores the check value unless there is one: it is never overwritten.
insert into sealing_check (id, check_sealed, created_at)
values (true, decode(@check_sealed_base64::text, 'base64'), @created_at)
on conflict (id) do nothing;
