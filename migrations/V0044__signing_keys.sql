-- qits-4180 (epic qits-2397): the Android signing key, sealed at rest with
-- AES-256-GCM under QITS_RELEASE_SEALING_KEY, which lives in another
-- database (a qits-deployments secret setting): a dump of this one opens
-- nothing. One key per kind; a key is never replaced.
create table signing_key (
    kind               text primary key check (kind = 'android'),
    keystore_sealed    bytea not null,
    password_sealed    bytea not null,
    certificate_sha256 text not null,
    source             text not null check (source in ('generated', 'imported')),
    created_at         timestamptz not null,
    created_by         text not null
);

-- The sealing key's check value: a known text sealed under the sealing key
-- that sealed the first key. A start whose sealing key does not open it is
-- refused, so a changed sealing key is found at once, never by a release
-- that cannot sign. One row; it is never overwritten.
create table sealing_check (
    id           boolean primary key default true check (id),
    check_sealed bytea not null,
    created_at   timestamptz not null
);
