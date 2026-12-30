-- Ed25519 daemon release-signing keys (qits-6018, epic qits-5995).
-- Private seeds are sealed at rest under QITS_RELEASE_SEALING_KEY, sharing
-- sealing_check with signing_key.
create table daemon_signing_key (
    fingerprint text primary key,
    public_key  text not null unique,
    seed_sealed bytea not null,
    active      boolean not null,
    created_at  timestamptz not null,
    created_by  text not null,
    retired_at  timestamptz,
    check (not (active and retired_at is not null))
);

create unique index daemon_signing_key_one_active
    on daemon_signing_key (active) where active;
