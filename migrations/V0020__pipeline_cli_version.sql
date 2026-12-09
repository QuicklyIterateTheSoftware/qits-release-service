-- The qits CLI version a fold's plan resolved from the registry (qits-3601):
-- every step of that pipeline, a rerun too, uses it. Null: none was
-- resolved (no CLI package set, or the version is set by QITS_ARTIFACTS_CLI_VERSION).
alter table release_pipeline add column cli_version text;
