-- Persisted generated release-notes files (docs/release-notes/<version>/*) for
-- a CUTTING/TAGGED/PUBLISHING/DEPLOYING/MERGING release, served to the release
-- commit step via GET /release/api/release-commit-files and cleared once the
-- release is finalized or superseded (qits-6230).
alter table release_release add column generated_files jsonb;
