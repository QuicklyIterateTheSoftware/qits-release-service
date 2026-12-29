# AGENTS.md: qits-release-service

The qits-release service. README.md says what it does; this file is the rules for changing it.

## Build

    go vet ./... && go test ./...

No test skips: a test runs or fails. The Postgres tests start an embedded Postgres (pgtest, README.md
"Building and tests"); a test package that needs one calls `testkit.Main` from its `TestMain`.

## Rules

- **The API follows the Java release APIs** of `qits-projects-service` (`ReleaseRequestController`,
  `ProjectReleaseRequestsController`, `BranchDeliveriesController`): same sub-paths, same roles,
  under `/release/api`. A consumer only swaps the base.
- **Nothing is ported or imported** from the Java flow (owner ruling 2026-12-07): a fresh database,
  new names (`<short slug>-rr-<n>`, `rel/` branches). One exception, for history (owner decision
  2026-12-21, qits-4314): `V0049` imports the old requests as `legacy` rows, ended, with their refs
  marked deleted. A legacy row is history only: a query that finds work, a repository's last
  release or a timing sample leaves it out (`not legacy`), and its number is not unique.
- **Roles are the route table's.** An operation's roles are in `internal/api` (`Routes`), by the Java
  controllers.
- **The API is generated.** `docs/openapi.yml` first, then `openapigen generate` (README, "Routes");
  never edit `internal/apigen`.
- **No open mode.** A missing setting stops the start (owner ruling): no bypass flag, not for dev
  and not for tests. Tests sign tokens with the fake idp in `internal/testkit`.
- **Contracts are the library's.** Declare them in `.config/qits/release.yml` and call
  qits-integrations-golib `contracts` from `internal/contracts`; keep no contract logic here. A new
  outbound call needs a pact row or a library kit (`TestEveryCallHasAPact`); a new route needs its
  operation in the OpenAPI document (`TestOpenAPI`).
- A Postgres query is SQL compiled by sqlc on pgx; commit the generated code.
- **One request write, one lock.** Every write on a repository's requests runs in `requests.Service.tx`,
  which locks that repository's `repository_counter` row first.
- **Events go out through `internal/events` only.**
- **A listener's consumer id is storage** (`release-branch-moves`, `release-deployments`, `release-thread-unattended`, `release-thread-reads-gc`, `release-repository-renames`): never rename it.
- **A fold is owed, then folded.** A change sets `fold_owed_at` by the database clock; a fold clears
  only what was owed before it began. Never fold inside a write's transaction.
- **No service bearer in a step.** A step gets at most a token of its own, commissioned for its
  lease and deleted when the lease ends (`internal/checkout`). The volume, the store and every step
  are trusted (owner ruling 2026-12-09); the token never lands on a command line, the volume or a log.
- **Every detail is stored through `checkout.clip`**, which redacts bearers; a step's log or an
  error never reaches a detail, an event or an API answer unredacted.
- **No token or credential in a build step**: it runs the repository's code. A step that needs one
  is OWED, never given one. A step that must reach this service proves itself with its nonce, as the
  report step does (`PUT /release/api/step-report`, qits-5225).
- **A run builds its own images** (qits-3959, `internal/checkout/ownbuilds.go`). An IMAGE_BUILD
  lease becomes a command in the request's container, run by rootless BuildKit there, under the
  command's memory, with no credential: it builds from the worktree and pulls through the node's
  image cache. A release image's build exports an OCI image layout onto the volume, and the
  target's preparer pushes it with the build's push token as a file (qits-4259,
  `internal/checkout/imagepush.go`, skopeo from release-tools), refusing any link in the layout.
  It pushes a hard-link snapshot in the request's git store, read-only to the container, never a
  copy, and removes the layout and the snapshot when the push ends; a failed build removes its
  own layout, and a push out of disk names the disk error (qits-4285).
  A copy that fails is tried again, at most five times, unless no later try can change the error
  (`lasting` in the script; qits-5117); skopeo's own `--retry-times` stays off.
  The push exits 0 only once it pushed the build's digest, which is stored with it, so a push
  log qits-system withholds after a runner restart never fails a pushed image (qits-4267).
  An image is BUILT, and a publish step with an unread log passes, only on what qits-artifacts
  answers it holds (`internal/checkout/holdings.go`, qits-5285), never on an exit code alone.
  The `CREDENTIAL_IN_CONTAINER` guard has no exception for image builds. The node's shared builder
  takes a build only when the command exits 75 (the container has no builder of its own) or 74 (the
  Dockerfile needs a network of its own, qits-5760), or a value cannot be passed safely; keep it that way.
- **Nothing runs as root in a node's image builder** (`internal/imagebuilder`, qits-5760): README, "The
  shared image builder of a node", says why. A build is stored before it gets the address, and a
  clean-up deletes nothing while a list of pins was never read. It listens on the network with TLS and
  client certificates only, and no RUN step may ever get one.
- **A gate fails closed.** A verdict is green only from steps that passed at that fold commit;
  never from the absence of a failure.
- **Values reach a step through its environment**, checked against a strict pattern first, never
  spliced into the script's text.
- **No script copies a file with `cp`** (qits-5574, `TestNoScriptCopiesWithCp`): `cp` of a file just
  written waits on ZFS for the disks of the whole node, up to a minute. A platform step uses `qits_copy`
  (`into.sh`, which also replaces a planted link), the others `cat` or `tar` to `tar` with `pipefail`.
- Never edit an applied migration; add `V<next>__<name>.sql`.
- The module path is `qits.<QITS_DOMAIN>/qits-release-service`; the domain is never built into
  addresses, which come from the environment. The prefix of the platform's modules is
  `QITS_GO_MODULE_PREFIX`, `qits.<QITS_DOMAIN>` only by default: a module name never follows the
  domain, and an address never follows the prefix. The prefix's one other use is to recognise the
  sources' registry, `registry.<prefix>`, in a `package-lock.json` (qits-4826): nothing is read from it.
