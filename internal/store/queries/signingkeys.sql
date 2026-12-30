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

-- Ed25519 daemon release-signing keys (qits-6018).

-- name: ListDaemonSigningKeys :many
select * from daemon_signing_key
where retired_at is null
order by active desc, created_at desc, fingerprint asc;

-- name: ActiveDaemonSigningKey :one
select * from daemon_signing_key
where active
limit 1;

-- name: DaemonSigningKeyByFingerprint :one
select * from daemon_signing_key
where fingerprint = $1;

-- name: DeactivateDaemonSigningKeys :exec
update daemon_signing_key
set active = false
where active;

-- name: InsertDaemonSigningKeyIfNoActive :execrows
insert into daemon_signing_key (fingerprint, public_key, seed_sealed, active, created_at, created_by)
values (@fingerprint, @public_key, decode(@seed_sealed_base64::text, 'base64'), true, @created_at, @created_by)
on conflict do nothing;

-- name: InsertDaemonSigningKey :exec
insert into daemon_signing_key (fingerprint, public_key, seed_sealed, active, created_at, created_by)
values (@fingerprint, @public_key, decode(@seed_sealed_base64::text, 'base64'), @active, @created_at, @created_by);

-- name: RetireDaemonSigningKey :execrows
update daemon_signing_key
set retired_at = @retired_at
where fingerprint = @fingerprint and not active and retired_at is null;
