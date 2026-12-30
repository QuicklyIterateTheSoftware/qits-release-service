# The release DSL

How qits-release describes a release: its phases, the steps in each, and the memory of each step
(feature qits-3373, epic qits-3367). The code is `internal/dsl`; the archetypes are
`internal/archetypes/files/`.

## Two files

- **An archetype** says how a kind of repository releases (`java-service`, `go-library`, …). The
  ten archetypes ship inside qits-release. A repository names one in `.config/qits/release.yml`
  with `archetype: <name>`.
- **`.config/qits/release-steps.yml`** is the repository's own changes: memory per step, and steps
  that replace or add to the archetype's. It is optional.

qits-ci is retired, and qits-release is the only reader of `release.yml`. It reads `archetype:`,
`artifacts:`, `contracts:`, `memory:` and `requires:` there. It refuses `release-request:`, `release:` and `build:` at
planning, naming each one it finds, because nothing runs those slots; the refusal holds whether or
not the repository has a `release-steps.yml`. A repository's own steps go in `release-steps.yml`.

## Phases

| Phase | Runs on | Memory | What it does |
|---|---|---|---|
| `checkout` | the fold, each automation and the release | none: a 0-MB lease, 1000 MB limit | moves the worktree, materialises submodules, checks origins |
| `dependencies` | the fold, the release, and each automation that runs the repository's code | a 0-MB lease and a 1000 MB limit, or its `memory:` | fetches packages into the volume's shared stores |
| `build` | the fold | the step's `memory:` | QA: compile, test, reports, image build without push |
| `publish` | the fold at the release tag | the step's `memory:` | builds and pushes what the release ships |

Checkout and dependencies run as soon as a new fold lands, before any memory is free. Build
runs when its memory is leased. Publish runs after the tag, on the same worktree, so nothing is set
up again.

The steps of a phase run one after another, in order. A failed step stops its phase; only a step
marked `always` (the platform's report step) still runs, and only when the build phase failed
(see "The report step").

A repository declares no checkout steps (qits-4387): they would run in the standing preparer, as the
user of the platform's steps of every other request. A `release-steps.yml` with one is refused at
planning, naming the file and the step. A repository's own steps belong in the dependencies phase.

## Steps

```yaml
archetype: go-service          # an archetype only: its own name
defaults:                      # optional
  image: qits/build-images/ci-slot:latest
  user: build
  timeout: 1800                # seconds
memory-probe: false            # an archetype only, optional: the memory probe (qits-4007)
checkout:     [ <step>, … ]    # an archetype only
dependencies: [ <step>, … ]
build:        [ <step>, … ]
publish:      [ <step>, … ]
```

| Key | Where | Meaning |
|---|---|---|
| `name` | every step, required | Unique within its phase. Overrides name a step as `<phase>/<name>`. |
| `script` | every step, required | A shell script, run in the worktree. Its exit code is the verdict. |
| `image` | optional | An image under `qits/build-images/` with a tag or digest. Default: `ci-slot:latest`, which has every tool the archetypes use. A tag is pinned: the first step of a request asks the registry for the tag's digest, and every step of that request runs that digest. |
| `user` | optional | Never root. Default: `build`, the image's non-root user. |
| `timeout` | optional | Seconds, 1 to 7200. Default 1800. |
| `memory` | build and publish: required; dependencies: optional | The step's memory lease in MB (4 GB is 4000), 1 to 64000. A dependency step without it runs under the fixed 1000 MB limit; a large pnpm or npm install asks for more (the archetypes ask 3000). Refused on checkout steps. |
| `key` | dependencies: required | Lockfile globs. The step runs again only when they change. |
| `buildkit` | build and publish | The step builds images through BuildKit. It is OWED: qits-system and the runner refuse a release lease that carries `BUILDKIT_HOST` (see "Image builds"). |
| `check-outputs` | build | Outputs checked after the step: `entity-diagram`, `screenshot-baselines`, `cli-tapes`, `pacts-go`. |
| `requires` | an archetype's steps only | A list of capabilities (`leases.Capabilities`, today only `kvm`). The step is in the plan only when `release.yml`'s `requires:` lists every one; otherwise the plan is exactly the one without it (qits-4188: android-app's `emulator tests`). A value qits-system does not know, one named twice, or anything but a non-empty list of names is refused naming the file and the line. `release-steps.yml` has no such key: a repository that wants a step just declares it. |
| `makes` | an archetype's publish steps only | What the step makes of the artifacts of `release.yml`, by type (qits-5801): `[{ type: npm, file: declared, sbom: sbom.json }]`. `file:` is the package's file or directory and `sbom:` its SBOM; at least one is there. `declared` is where the release stages it from; else it is the one path the step writes, a directory with all in it, and `{path}` at the start of `sbom:` is the artifact's `path:`. The build checks it ("The files of a release" below). |
| `only-when-declared` | an archetype's steps only | `true`: the step is in the plan only when `release.yml` declares an artifact of a type its `makes:` names (go-service's `SBOMs of the Go modules`). |
| `writes` | publish steps of `release-steps.yml` only | The files the step leaves in the worktree for the release to stage, as clean paths in it: `[golib/.sbom/sbom.json]`. A directory stands for all in it. The release's version is written `<version>`. A step that replaces the archetype's takes nothing over from its `makes:`, so it says here what it writes. |
| `before`, `after` | `release-steps.yml` only | Where a new step goes. Default: the end of its phase. A step that replaces the archetype's step of its name keeps that step's place; it may still say `before:`/`after:` when that place already satisfies it (a repository's `build and test` with `before: build daemon` once the daemon archetype has one), and any other anchor is refused. |

Every parse error names the file, the line and what to write instead.

## The dependency key

A dependency step runs again only when what it fetches may have changed. qits-release keeps, per
worktree and step, the commit of the step's last good run and the step's digest (the SHA-256 of
its image, user and script, `dsl.StepDigest`). When the worktree moves, the step runs again when:

- it never succeeded in that worktree since the volume was held, or its digest changed, or
- the githost says a file changed between that commit and the new one whose path matches a glob
  of its `key:` (`dsl.KeyTouched`), or
- the githost cannot answer, or its list of changes is cut off.

Otherwise the step still starts, with `QITS_DEPS_KEPT=1` (qits-3976). The record of a good run
cannot see the volume: on 2026-12-15 qlana-rr-49 skipped `npm packages` for an unchanged lockfile
while its `node_modules` had lost `.bin`, and the build failed `prettier: not found`. So a run that
ends well writes a mark, `/workspace/state/deps/<worktree>/<digest>`: every path under the
worktree's `node_modules` directories (all the checkout keeps when it moves a worktree). A run
removes the mark before its script starts, so a run that does not end well leaves none. With
`QITS_DEPS_KEPT=1`, a mark and every path in it still there, the step ends at once and fetches
nothing; else it runs its script. One exception: a release in its fold's worktree keeps the step
without that look (qits-4251, "The publish phase"). A glob is a path in the worktree: `*`, `?` and `[…]`
match within a segment, `**` matches any number of segments. Paths under `.git`, `node_modules`
and `target` never count. A step whose globs match nothing runs only when its digest changes.

qits-release cannot read the volume, so it asks the githost, not the worktree. The shared stores
under `/workspace/cache` are kept between runs, so a step that does run downloads only what the
stores lack.

## The volume

A step finds the request's volume at `$QITS_RELEASE_ROOT`, which the driver sets (see "Pipelines,
jobs and steps"); in a RELEASE lease it is `/workspace`. The layout, under that root:

| Path | Holds |
|---|---|
| `/workspace/git` | the one object store (a bare repository) |
| `/workspace/fold` | the fold's worktree; the build runs here, then the release (qits-4251) |
| `/workspace/auto/<kind>-<hash>` | one worktree per automation |
| `/workspace/rel/<version>` | the release's name for the fold's worktree lent to it, a link; a worktree of its own where the fold's could not be lent |
| `/workspace/cache/m2` | Maven: `repository/` and the wrapper's distributions |
| `/workspace/cache/pnpm`, `/workspace/cache/npm` | the pnpm store and the npm cache. pnpm hard-links the store's files into each worktree of the request, so only the first install writes them (qits-5494); it always links and never clones, as a clone on ZFS fails with `ERR_PNPM_EAGAIN`; `npm ci` writes them all each time |
| `/workspace/cache/go/mod`, `/workspace/cache/go/build` | Go's module and build caches, where the node has no shared one: with `QITS_NODE_GO_CACHE` set by the runner, both are in its directory of the day, shared by all requests on the node (qits-5474). pnpm's package details are there too, as `pnpm` |
| `/workspace/cache/gradle` | Gradle's user home (`GRADLE_USER_HOME`): its dependency cache (qits-4186) |
| `/workspace/bundle` | the app the fold's `build and test` made, as hard links, with its commit and version, for the image of its release (qits-5522) |
| `/workspace/state` | kept for the steps; qits-release keeps the dependency keys in its database, the steps their marks (`deps/`) |
| `/workspace/state/release/<version>` | the release's files, written by `stage artifacts` (no token) |

Every step exports `HOME=/tmp/qits-home` (in the container, so a token in `~/.npmrc` ends with the
step), `MAVEN_USER_HOME`, `MAVEN_OPTS=-Dmaven.repo.local=…`, `npm_config_cache`,
`npm_config_store_dir` (pnpm 11 and newer: `pnpm_config_store_dir`), `GOMODCACHE`, `GOCACHE` and `GRADLE_USER_HOME`, so every tool uses the
shared stores. (ci-slot makes `/caches/gradle`, but nothing mounts a volume there in a release
container, so Gradle's home is the volume's like every other store.)

A step whose script calls `./mvnw` finds the wrapper's Maven distribution installed (qits-4767,
`platform/maven-wrapper.sh`). `mvnw` takes any folder at the distribution's path as an installed
Maven, and copies it there file by file from `/tmp`, so two steps in an empty cache, or a copy that
was cut off, ended with `bin/mvn: not found`. The prologue runs `./mvnw --version` into a directory of
its own under `cache/m2/wrapper/qits`, names the finished folder by one rename and then records it
there. Only this runs under a lock (`flock`, which ends with its process), never a build; a second
step waits for it at most 300 s and says so. A folder no record names stays when it is complete and is
replaced when it is not. A script that reaches `mvnw` in another way (a script of the repository's
own, another directory) is not covered: name `./mvnw` in the step.

Every step also gets a directory of its own, `QITS_STEP_TMP` (`mktemp -d /tmp/qits-step.XXXXXX`),
removed when the step ends. The preparer runs several steps at once and they share `/tmp`, so a
step keeps its files there (the git credential helper, the Maven settings, its logs) and never at
a fixed `/tmp` path. The prologue also removes step directories older than a day, which a step
that ends with `exec` or is killed leaves behind.

The volume is written by steps that run the repository's code, and the preparer shows every
request's directory. So the prologue makes the shared stores and `state`, and goes into the
worktree, through no link (qits-4252): `qits_into` (`platform/into.sh`) enters one directory at a
time by its bare name, compares where it then is with where it should be, and makes the next one
from inside it, so a directory swapped while it works leads nowhere either. A link stops the step
with exit 2. It stays on the volume, so a rerun may meet it again: the step's log names the remedy,
`qits release-request relocate`, which gives the request a new volume on another node, and then a
rerun of the step. The one link a step goes through is `rel/<version>`, and only as `../fold`: it then
stands in the request's own `fold`. The platform's checkout replaces a link in place of its
worktree itself. `sign apk` and `fetch deployed pacts` write to
the volume the same way, and replace a file's name that became a link rather than write through it.

The checkout, the submodules' steps and a release's move write and delete in a worktree that a
process left by a build may still change, so they check no path and then use it (qits-4252,
`platform/within.sh`). They stand in the directory they work on and name only what is in it.

- git gets its git directory and the store from the step, never from the worktree. A new
  worktree's part of the store is made for an empty directory of the step and then named after the
  worktree. A submodule's repository is made in the request's store, which the request's container
  cannot write, and moved to `<path>/.git` once the commit is checked out.
- git lists what to remove (`clean --dry-run`, `ls-files`), and `qits_clean` removes it from
  inside the directory that holds it.
- git writes a commit's files by their paths. The kernel holds it to the worktree and its git
  directory (Landlock, `qits_confined`, through `perl`).

Before a step relies on that, it tries it once with real work (`qits_confine_on`): in a directory
of its own in the store, `git/.qits-probe.*`, a confined git makes a repository, commits and checks
the commit out. If any of it fails, git runs as it is for the whole step, and the step's log says why:
"this step does not confine git to the worktree: `<the last error>`". The result stays in the
step's own processes, so nothing on the volume can claim it. After a good trial, a confined git
that fails fails the step, with a line that says so; it never runs again unconfined, since the
repository's code could provoke that.

The service's setting `QITS_RELEASE_CONFINE_GIT=false` (default `true`) turns the confinement off
without a release, for every step that starts after the redeploy:

    echo false | qits deployments settings set --application qits-release --environment dev --key QITS_RELEASE_CONFINE_GIT && qits deployments redeploy --application qits-release --environment dev

The request's container is not ended for these steps. An automation's checkout runs beside other
steps of the request, and a request whose container ended counts on no node, so a tagged release
could lose its place, and its volume with it.

## The git credential

git authenticates with the step's `QITS_TOKEN` through a credential helper the prologue writes
(`dsl.GitCredential`). It answers for one host only: the githost of `QITS_CI_REPOSITORY_URL`, the
address the checkout clones from.

- The config key names that host (`credential.https://<githost>.helper`), so git asks the helper
  for it alone. The helper also reads the `protocol=` and `host=` git gives it and says nothing
  unless they are `https` and exactly that host. Another host, a longer name that holds it, or
  another port gets no token.
- The address must be `https://host[:port]/…`. Missing, not https, or with a user, a query or other
  bytes in the host, the step stops before its script.
- Only the steps whose git reaches the githost get the helper: every checkout step (the platform's
  checkout, its `submodule <path>` steps, an archetype's checkout steps, and `check migration
  versions`, which fetches main). Dependency, build and publish steps get none: they fetch from
  GOPROXY and the registries, and their only git calls are local (the Go SBOM's `file://` clone).
  The release's worktree is moved by the platform's checkout step too (`move to the release
  commit`, "The publish phase"), so no git with a token runs on the volume outside it (the old
  `checkout the tag` script is gone).

### Whose token, and where git may use it

The service's own bearer never goes into a step. Only these platform steps get a token: `checkout`,
each `submodule <path>` step and `fetch deployed pacts` (see below). A submodule step's token names
the submodule's repository in its `repository` claim, not the request's, so it reads that one
repository and no other. Each is a token of the step's own: qits-release commissions it at qits-idp for the step's lease
(the request's project and its githost repository id as claims (`project`, `repository`), and `expiresIn` 30 minutes for the queue, the start limit three times, the step's timeout and a minute; a lease still queued, or first granted, with less left than the start limit, the timeout and a minute is ended and asked for again with a new token, which is no failure) and deletes it when the lease
ends. A token whose delete failed, or that no step holds, is deleted by a later pass. Every other
step, an archetype's checkout steps included, gets no token.

**Which kind** (qits-3509). `checkout` and each `submodule <path>` step only fetch from the githost,
so their token is context kind `repo-read`: its one role is `qits:git:read`, it carries exactly the
two claims and no git refs, the githost lets it run info/refs and upload-pack on its own repository
alone and answers every push 403, and it lives at most 2 hours (`expiresIn` is capped there; past
that cap a queued lease is renewed once its 30 minutes of queue are spent, not on every pass). It is
asked for without the fallback below: an idp that refuses the `repository` claim gives no token, and
the step waits. A step fetches only within its own lease, so no fetch outlives its token: a later
fetch is a later step with a token of its own. Every other step with a token (`fetch deployed
pacts`, `publish artifacts`, an automation's publish and
the release commit) reads or writes the registry or pushes a ref, which `repo-read` cannot, and
keeps context kind `ci-run` (at most 24 hours; an idp older than the `repository` claim refuses
it, and the token is then asked once more without it). That token can clone and fetch any
repository of the githost, pushes only the git refs it is commissioned with, and reaches every
other API that admits `qits:ci-run`; none of those steps runs the repository's code.

The volume, the store and every step are trusted (owner ruling 2026-12-09): the checkout fetches
straight into the store and moves the worktree there. Hygiene stays: the token reaches git only
through the prologue's credential helper, which answers for the githost alone, and never lands on a
command line, in the volume or in a log. Every git call runs with no system or user config.

**One token per command** (qits-4732). A command that an interrupted ask had started is taken over with
its token. A process starts a held command only while the step still has the token it was given: during
a deploy two processes may each have asked for the step.

**The node's git mirror first** (qits-3377). Where the target keeps a git mirror, the runner gives a
release lease `QITS_NODE_GIT_URL=http://<gateway>:47380/git/` while the mirror's git part is healthy
and reached from the lease network. The checkout takes it only in that shape (any other value is
ignored and logged). It then fetches the worktree's branch — or the mirror's default branch where
the mirror lacks it — from `<mirror>/git/<project>/<name>` into the store, before the githost fetch,
with no credential, no redirect followed, a stall limit of 10 s and a total limit of 120 s. The
githost fetch that follows sends only what the mirror lacked; the step logs "fetched N objects from
the node mirror, then M from the git host". A mirror that is down, slow, lacks the repository or
answers garbage costs only time. Objects are named by their content, so a mirror's extra objects
change nothing that is checked out.

**The store borrows the node mirror's objects** (qits-3545). A RELEASE lease names its repository
(`repository: {projectId, name}`), and the runner mounts that repository's objects from the node git
mirror read-only at `/qits-node-git/<project id>/<name>.git/objects` (`QITS_NODE_GIT_OBJECTS`); the
preparer gets the whole mirror at `/qits-node-git` (`QITS_NODE_GIT_MIRROR`), so the path is the same
in both. The step is told the project's UUID in `QITS_CI_PROJECT_ID`. Where that path is a directory
in the container, the checkout:

- writes it as the store's `objects/info/alternates` line. git then reads the mirror's refs as
  "haves" where the whole repository is mounted, so the githost sends only the fold and what the
  mirror lacks. The address mirror fetch above is skipped then;
- writes nothing to the mirror: every write (packs, refs, worktrees, commits, a derived branch, a
  push) goes to the store, and the mount is read-only.

Where the path is not there (a node without the mirror, a lease made before the mirror held the
repository) and the store borrowed before, the store is made whole without the mirror (qits-5090):

- the checkout looks for every ref and every worktree's `HEAD` whose history is not whole. It writes
  them to `qits-lost` in the store, a line `<commit> <ref or worktrees/<entry>/HEAD>` each, and takes
  them out, since git's fetch fails at one that is not whole;
- it fetches the branch again in full (`git fetch --refetch`), and `main` for a release. Then it
  fetches each commit in `qits-lost` that is still not whole by its id, and puts its ref or `HEAD`
  back. This worktree's own ref and the release's `main` are not put back but set anew;
- a commit the githost no longer has is logged and left out. The next checkout of that worktree says
  `moved from an unknown commit` and keeps the installed packages;
- `qits-lost` and then the line are removed last. Where a fetch fails or the step is killed, the next
  checkout puts back what `qits-lost` names, with the mirror or without it. If the mirror is still
  not there, it repairs the store again from the start.

The search reads the whole history, so it runs only here and at no ordinary checkout.

A request's container that does not see a path the store borrows (one made while its runner
updated, qits-4030) would fail every git read, on every rerun. Every step outside the preparer
checks the store's `objects/info/alternates` lines under `/qits-node-git` first, and where one is
not a directory it stops before its script (exit 76, `dsl.LacksBorrowedExit`), naming it. A line
anywhere else is no mount of the runner's and is left to git. That is no failure of the step: its
container ends and the step runs again in a new one. When a new container lacks them too, the
request moves to a node with a free place, or with none it waits in the queue at its place. The
count is kept on the step's runs (`borrow_retries`) and adds up over the move: the third time the
step fails, naming the missing mount.

A build step in which only tests failed also runs again, on the same commit, to find out whether they
are flaky (`test_retries`, at most two; qits-4741). See "Flaky tests" in the README.

The mirror prunes what its refs no longer reach (`fetch --prune` and git's gc). That is a matter of
correctness, so each checkout copies into the store's own packs what its commit needs that no tip
of the mirror reaches and that the store does not hold (`pack-objects --revs --honor-pack-keep`,
the store's packs kept for that call). As a rule that is nothing. Where the mirror's refs are not
mounted (a request's own lease), no tip is known, and the commit's whole history is copied:
correct, but not small.

A shallow store is one the release commit step made with no mirror to borrow from (qits-5087). A
release's checkout leaves it shallow and fetches main with `--depth=1`, since the migration check
reads only main's files. The next checkout of any other worktree fetches the whole history
(`--unshallow`), so a fold's steps never see a cut one.

Automation commits and, on the pipeline runner, the release commit are made in the store and
pushed from there (below, `publish <kind>` and "The release commit").

qits-release runs one step that writes a request's object store at a time: every step of the
checkout phase, the release worktree's and the release commit's included, and an automation's
`publish <kind>` (qits-5503). The three origin checks only read the store and are not held back. The
first checkout makes the store and fetches the history; the other worktrees' steps that write the
store stay `QUEUED` ("Waiting for … which writes the request's object store") until that step ended,
then fetch only what the store lacks. If the first one fails, the next one starts and makes the
store. No step takes a lock on the volume.

`dsl.Render` gives the text a container runs: the prologue, then the script.

The prologue sends every package read through the platform's addresses:

- Maven: it writes global settings (`internal/dsl/platform/maven-settings.xml`) and exports
  `MAVEN_ARGS=-gs <file>`. `qits-maven` goes to `QITS_MAVEN_REPOSITORY_URL`, and every other remote
  repository, Central too, to `QITS_MAVEN_CENTRAL_URL`. A repository's own `-s` settings still
  apply on top. A repository with no settings file no longer reads Maven Central directly.
- Gradle: it writes an init script (`internal/dsl/platform/gradle-init.gradle.kts`) and exports
  its path as `QITS_GRADLE_INIT`; a step runs `gradle -I "$QITS_GRADLE_INIT"`. Before
  `settings.gradle.kts` runs, it sets the `pluginManagement` and `dependencyResolutionManagement`
  repositories to `QITS_MAVEN_REPOSITORY_URL`, then `QITS_MAVEN_GOOGLE_URL` (the platform's cache
  of maven.google.com, default `https://registry.qits.$QITS_DOMAIN/artifacts/maven/google`), then
  `QITS_MAVEN_CENTRAL_URL`, and sets `RepositoriesMode.FAIL_ON_PROJECT_REPOS`, so a project's own
  `repositories {}` fails the build. Repositories the settings script adds itself (`google()`,
  `mavenCentral()`, `gradlePluginPortal()`) are dropped once it has run. A `buildscript {}`
  classpath, which that mode does not cover, gets the same three ahead of its own. AGP's plugin
  markers are on Google Maven and Kotlin's on Central, so no Plugin Portal is needed; Gradle itself
  is the image's, never `services.gradle.org`. Each repository sends `QITS_MAVEN_AUTH_USR`/`PSW`
  when both are set (a build outside a step); a step has neither and needs neither. A plain
  `http://` address (the node mirror) is allowed.
- npm and pnpm: `npm_config_registry` is `QITS_NPM_PROXY_URL`, so an `npx` does not reach
  registry.npmjs.org.
- Go reads only `GOPROXY`, which ends in `off`.

The runner puts its node mirror in these variables. The node mirror adds its own bearer, so a step
reads without a token. Without a node mirror, the defaults are the platform's public names, which
answer 401 to a step with no token.

## Memory

- A checkout step, and a dependency step without `memory:`, leases nothing and runs under a 1000 MB
  limit. With the `pipeline` runner, every command holds its `memory:`, or 1000 MB without one,
  while it runs, and nothing after (qits-3950).
- A build or publish step leases its `memory:`. Its container limit is the same figure.
- A repository changes a figure in `release-steps.yml` (`memory: { build/build and test: 8000 }`)
  or by replacing the step. A replacing step without `memory:` keeps the archetype's figure.
- **The memory probe** (qits-4007). A step asks for what it learned it needs (README, "Learned
  memory"). A step whose peak tracks the limit it runs under (a JVM sizes its heap from it) never
  learns it fits in less. With the probe on, a clean run whose peak reaches 90% of its limit
  (limit-bound) teaches no more than that limit; when the step's figure is the limit of its newest
  limit-bound run and no probe ran among its last 10 runs (and no kill or raise holds its figure
  up), it asks 80% of that limit, rounded up to 64 MB. A probe that exits 0 is a sample like any
  other, so the step then holds the probe figure; one that runs out of memory runs once more at
  the declared figure, charged to no attempt, and no probe runs while it is among the last 10.
  An archetype turns it on with `memory-probe: true`; none does. The Go archetypes are off
  (qits-5462): a Go step's peak does not track its limit, so a peak near the limit means it
  nearly ran out, and it gets its margin. A repository says otherwise in `release.yml` with
  `memory: { probe: true }` or `memory: { probe: false }`; `memory:` takes no other key.
- Images build in BuildKit, outside the lease. A step that only runs `buildctl` leases 1000 MB.
  Until qits-3379 decides how such a step gets a builder without a credential in the step, it is
  OWED in the build phase (see "Image builds" below).

## Target capabilities

A repository whose steps need something only some targets have says so at the top of
`release.yml` (qits-4173):

```yaml
archetype: go-service
requires: [kvm]
```

- `requires:` is a list of capabilities, each one qits-system knows (`leases.Capabilities` in
  qits-system-golib; today only `kvm`, a target whose runner reports `/dev/kvm`). A value it does
  not know, one named twice, or anything but a list of names is refused at planning, naming
  `release.yml` and its line, so a typo never reads as "runs anywhere". `requires: []` and no
  `requires:` ask for nothing.
- It is per request, not per step: one volume pins every step of a request to one target. It is
  read from the plan of the commit a step runs at.
- It also decides which archetype steps are in the plan: a step that declares `requires:` itself
  (see "Steps") is there only when `release.yml` requires each of its capabilities, so
  `archetype: android-app` with `requires: [kvm]` gets the `emulator tests` build step and without
  it the plan it always had (qits-4188).
- It goes on every RELEASE lease of the request (`leases.CreateLease.Requires`): each step's lease,
  and with the `pipeline` runner the request's container, where every command of the request runs,
  its own image builds and automations included. qits-system places such a lease only on a target
  that reports the capability, and while none is connected the lease waits with the reason.
- It does not go on an IMAGE_BUILD lease of the node's shared builder: an image build runs no step
  of the repository's that could need the capability.
- The request's work volume, which decides where every lease of it runs, is held with it too
  (`PUT /work-volumes/{workKey}?requires=kvm`, read from the plan of the request's fold commit):
  qits-system places the volume only on a target that reports every required capability. While
  no connected target does, the request waits unprovisioned at its place in the queue, its
  release timer paused, with the reason as its volume's detail ("No connected release target
  reports kvm, which .config/qits/release.yml requires; this one waits for one."), and is asked
  again soon; it does not hold up the requests behind it. While the githost does not answer, no
  volume is held: it is asked again once it does. A plan that cannot be made still places the
  volume by its `release.yml`'s `requires:` (the request then fails at planning).
- A move picks only a target that reports every required capability: one chosen by most room
  (on command, after a wait for room, off a node over its bound, or when it resumes onto a full
  node) skips a target that does not, and one named on command that does not is refused, with
  force too. A hold that names such a target anyway is refused by qits-system
  (`CAPABILITY_UNSUPPORTED`) and the request is placed by qits-system instead.

## Pipelines, jobs and steps

qits-3601. A fold has one **pipeline**, its commit's (qits-4251). A pipeline has **jobs**. A job has
**steps**. A job is a run of consecutive steps of one worktree's move in one place. Every move of a
worktree of the fold appends its jobs: the fold's, an automation's, the release
commit's, the release's, a replan's and one on a volume held anew. None makes a pipeline of its own;
only a new fold does. The request's git store (`git/` on its volume) is
written only by the platform's code, so the place follows who writes it (qits-3510):

- **PREPARER**: the target's standing preparer, which runs the platform's code alone and mounts
  the store read-write: checkout, submodules, the platform checks, the CLI and deployed-pacts
  fetch, and each automation's publish step (it fetches the fold into the store, commits there and
  pushes). Also the publish phase's platform steps that hold a credential (qits-4249, owner
  decision (a) on qits-3601): `publish artifacts` (a token) and `sign apk`
  (the Android key), and the push of each release image (qits-4259, its push token; see "Where an
  image builds and who pushes it" under "Image builds"). They read the repository's output on the
  volume as data and refuse a link out of the request's directory (the prologue too, see "The
  volume"): the preparer shows every request's directory and holds other requests' secret files.
  And the build phase's `check application consistency` and `check pact parity` (qits-4252,
  `preparerChecks`): in the request's container, a process a dependency step left behind is the same
  user as the check, and could write its log and its exit code. They get no token, write nothing and
  read bounded files through no link out of the request's directory.
- **CONTAINER**: the request's own container, which mounts the store read-only
  (`mountPolicy: GIT_READ_ONLY`): the repository's own dependency steps (go modules, Maven, pnpm
  or npm install), then build, test, the other checks, `submit reports` (why: see "The report
  step"), publish and the automations' runs. A repository's step runs here whatever its name: the
  rule matches phase, name and owner. A step there
  that writes git in its worktree (`git commit`, a hook installed into the store's config) fails,
and so does one that writes the worktree's index, which lives in the store: the automations'
scripts restore their side effects through a private copy of it (`GIT_INDEX_FILE`).

The rule (`placeOf`) only plans: it cuts a move into jobs and stores each job's place. From then on
the stored place decides, where a step starts, where it is looked for and whose memory it holds
(`places`, qits-4252), so both replicas of a rolling deploy, and a restarted one, agree on a step in
flight also when their rules differ. One exception: a step that is handed a platform credential, a
token or the Android key, runs in the preparer whatever its job says.

So the fold's move is up to four jobs: the platform's preparation in the preparer, the repository's
dependency steps in the container, the two build checks in the preparer (`build in the preparer`),
and the rest in the container. A fold with no dependency step of its own has two, as its checks
follow the preparation in the same job. Its container is made with the checkout, stays while the
checks run, and keeps its memory unless another ask waits on the target. An automation's move
ends with a third job, its publish, in the preparer, and a release's publish phase alternates between
the container and the preparer. A command
given a token takes it as a file (`secretFiles`): the step daemon writes it to a 0400 file on a tmpfs
and exports only `QITS_TOKEN_FILE`, so the token is in no process's environment; the platform's
scripts read it from there (or from `QITS_TOKEN` on an older runner) and send it to curl as a
header file, never on a command line. A step that runs this service's binary from the tools
image (`exec qits-release-service …`: an automation's publish, publish artifacts, the release
commit) reads it from the file too (`tool.Secret`, qits-4249; release-tools pins a binary that
does). A request's container holds no platform credential: the checkout refuses
(`CREDENTIAL_IN_CONTAINER`) a command bound for it whose environment holds `QITS_TOKEN`,
`QITS_TOKEN_SUBJECT`, the signing keystore or its password, an image build's registry auth
(`QITS_IMAGE_BUILD_REGISTRY_AUTH`) or git token (`QITS_IMAGE_BUILD_GIT_TOKEN`), or that asks for
secret files. An image build is no exception (qits-4259): one in the request's own BuildKit
carries no credential, and the preparer pushes a release image. The tools
image's binary lags this service, which freezes what it reads (qits-4158): the `check <kind>`
step's `QITS_CHECK_MANIFEST` keeps its `<mode> <blob id> <path>` lines and nothing else, because
an older binary refuses any other line; new check data travels in a new environment variable,
which an older binary ignores, as the screenshot check's references set does in
`QITS_CHECK_REFERENCES` and its PNGs' digests do in `QITS_CHECK_DIGESTS`. `GET …/release-requests/{id}/pipelines`
shows the pipelines, one per fold, newest first, with their jobs and steps; each job names its
worktree, generation and commit. `GET …/steps` is unchanged; each step now also names its `jobId`.

The request's own read shows its current fold alone: its `release` and `pipeline` are the
release and phases of the fold at `mergedSha`, so a fold made after a failed release starts at
PUBLISH PENDING. `GET …/release-requests/{id}/builds` keeps every fold (qits-3929): the current
one first, then the earlier ones newest first, each with its build verdict, its release, its phases
as they ended there, its one `pipeline`, and its `pipelines`: the build attempts, one per move of a
worktree, each with that move's jobs. A move that planned no step (its plan does not compose, its
branch is no name a step takes) is an attempt with no jobs (`release_jobless_move`).

Jobs are planned with every move. The containers are qits-system's leases
(`internal/target/systemtarget`); the steps run through the step daemon that is each container's
first process (`internal/target/daemontarget`, qits-5338), never as qits-system commands:

- The preparer is the RELEASE lease qits-system keeps on each target from one spec (`PUT
  /release-preparer`: the tools image); a request's container is a RELEASE lease of 0 MB. Both are
  resized in place (`PUT /leases/{id}/memory`); a step is offered to the step daemon of either,
  under its attempt's key, which the daemon runs at most once (also after a restart of either
  side). A request's container runs the tools image alone: a step that names another image fails
  when it is planned, unless it is an image build or runs in the preparer.
  - The root of the volume is the variable `QITS_RELEASE_ROOT`, which the driver sets on every
    step. No script names a root. It is `/workspace` in a RELEASE lease and in the request's
    container, and `<root>/<work key>` in the preparer (qits-system-runner-daemon: `/work`). A
    repository's own script reads the variable too.
  - The registries' read addresses (`QITS_MAVEN_*`, Google Maven's `QITS_MAVEN_GOOGLE_URL`
    among them, `QITS_NPM_*`, `GOPROXY`, `GONOSUMDB`) are in the spec of the preparer and of each
    request's container, never in a command's environment. A build in the request's own BuildKit
    gets each that is set as a build arg of the same name, unless the build names it itself.
    The runner puts its node mirror's addresses in place of a spec's, and the node adds its own
    bearer. A command that named the public addresses would override the node's, and get 401: a
    step has no token for the registries.
  - The preparer runs at most `QITS_RELEASE_PREPARER_EXECS` commands at once, for every request on
    its target. A command waits for its turn; that wait has no limit.
  - Release memory (qits-3950). A target's release memory is one budget for its preparer and every
    request's container. Each holds memory only while a command runs in it: before a command, its
    container is grown to what runs in it plus the command's `memory:` (1000 MB without one), and
    the command starts once the runner applied that limit; after it, the container is given back
    all but what still runs. Idle, qits-system holds each at a small floor
    (`release.idle-memory`, 128 MB). A command that does not fit waits in qits-system's queue,
    oldest first. One larger than the target's whole release memory waits for good, and its step
    says so: raise the target's setting. A restarted runner gives back what no command uses.
  - Requests ahead (qits-3950). A request's container is made with its first preparer command, so
    it starts while the checkout runs. A target holds only as many requests as it runs at once;
    when every target is full, qits-system answers the volume hold with `RELEASE_TARGETS_BUSY` and
    the request waits, unprovisioned, asked again on every pass, the highest-priority request
    first, then the oldest; no later one is asked while every target is busy.
  - Run order (qits-3950). A request that started first runs to its end first. qits-system orders
    every ask of a request (container growths, image builds) by the request's start, when its
    volume was held, whenever it is asked; and while the request runs it keeps what its next step
    may need, so no request that started later takes that in the gap between two of its steps. A
    request stops keeping it when its container ends (below), or while it idles at the floor.
  - Priority (qits-3950). Every lease of a request goes at its priority, the highest of its
    sources' (LOWEST 0 to BLOCKING 5), and qits-system orders by priority first, then by start.
    A request of a higher priority does not wait for what a lower one keeps; a step that runs is
    never stopped. When a request's priority changes, the pipeline re-ranks its live container
    (`PUT /leases/{id}/priority`), and qits-system moves every live lease of the request to it.
    It never makes a container; one that ended has nothing to re-rank. A qits-system-golib
    without the call leaves re-ranking off until it is bumped.
  - A request has one container at a time, in the tools image (`QITS_RELEASE_TOOLS_IMAGE`: ci-slot
    with this service's binary), pinned once per request. It starts at 0 MB. A step waits, holding
    nothing, while its memory is not granted. That wait has no limit either.
  - The container ends only (qits-4250):
    - for an approval not given yet: the fold's build is green and its approval gate pending, for
      2 minutes;
    - when its fold is gone: a new fold (at once when a step of the new fold asks for a container,
      after 2 minutes idle when the new fold waits at a gate), or the request is `CONFLICTED` or
      `SOURCE_MISSING`, for 2 minutes;
    - for a step whose `image:` names another tag of the tools image, the only image a step in a
      request's container may name. It gets a container of its own, which costs a container start;
    - when the request ends, before its volume goes, or its target ends it or is lost;
    - when it idled for the idle cap, `QITS_RELEASE_CONTAINER_IDLE_CAP` (default 60 minutes).
    Everywhere else it idles at the memory floor (128 MB) and the request's next step runs in it:
    at the automations and upstream gates, between automation steps, between a build and the
    release when no approval is pending, and after the request's last step until it ends. An
    approval that was already given, or not needed, is no barrier: the release worktree's steps
    run in the same container. A container that idles keeps its node's request place, which is
    why the idle cap bounds it; the request gets a new container when it can run again. A step
    that waits for memory, for its turn or for a preparer command keeps the container, and is not
    idle. While a target's preparer waits for memory, no new request container starts there, and
    the idle ones give back all but the floor to it; none is ended for it.
  - Limits, from the times in the store:
    - A container granted on a target that does not start within `QITS_RELEASE_STEP_START_TIMEOUT`
      is ended and asked for again, twice at most. Then the step fails with "its lease was granted
      and never started on <target>".
    - A command that runs longer than its step's `timeout:` (plus 1 minute) is cancelled, and the
      step fails. The container goes on.
    - A command whose container was lost runs again, as a lost lease does.
  - A command waiting for its turn, its container or memory waits in this process. After a
    restart it is asked for again under the same attempt: only a command that started counts.
    A running command is found again from the store.

## The platform's steps

### Submodules

qits-release reads the `.gitmodules` at the worktree's commit when it plans the move. For each path
there that the commit pins with a gitlink, the plan gets a step `submodule <path>` right after
`checkout`. The submodule's name (its url's last segment without `.git`, else its path's) must be a
repository of the request's project that is not archived; the githost resolves it the same way. A
path declared without a gitlink gets no step, as git skips it. The submodules of a submodule follow,
at its pin, three levels deep and 20 steps in all. qits-release looks at no more than 40
`.gitmodules` entries in all levels and reads no `.gitmodules` over 64 KiB.

A submodule the fold's `.gitmodules` adds is checked out in the same release (owner ruling
2026-12-09). A name that is no repository of the project (or an archived one), too many submodules,
or a path, name or pin the step does not take, gives a step that fails and says why.

The path, the repository and the pin are part of the step's script, so its digest covers them. The
step's token is bound to the submodule's repository where the idp takes that claim; an idp that
does not gives the project's token, as every other step gets. With the token, git fetches the pin into a new
repository in the container's `/tmp`: from the node mirror first (no token), then from the githost
only for what is missing. It reads nothing of the volume. Every object is hashed and checked, and
the pin must be a commit with all its objects. Then, without the token, the submodule's repository
at `<worktree>/<path>/.git` is made anew, whatever repository code left there, takes the objects
and checks the pin out. Where it was at another pin, it keeps its installed packages (`node_modules`)
and nothing else it does not track, as the platform's checkout does (below). A link on the way to the
path stops the step.

The composer adds these around the declared steps. A **builtin** is a duty qits-release does
itself, with no container; it names the feature that brings it.

| Phase | Platform step | Kind |
|---|---|---|
| checkout | `checkout`: fetch the branch into `/workspace/git`, make or move the worktree; a move to another commit removes everything the worktree does not track but `node_modules` (qits-3960) | script |
| checkout | `move to the release commit`: the `checkout` of a release in its fold's worktree (qits-4251, "The publish phase") | script |
| checkout | `submodule <path>`: one per submodule (see below), right after `checkout` | script with a token, qits-3376 |
| checkout | `check lockfile origins` (after the archetype's checkout steps, so submodules are checked too) | builtin, qits-3376 |
| checkout | `check migration versions` (on a release also against main's), `check go module origins` (after the archetype's checkout steps) | scripts |
| checkout | the three origin checks do not run in a bump's worktree (`dependency-bump`, `estate-pins`): it installs nothing, and the fold checks the commit that ships | |
| dependencies | `fetch deployed pacts` (first; java-service, go-service; the fold only) | script with a token, qits-3377 |
| build | `check application consistency` (first) | builtin in the preparer, qits-3377, qits-4252 |
| build | `check pact parity` (second; drift is reported, never refused, qits-3721) | builtin in the preparer, qits-3377, qits-4252 |
| build | `keep app bundle` (an app whose image the platform makes, after `build and test`; see "The image of an app without a Dockerfile") | script, no token, qits-5522 |
| build | `check <kind>` after a step with `check-outputs` | builtin, qits-3378 |
| build | `check golden-master coverage` (java-service, go-service, android-library; a report, never a gate) | script that runs the tools image's `check-golden-master-coverage`, no token, qits-4716 |
| build | `submit reports` (last) | builtin in the request's container, no token, qits-3377, qits-5225 |
| publish | `app bundle` (an app whose image the platform makes, after the repository's publish steps; see "The image of an app without a Dockerfile") | script, no token, qits-5522 |
| publish | `sign apk` (android-app only, after the archetype's and the repository's publish steps; see "Signing the APK") | script with the signing key as secret files, in the preparer, qits-4187, qits-4249 |
| publish | the archetype's publish steps, then `stage artifacts` (in a container), then `publish artifacts` (last, in the preparer) | builtins, qits-3379, qits-4249 |

### The lockfile origin check

`check lockfile origins` (qits-731, `internal/origins`) holds every JavaScript lockfile to the
platform's registry, `https://registry.qits.<domain>/`,
because a package manager fetches from what the lockfile names, not from the configured registry.

- **It parses, it does not grep.** JSON and YAML are read with real parsers, so an escape
  (`https:\/\/…`), quoting, a block scalar or a flow mapping hides nothing.
- `package-lock.json` and `npm-shrinkwrap.json` (lockfileVersion 1 to 3): the `resolved`, `version`
  and `from` of every entry in `packages` and in the nested `dependencies`.
- `pnpm-lock.yaml`, every document: every `resolution` (`integrity`, `tarball`, `directory`, or a
  git `repo`, which is never a registry) and every `version`. A package with integrity only comes
  from the configured registry, which the archetypes set.
- **The sources' registry.** Where the step is told `QITS_GO_MODULE_PREFIX` (`qits.<the sources'
  domain>`, a platform of another domain than the sources'), the npm lockfiles may also name
  `https://registry.qits.<the sources' domain>/`, alone or mixed with the platform's own (qits-4826).
  Nothing is fetched from it: the archetypes' and automations' `npm ci` sets
  `replace-registry-host=always`, and reads from the platform's registry root, or from the node
  mirror. A `pnpm-lock.yaml` may not name it, as pnpm replaces no host. A repository's own step that
  runs `npm ci` has to do the same.
- **An address** is a value with `://`, or a git form (`git+…`, `github:…`, `user@host.name:path`).
  A plain version, an `npm:` alias, a `link:` or a `file:` path is local.
- **No local override** (qits-5150). In an npm lockfile, a path out of the checkout fails the step
  (`npm ci` would succeed with a link to nothing), and so does an `@qits/…-golden-masters` that is a
  directory or tarball of the checkout. A `pnpm-lock.yaml`'s paths are not checked for this.
  `check go module origins` does the same for Go: no `replace` or `use` leaves the checkout, and no
  module of the checkout is a provider's golden masters. `GOWORK` and `GOFLAGS=-modfile` are refused
  in a step's environment.
- **It fails closed.** These fail the step: `yarn.lock`, `bun.lock` and `bun.lockb` (it cannot read
  them); a lockfile or directory it cannot read; a lockfile that does not parse, is cut off, is
  over 64 MB, or has a shape it does not know (an unknown `lockfileVersion` or resolution key, a
  non-string `resolved`); YAML anchors, aliases, merge keys, tags or a key twice; a link it cannot
  follow inside the worktree; links more than four directories deep.
- `node_modules`, `target` and `.git` are not searched. A linked lockfile or directory is read
  through the link.
- **No module or package of another project** (qits-5177). In a request of the project `qits`
  the same walk also refuses every `go.mod`, `go.work`, `go.sum`, `package.json`,
  `package-lock.json`, `npm-shrinkwrap.json` or `pnpm-lock.yaml` that names a go module or npm
  package which a repository of another project releases (a provider of another project is pacted
  from a committed copy of its golden masters: qits-integrations-golib README, contracts). A name
  says nothing of its project, so qits-release reads them (qits-maintenance's artifacts, the
  githost's repository rows of every other project, former names included; cached 5 minutes) and
  tells the step `QITS_FOREIGN_PACKAGES`. An artifact of a repository no row of another project
  knows is not foreign. A Go module matches under `qits.<domain>/` or `QITS_GO_MODULE_PREFIX/`, an
  npm package by its name. When a read fails the step is told `QITS_FOREIGN_PACKAGES_UNKNOWN`
  instead, says `modules of other projects not checked: <reason>` and checks the origins alone:
  it never waits for qits-maintenance, which could not release its own fix through it otherwise.
  A request of another project is told neither, so it may name qits modules. A `go.mod` or
  `package.json` that does not parse names nothing a tool would fetch and is passed.

qits-release cannot read the worktree's files itself: they are on the volume. So the check runs
as a 0-MB platform step in the volume, with no token: this service's own binary,
`qits-release-service check-lockfile-origins`, in the image `QITS_RELEASE_TOOLS_IMAGE` (under
`qits/build-images/`). It reads `QITS_WORKTREE`, `QITS_DOMAIN`, `QITS_GO_MODULE_PREFIX` and the two `QITS_FOREIGN_PACKAGES` variables, opens the worktree through an
`os.Root` so that no link reaches out of it, and exits 1 with the problems as its log. It runs
before any build step (qits-3377). Without the image the fold fails at the check: it is never
skipped.

### The consistency check

`check application consistency` (qits-1400, `internal/consistency`) is qits-ci's
`CiReleaseConsistency`, with the same rules and sentences. The application is `deployments.yml`'s
`application:`, or the repository's name. Every `{ type: docker }` artifact of `release.yml` must be
`qits/<application>`, and `contracts: application:` must be the application, the repository's
name, or `qits-<host>` when `deployments.yml` names a `host:`. A fold with no `deployments.yml`
passes, and so does one whose `deployments.yml` is not a readable mapping (qits-deployments refuses
that). A refusal is one line, `qits-release: this fold is refused: <sentences joined by "; ">`,
and exit 1. A `release.yml` that is missing or does not parse, or a file it cannot read, fails it
too: it fails closed.

It also refuses a fold whose public declarations leave an access out (qits-5197), with or without a
`deployments.yml`: every claim of `.config/qits/public.yml` and of each `public.<variant>.yml`, and
every https endpoint of `.config/qits/endpoints.yml` and of each `endpoints.<variant>.yml`, must say
`access: key` or `access: open`, an open one with its reason in a comment beside it. An access that is
neither is refused too. Port endpoints have no access and are not checked; a file or an entry of a
shape it does not know passes, since qits-deployments refuses it. Each sentence names the file, the
prefix or path, and what to write, e.g. `` .config/qits/public.yml's claim `/foo` does not say its
access: write `access: key`, or `access: open` with the reason in a comment beside it ``, joined with
the others by "; ". The deployer is unchanged and still reads a missing line as open, so tags released
before the rule deploy, redeploy and roll back as they did: the rule only keeps a new release from
making a path public by forgetting the line.

It runs like the lockfile check: `qits-release-service check-application-consistency` in
`QITS_RELEASE_TOOLS_IMAGE`, a 0-MB platform step with no token, reading `QITS_WORKTREE` and
`QITS_CI_REPO_NAME`. The worktree is opened through an `os.Root`, so a link out of it is refused.
It runs in the preparer (qits-4252), where no process of the repository runs, and asks the release
memory of any 0-MB step there: 1000 MB until it has learned what it uses, then 320 MB or more. That
grows the preparer's limit; no limit holds the one command. The binary that runs is the one of the
preparer's tools image.

Before that step asks for its lease, this service sends the fold's `deployments.yml` to
qits-deployments' host check (`POST /deployments/api/host-claims/check`, qits-4001), with the
project of the repository. It answers what the deploy itself would refuse: a host another application
of the project holds in the entry tier, an environment name or another application's platform name,
or a file that does not parse. Any
problem fails the step before it runs, with `.config/qits/deployments.yml would be refused at
deploy: <problems joined by "; ">`. So a host collision stops the release request in QA, not its
deploy after the release. When qits-deployments does not answer, the step waits; it never passes
unchecked. A fold with no `deployments.yml` is not asked about. The project only lets a host pass
that another project holds too (qits-4995): when the check refuses, it is asked again without the
project, and the step fails only when that refuses as well.

#### The files of a release

Then this service checks that a release of the fold would find every file it stages (qits-5801,
`internal/checkout/staging.go`). Without it a missing SBOM showed only at `stage artifacts`, after
the version was cut and approved. It runs nothing and takes no lease: it reads `release.yml`,
`release-steps.yml` and the file tree at the githost, once per fold. Each of these fails the step:

- an artifact this service does not publish, or one `release.yml` declares wrongly;
- a file or an SBOM that is not in the tree and that no publish step says it makes (`makes:`,
  `writes:`). A publish step with `buildkit: true` that is not the platform's does not count: a
  release leaves it out, since the platform builds the images itself;
- a Go module whose `go.mod` names another module than the one it is published as.

The message names the artifact, the file, the reason, and what to write in
`.config/qits/release-steps.yml`. Not checked are images, whose SBOM the platform makes, and all that
comes from `contracts:`. Files in a submodule count as there: the tree does not list them. When the
githost does not answer, the step waits and says so. A step is taken at its word: one that runs and
does not write what it says is still found only at the release.

### The pact parity check

`check pact parity` (qits-2465, `internal/parity`) is qits-ci's `CiPactParity` and
`CiPactParityInputs`, with the same rules. Two consumers that name each other in
`contracts.mirror` record the same operations against every provider, or exclude them. For the
gated repository A with `mirror.repository: B`: B's operations must be made by A always; A's must be
made by B only when B's `release.yml` at its newest release names A, else the check says it skipped
that direction. What B demands is read at its newest release; what it offers is that release and
the folds of its open release requests. Frameworks: `pact-go`, `pact-js`, `pact-jvm`, all pact v4,
the operation in `interactions[].comments.references.qits-call.operationId`.

The check is split by what reads what:

- **The gated side** is the fold: the step reads `release.yml` and the declared
  `pacts/<repository>_<provider>.json` in the worktree, through an `os.Root`, each pact at most
  8 MB. It runs like the consistency check, in the preparer right after it (qits-4252):
  `qits-release-service check-pact-parity`, a 0-MB platform step with no token, reading
  `QITS_WORKTREE`, `QITS_CI_REPO_NAME` and `QITS_CI_SHA`.
- **The counterpart** is another repository, which the step cannot read: qits-release reads it
  through the githost before the step starts. B is found by name in the request's project; its
  newest release is its highest version tag (numbers separated by dots); its `release.yml` and pacts
  are read at `refs/tags/<version>`, and the open folds are qits-release's own open requests of B.
  What it read goes to the step as JSON in `QITS_PACT_COUNTERPART` (at most 96 KiB; a bigger one
  fails the step with reason `PLAN`). The pacts themselves never reach the step, only the
  operations they name. A read the githost cannot answer keeps the step waiting.

The step reads pacts of at most 8 MB each and 32 MB together (qits-4252; the largest today: 0.9 MB,
and 3.4 MB together). A pact past a limit fails the step, as one that cannot be read whole does: the
refusal and the report's `failures` name the file, its size and the limit. The other pacts are still
checked.

**Drift is reported, never refused** (qits-3721). Since the parity report went live, an operation
one side makes and the other neither makes nor excludes no longer fails the step. The step tells it
on its standard output, as the heading line `qits-release: pact parity between A and B does not
hold (contracts.mirror; reported, not refused):` and one line per operation, exits 0, and prints
its report whatever happens (one `qits-release-parity-entry:` line per entry, then the
`qits-release-parity:` line). qits-release stores that report with the request and serves it as
the request's parity report and as the project's parity view (README.md, qits-3721). A
counterpart that cannot be compared (no release, no `release.yml` there, a pact of B that cannot be
read whole) is drift too: it is told, the step passes, and no report is stored when B cannot be
read at all.

**A command of the qits CLI needs no pact** (qits-4477). The step cannot know that: it compares pacts
alone, in its log too. qits-release takes the operations with `x-qits-action`, `x-qits-no-action` or a
hand-written command out of the report, or marks them ignored, when it stores it (README.md).

**The report is stricter than the old gate.** The gate counted an operation of A as offered when B's
newest release *or an open release request of B* made it, so two mirrors could gain an operation
together. The report looks only at B's newest release: until B releases the operation, the entry
reads `unmatched` in A's report. So turning the gate off opened no gap: everything the gate would
have refused is still in the report, and more.

What still refuses the fold, with the heading line `qits-release: this fold is refused: pact parity
between A and B fails (contracts.mirror):`, one line per problem and exit 1, is the fold's own
defects, which make the comparison impossible: a `contracts.mirror.framework` this qits-release does
not read, and a declared pact of the fold that is missing, is not JSON, names no provider or has an
interaction without an operationId. A `release.yml` that cannot be read fails the step the same way.

### The report step

`submit reports` is qits-ci's `qits ci report submit`, without a token.

- **Collecting** runs in a step: `qits-release-service collect-reports`, 0 MB, no token,
  `internal/reports`. It reads the worktree through an `os.Root`, follows no link, enters no
  `node_modules` or `.git` and goes at most 8 directories deep. It
  reads the CLI's paths: JUnit XML (`target/surefire-reports/TEST-*.xml`, failsafe,
  `.qits-reports/vitest-*.xml`, `.qits-reports/go-*.xml`), the events beside a Go module's JUnit file
  (`.qits-reports/go-<tag>.json`, below), coverage (`.qits-reports/go-cover*.out`,
  which counts a line as covered when any package's test runs it, qits-5474;
  istanbul `coverage-final.json`), contracts (`pacts/*.json`, `.qits-reports/pact-verification/*.json`,
  `golden-masters/index.json`; only with test results, as in the CLI) and
  `.qits-reports/uncovered-operations.tsv`. As in the CLI, a kind with no inputs is "not reported",
  and a file that does not parse is skipped with a warning; reports never change the verdict.
  JaCoCo's `jacoco.exec` needs the class files and is named "not measured"; entity changes and
  screenshots need the baseline's tree and are not compared yet. The step writes no file. It prints
  the summary, one line per kind (`coverage: collected (10031 lines, 80.9% covered)`) and last a
  `qits-release-reports: {json}` line.
- **What it reads is bounded** (qits-4252, `internal/reports/reports.go`), as the build wrote it: 64 MB
  a file, 256 MB and 10000 report files in all, 2000000 coverage lines of 100000 source files. The
  real report nearest to its limit is qits-landing-app's istanbul file, 12.9 MB, measured 2026-12-25
  (44227 lines of 867 source files); the others are about a tenth of their limit or less. XML and
  coverage are read as streams, and the largest input allowed takes less than 512 MB. What is past
  a limit is left out with a warning in the step's log, counted in the summary, and never fails the fold.
- **It runs in the request's container**, not in the preparer (qits-4252, qits-4365): it
  parses the large files the build wrote, it is the last step before the verdict, so a wait for the
  preparer would delay every green fold.
- **The full report** (qits-5225) goes from the step to this service, gzipped, at the address in
  `QITS_STEP_REPORT_URL` (`https://release.qits.<domain>/release/api/step-report`). Only this step has
  that address. It proves itself with its nonce; the README's "The full report" has the door and the
  store.
  - **What it holds.** For a test: suite (the class, else the suite's name), name, file, status,
    duration, message, stack trace and output. gotestsum writes a failed test's output as its failure,
    so for `.qits-reports/go-*.xml` that text is the output. Coverage by file, with the uncovered
    lines as ranges and paths from the repository's root. The names in each pact and verification.
  - **Passed and skipped Go tests** (`internal/reports/events.go`). gotestsum's JUnit file has no output
    of theirs, so the Go archetypes also write the events of `go test -json`
    (`gotestsum --jsonfile "$reports/go-$tag.json"`). The JUnit file stays the source of the tests, their
    status and duration; the events add the output, by package, name, status and order of the runs,
    without go test's own lines (`=== RUN`, `--- PASS`). Events that are missing, broken, cut or past a
    limit add nothing, and the last three are a warning. While tests run in parallel, `go test` credits
    what they write to stdout or through `slog` to whichever test it named last, so such a line can stand
    under another test; `t.Log` is always right.
  - **A stopped build** leaves events and no JUnit file, or an older one of an earlier attempt. The tests
    then come from the events alone: those that ended as they ended, the others with the status `error`
    and "it did not end".
  - **What it leaves out.** Output of a suite as a whole, JUnit properties, a failure's type,
    surefire's reruns, and the result of each interaction in a verification.
  - **What is cut.** A test's output past 64 KiB, its message and its stack trace past 16 KiB each
    keep their beginning and end. When all is past 16 MiB, the output of passed tests goes first,
    then of the others, then stack traces, then messages. `… [qits-release: 1234 bytes cut here] …`
    stands where text is missing. Every test stays. Nothing is uploaded past 50000 tests or 2 MiB
    beside the tests.
  - **What it costs.** A generated report of 7000 tests with 1.5 KB of output each is 11.1 MB of JSON and
    1.8 MB sent, collected in half a second. The events of this repository's 4364 tests are 6.1 MB (measured
    2026-12-25) and add 0.5 MB of output. The largest input allowed still takes less than 512 MB.
  - **It never decides the verdict.** With no address, a refusal or a failure the step prints why
    (`qits-release-report-upload: …`) and exits 0. It tries twice at most, 30 seconds each.
- **The step's detail** is the summary and whether this step run stored its report, which the service
  looks up itself: `report stored: 4977 tests`, or `no report stored:` and why. A tools image older
  than the upload sends none, and the detail says that. A step that printed no summary fails with
  reason `STEP`.

The step comes after the build's steps, and also runs when one of them failed or passed its time
limit (`always`, qits-5225):

- The verdict does not wait for it. The request is red at once, with the failed step's detail.
  Whatever the report step does then, the verdict and that detail stay.
- It does not run when there is nothing to report on: after a failed checkout or dependency step,
  a lost lease, a step that never started, a plan failure or a person's cancel. A build step that
  runs again (a flaky test, memory) has not failed yet; the report runs once, after its last attempt.
- The request keeps its volume and its place on the node until the report step ended. The step is
  skipped when it did not start within the start limit (`QITS_RELEASE_STEP_START_TIMEOUT`, 900
  seconds) after the failure.
- A new fold, a rerun or the request's end supersedes it.

## The automation phase

A repository declares nothing here: the automation phase is the platform's (qits-3378). When a kind
is owed a run, its worktree (`/workspace/auto/<kind>-<hash>`) runs the checkout and dependency
steps of the fold, then two steps. The hash is of the kind's name alone, so the worktree lives through
every fold of the request; its checkout at a new fold removes what the last fold built, so a run sees
only its fold's tree and installed packages (qits-3960):

- `run <kind>`: the kind's script (qits-maintenance's, verbatim), in the kind's image, with the
  kind's memory. It is the repository's code: no token, no credential, like a build step.
- `publish <kind>`: `qits-release-service automation-publish` in the tools image, 0 MB. Its token
  is commissioned with `git_refs: ["refs/heads/rel/<request>/auto/<kind>"]` and nothing else. It
  fetches the fold into the request's object store (`refs/qits/auto/<kind>/fold`; qits-3545; its
  worktree's checkout filled the store, and a fetch cut off runs again as the release commit's does), then
  runs the stage (`automation-stage`) with an empty environment, so the token never reaches it.
  The stage reads the worktree only as files, through `os.Root`, never its git; it writes the
  commit's objects into the store and keeps its copies and index in `/tmp`. It hashes them, compares
  them with the fold, and refuses each of these, naming the path:
  - a changed or new path outside the kind's allowlist;
  - a link;
  - a non-file;
  - a file over the cap.

  It copies the files it takes and writes the commit with Java's author and subject.
  The publish step checks that commit and pushes it from the store with `--force` to the kind's
  branch only, then sets the store's own `refs/heads/rel/<request>/auto/<kind>` to it.

| Kind | Memory (MB) | May commit |
|---|---|---|
| estate pins | none (no run step: the service reads the gitlinks) | the gitlinks it computed |
| memory limit | none (no run step: the service reads qits-maintenance's decision) | the one `memory:` line of each `.config/qits/deployments[.<variant>].yml` it planned |
| dependency bump | 2000 | the manifests it moves, the lockfiles beside them (`package-lock.json`, `pnpm-lock.yaml`, `go.sum`), every pom for a pact adopt, and the gitlinks the service resolved |
| screenshot baselines | 6000 | `**/__screenshots__/**`, `**/testing/browser/{renderer.txt,routes.json,freezes/**}` (or `.baselines/**` when opted in) |
| CLI tapes | 6000 (its `build cli-tapes`, a native-image build: 10000) | `tapes/golden/**`, `.baselines/tapes/recordings/**` (norm, GIFs in `ci-baselines`; legacy `tapes/recordings/**` without `.baselines/`) |
| entity diagram (Go repositories; others keep theirs by hand, qits-4716) | 3000 | `docs/database/**` |
| entity exposure | 3000 | the entity map (`contracts.entities`, default `docs/entities.json`) |
| golden recordings (Maven) | 6000 | `pacts/*.json` |
| golden recordings (npm); its run step has a lower CPU priority (`nice` 10, qits-5541) | 5000 | `pacts/*.json` |

CLI tapes' `run cli-tapes` builds the CLI through BuildKit, so it is a `buildkit` step: it is OWED,
never run, until a tapes kit exists (qits-3750, interim). Its kind stays `FAILED` with reason
`BUILDKIT`, and the automations gate reads "Owed to the platform: CLI tapes" and stays pending, not
failed, until a person, an admin agent or the delivery desk waives the fold's automations.

## Builtins and the verdict

Every builtin of the build phase runs in a container (this service's binary in the tools image,
0 MB, no token), including `check <kind>` (`check-outputs`, qits-3378): the build step that
declares `check-outputs:` runs the kind's script after its own, and the check compares the files
under the kind's paths with what the fold holds, read from the githost. The publish phase runs
only in a release's worktree, after the tag, so it is not part of the verdict. The build verdict fails closed: it is `GREEN` only when every step of the plan has a run of this fold
that passed. So an OWED step keeps the verdict `BLOCKED`, and the request does not reach `READY`.

## The test steps of daemon and oci

Two archetypes that build an image or a native binary also carry test steps (qits-3756), so a
repository of that kind needs no `release-steps.yml` for them:

- **daemon**: `dependencies/maven dependencies` (java-service's go-offline) and `build/build and
  test`, the reactor's `./mvnw -B -ntp -s .qits-maven-settings.xml verify` from the root, before
  `build daemon` (6000 MB, 2400 s), so a red suite costs no native compile.
  `publish/publish jars` packages the declared maven artifacts.
  A Go daemon (qits-4659) has a root `go.mod`: `dependencies/go modules` fetches its modules, and
  `build and test` runs the tests of every module with all of `go vet` (`-vet=all`), with go-service's report and
  coverage files. `TestOwnPacts` runs with them, so a stale pact fails the step. The root decides:
  with a `pom.xml` and a `go.mod` both suites run, one after the other in the same 2400 s; with
  neither, `build and test` fails. `docker/Dockerfile` still has a `binary` stage with the one
  binary and an `sbom` stage with `/sbom.json`.
- **oci**: `maven dependencies` and `build and test` (the same `verify`, before `build image`),
  each of which runs only when release.yml declares a `type: maven` artifact and a `pom.xml` sits
  at the root; for any other oci repository each prints why and passes. The archetype packages no
  jar: the platform's publish step `publish oci jars`, which the plan adds whenever an oci
  release.yml declares a `type: maven` artifact, packages it and writes its SBOM. The DSL has no way
  for two archetypes to share a step, so oci's `maven dependencies` is daemon's, duplicated.

A repository that still declares its own `build and test` or `publish jars` replaces the
archetype's step of that name (an oci repository's own `publish jars` is added beside the platform's
`publish oci jars`, so it packages the jar a second time until it is deleted), so those files keep
working and can be deleted when convenient.

## Which archetype can reach GREEN

With the service as deployed (no BuildKit builder), a fold that passes every
step that runs reaches this verdict. `internal/checkout/archetypes_test.go` proves each row end to
end with fake step results, and that any one of those steps failing is `RED` naming it.

| Archetype | Verdict | What holds it |
|---|---|---|
| maven-library, go-library, npm-library, spa-frontend, android-library, android-app | `GREEN` | nothing |
| app | `GREEN` | nothing (`check screenshot-baselines` runs) |
| go-service, java-service, oci | `BLOCKED` (`BUILDKIT`) | `build image` (qits-3379) |
| daemon | `BLOCKED` (`BUILDKIT`) | `build daemon` (qits-3379) |
| cli | `BLOCKED` (`BUILDKIT`) | `check tapes` (qits-3379) |

No step of the build phase needs a token now. The checks that read the worktree (`check lockfile
origins`, `check application consistency`, `check pact parity`, `check golden-master coverage`, `check <kind>`,
`submit reports`) need the tools image (`QITS_RELEASE_TOOLS_IMAGE`); every other step reads only
what the dependencies phase fetched.

`check golden-master coverage` (`internal/coverage`, qits-4716) writes the operations of
`docs/openapi.yml` that no golden master records to `.qits-reports/uncovered-operations.tsv`. It exits
0 (all covered), 3 (some are not), 1 (an input is missing or unreadable, and no report is written) or
2 (a wrong environment), and the step passes whatever it is. It reads at most 4 MB of the document and
16 MB of the index, and follows no link out of the worktree. Until the tools image carries a
qits-release with the command, the step prints exit 1 and the fold has no coverage report.

## The release commit

The release commit is made in the
request's object store and pushed from there, as a step (qits-3545): CUTTING, then the release commit step, then
the tag, then the publish phase. The service asks for it on each pass while the release is
`CUTTING` (`internal/checkout`, `CommitRelease`): a worktree of kind `RELEASE_COMMIT`, named by the
version, at the fold (`/workspace/rel/<version>-commit`), whose one step is `release commit`:
`qits-release-service release-commit` in the tools image, in the checkout phase, so it runs in the
preparer and is the one step that writes the store at that time. Its token is commissioned with
`git_refs: ["refs/heads/rel/<request>/fold"]` and nothing else. The step:

1. fetches the fold branch into the store. An empty store (the request moved to another target, so its
   volume is new) never gets the repository's whole history (qits-5087): it borrows the node mirror's
   objects as the checkout does, or, where the mirror does not hold the repository, gets the branch's
   head and its parents alone (`--depth=2`) and is shallow. A store with history is fetched into as it
   is. A fetch that was cut off (a 5xx, a reset connection, a pack that ends early) runs again after 3,
   6 and 12 s, within the step's 10 minutes; a refusal does not;
2. takes the branch as it is when it already stands at this release's own commit (one parent, the
   fold, this release's message): an earlier run pushed it and its answer was lost;
3. else makes the plan's edits again from the fold's tree in the store (`release.Bump`), refuses
   unless each file's size and SHA-256 are the plan's, writes the commit with the release author and
   the plan's message, and pushes it with a lease on where the branch stood
   (`--force-with-lease`), so a repeat never stacks a second commit.

The step's log, retries and token are the step machinery's. Once it passed, the service reads the
branch at the githost and takes the commit only when it is this release's own (parent, message,
paths and content, as it checks an earlier driver's commit), then cuts the tag. A failed step fails
the attempt, and the next attempt runs the step anew. The per-step runner keeps the githost's
commits API.

## The publish phase

A tagged release publishes from its fold's worktree, `/workspace/fold` (qits-4251). The fold's row is
`LENT` meanwhile, and `/workspace/rel/<version>` is a link to the directory. In place of the plan's
checkout the release runs `move to the release commit`: it puts the directory at the release commit
(the commit the tag names; the service checks the tag first) and removes what the fold's build left,
in the submodules too, but the installed packages: a `node_modules` in a directory git tracks,
without its `.cache` and `.vite`. The build could write the worktree, so git never takes its
repository from a `.git` there: the checkout writes a changed one anew, and takes only object files
from a submodule's. No other step of the release starts, and no image of it is built, before that
step succeeded in the same move of the worktree; where it is missing the release is planned again.

So nothing is prepared again after an approval. These steps are kept from the fold, `SKIPPED` with
"Kept: prepared at fold …": the submodules, the keyed dependency steps and the origin
checks. All of this must hold, else they run:

- the fold passed the step, doing what it does now, since the volume was held;
- the release commit changes only files its plan edits;
- none of them is a submodule pin, a `go.mod` or a lockfile, but for the version in the root
  `package-lock.json`.

`check migration versions` always runs: only on a release does it compare the versions with main's.
A dependency step without a `key:` runs too. Where a kept submodule is not as its checkout left it,
the move removes it and exits 77, and the release is planned with nothing kept.

Before the tag, a new fold or a QA rerun takes the directory back: the release's worktree is `LEFT`,
its steps are superseded, and the fold's worktree moves on. After the tag it is the release's. A fold
whose worktree cannot be lent leaves the release a worktree of its own at `/workspace/rel/<version>`,
prepared by the plan's checkout and dependency phases (not the deployed pacts). To roll back to a version without lent worktrees, first run the statements in
`migrations/V0052__lent_worktree.sql` (README, "Building and tests").

The release then runs:

1. **The archetype's publish steps**, with no token: they build the packages into the worktree
   (go-library writes the SBOMs, and so does go-service in `SBOMs of the Go modules` when
   `release.yml` declares a `type: go` artifact; maven-library runs `package` and the CycloneDX plugin,
   android-library runs `gomobile bind` into its maven artifact's `target/`,
   npm-library runs `npm pack` into its dist directory; java-service and daemon run `publish
   jars`, which packages each `type: maven` module release.yml declares with the CycloneDX plugin
   and does nothing when none is declared). For an oci repository that declares a `type: maven`
   artifact the platform adds its own step, `publish oci jars` (`-DskipTests package` and
   `makeBom` from the root), after the archetype's steps. An android-app's release worktree then
   runs `sign apk` (qits-4187, "Signing the APK" below), the last step before staging.
2. **`stage artifacts`** (internal/publish, no token): for each artifact the manifest names, it
   reads the files from the worktree as an `os.Root` (no link leaves it, a link is refused) and
   writes them into `/workspace/state/release/<version>`: `aN.jar`/`aN.pom` (Maven:
   `<path>/target/<artifactId>-<version>.jar`, `<path>/pom.xml`; an android-library's `aN.aar`:
   `<path>/target/<artifactId>-<version>.aar` and the pom the service made), `aN.tgz` (npm:
   `<path>/<name without @, / as ->-<version>.tgz`), `aN.zip`/`aN.mod`/`aN.info` (Go: the module
   zip it builds from the files the manifest lists), `aN.apk` (apk: the file `path` names), and
   `aN.sbom.json`. It writes nothing for a `contracts.routes` site whose pages are baseline
   references ("A site from stored files" below).
3. **`publish artifacts`** (internal/publish, a `qits:ci-run` token with the request's repository
   claim and a lifetime, in the target's preparer, qits-4249; it opens the volume from the request's
   directory, so neither a staged file nor the worktree can lead out of it by a link): in this order, so the token is never beside anything read from the volume:
   - it runs the check as a child of its own with a cleared environment (no token). The check
     alone reads the volume, as files: each one a regular file (`Lstat`, then opened with
     `O_NOFOLLOW` and compared), under its cap (SBOM 64 MiB, archive and `.aar` 512 MiB, pom 4 MiB, `.mod`
     1 MiB, `.info` 4 KiB), and nothing the manifest does not name. It parses each with real
     parsers: the pom (no DTD) and the jar's `pom.properties` name the declared coordinates at the
     stamped version; the tarball holds only `package/` files and its `package.json` names the
     package at the version, not private; the Go zip holds only `<module>@<go version>/` files,
     exactly the manifest's, its `go.mod` declares the module and equals the `.mod`, and the
     `.info` names the Go version; an APK is a zip that holds `AndroidManifest.xml`. It computes the qits CLI's content hash and copies what passed
     into a 0700 directory in the container's `/tmp`.
   - with the token, it reads only those copies, holds each to the SHA-256 the check answered, and
     sends the bytes as `qits artifacts publish` does. Before each upload it runs the CLI's
     `Decision`: a version the store holds with the same content hash is adopted, with another
     hash it stops the release (never overwritten); an `if-changed` package whose content the
     newest version already holds is not published, as long as that version is this repository's own
     and its release tag still stands on the githost (qits-4831). Tags nothing keeps are collected,
     and a version without one has no source: the package is published again under this version. The
     service lists the tags for the step (the manifest's `tags`), and the step waits while the
     githost does not. A store that does not answer exits 3.
   - it prints one summary line, which the service keeps with the step run.

**A site from stored files** (qits-5507, `internal/publish/refs.go`). A frontend keeps its frozen
pages out of git: git holds `.baselines/<path>.ref`, one line `sha256:<hex> <bytes>`, and
qits-artifacts holds the files in `ci-baselines`. The `@routes/<application>` site of such an app is
published by naming those files, so none is downloaded, packed or sent:

- The check, with no token, reads the references below `contracts.routes`' `from:` at the release
  commit, from the request's git store and not from the worktree. It writes the list to
  `aN.refs.json` in the container's `/tmp` and computes the content hash, the same one the packed
  files have (`DocsHash`). The stage step reads the references too, so a wrong one fails there.
- A site whose newest version has that hash is unchanged and nothing is sent. Otherwise the step sends
  the list: `PUT /artifacts/docs/docs/<site>/-/<version>` as `application/json`,
  `{"files":[{"path","sha256","size"}]}`.
- The store answers 422 when `ci-baselines` lacks a file. The step fails and names the first ones;
  `qits release-request regenerate --kind screenshot-baselines` uploads them.
- A malformed reference is refused, and so is a commit that holds both references and files of the
  site. A site whose files are all in git is packed and sent as before.

An exit code of 0 does not say what was published. When the publish step exited 0 and its log cannot
be read (its runner is away, or restarted and withholds the log), the service reads the log again for
10 minutes and then asks qits-artifacts for every artifact of the release (`internal/holdings`,
qits-5285): each package, daemon, APK and docs site of the manifest at the release's version, the
SBOMs of the packages, the contract docs, and each image.

- All there: the step succeeds, with what is there as its summary, so the release announces it.
- One missing: the step fails, and its detail and the request's `publishDetail` name every one.
- An `if-changed` artifact that is not there may be unchanged. The step publishes in order and stops
  at the first error, so when something it publishes later is there, it is unchanged. Else the step
  runs again: it adopts what is there.
- qits-artifacts does not answer: nothing is decided, the step keeps its lease, and every pass asks
  again. 30 minutes after the step's exit it fails; it never passes without an answer.

A publish phase that passed runs again only for missing artifacts: `rerun --phase PUBLISH`, or a
`rerun-step` of one of its steps, while the release waits for its deployment or that failed
(`IMAGE_MISSING`). The service asks the registry as above. Nothing missing, or a later version of the
repository released since, is a 409; no answer is a 503. Else the release goes back to `PUBLISHING` at
its tag and version, and every step runs again from the tag, on the request's volume or a new one: an
image that is there is not built again, a package that is there is `present`. After it passed,
qits-deployments is asked to deploy the version (`POST /deployments/api/events/software-released`),
again on each pass until it took that: a second `SoftwareRelease` of a version starts nothing there.
Every ask of one rerun carries the same `idempotencyKey`, `<release request>/<phase>/<rerun id>`, so
qits-deployments starts one deployment for them also when an answer is lost (qits-5297).

`rerun --phase DEPLOY` of a release whose deployment failed uses the same path without the publish
phase (qits-5295): the release waits in `DEPLOYING` for a new verdict, and the next pass asks. Somebody
else may have deployed the version, so the pass first reads its deployments: one that is queued, under
way or held for a manual start is waited for, a live one is the verdict, and only else it asks.
A failure that ended before the rerun does not count for it, nor does a version that qits-deployments
refused before it: that is asked for again, once per rerun (qits-5550). A later version of the
repository is a 409, and so is an image the failed deployment missed (`IMAGE_MISSING`) that is still
not in the registry: rerun `PUBLISH` then.

An image's own SBOM is not asked for: the step submits it where it can, and its failure fails nothing.

Step output is not proof. The service reads a decision from a step's log only for a platform step
(owner `platform`, checked with the name), and only from a line that starts with the nonce the
service gave that run in `QITS_STEP_NONCE` (stored with the run, `release_step_run.nonce`): the
publish, automation and report summaries, and the count of the deployed pacts. No other step is
given the nonce. An archetype or a repository step may not take the name of a platform step
(`dsl.Compose` refuses it).

What binds the published bytes to the tag:

- **Go modules and the pom are the tag's.** The manifest carries the SHA-256 of every file of a Go
  module and of a Maven module's `pom.xml`, read by the service from the githost at the release
  commit. The check refuses a module zip entry, a `.mod` or a pom whose digest is not the tag's, so
  a Go module's content is the tag's source exactly, whoever zipped it. (The coordinator asked for
  the platform to build the Go zip itself from the githost; holding every entry to the tag's digest
  gives the same bytes with less new code. `.info` holds only the version and a time.)
- **Built files are the stage step's.** The stage step prints, bound to its nonce, the SHA-256 of
  every file it wrote; the service records it with the step run as the step ends and hands it to
  the publish step (`QITS_PUBLISH_STAGED`). The check refuses a file whose digest differs, a
  missing one and an extra one.
- **Nothing else runs in between.** From the stage step's start to the publish step's end no step
  of another worktree of the request starts, and the stage step waits until none holds a lease
  (`volumeWindow`), so nothing on the volume can change the staged files between the record and
  the read.
- **A retry keeps what its release already stored.** The store never overwrites a version. A
  native daemon binary is not byte-for-byte reproducible, so a PUBLISH rerun that rebuilds it meets
  the earlier attempt's bytes under the same version. The publish step adopts them, and never
  uploads its own, only when this release's own record says it stored them: the service hands the
  step (`QITS_PUBLISH_EARLIER`) the earlier runs of the same release worktree's publish step, that
  is, a run that exited 0 (even one whose log went unread) and the `qits-release-stored:` lines a
  failed run printed, bound to its nonce, as each upload landed. Other bytes with no such record
  stop the release as before.
- **A request the store does not answer is tried again** (qits-5214), as is one it answers with a
  5xx: at most five times in all, 5, 10, 20 and 40 seconds apart, as an image push. No try begins
  with less than a minute of the step's time left, and the step stops waiting for the store 285
  seconds after its start, 15 before its limit. The log has each failed try and its pause. A store
  that stays away ends the step with exit 3 and how often it was tried; a PUBLISH rerun then goes
  on. A 4xx ends it at once. An upload that was stored and only lost its answer is recognised: a
  repeated npm upload the store refuses (403) by the content hash the store holds, a daemon's or an
  APK's (409) by the stored digest; the store takes the other files a second time. The SBOMs of
  the images and the backfills are sent once: they fail nothing.

What stays trusted is the build itself: a jar's classes, an npm package's built files and an SBOM
come from the repository's code run by the archetype's step at the release commit, which is the
nature of a build. The binding is: tag, then the build step on the standing volume, then the digest
recorded by the stage step, then the same bytes published. The npm tarball's `package.json` is a
build output (the dist directory), so it is held to the stamp and the declared name, not to a blob
of the tag.

The manifest (`QITS_PUBLISH_MANIFEST`) is decided by the service in Go from the release commit's
`release.yml` and tree as the githost serves them, never from the volume; a `release.yml` changed on
the volume is not read. An image, `contracts:` (golden masters, pacts), `docs`/`daemon` types and
`link:`/`include:` entries are not published yet: the phase is `BLOCKED` before anything runs, with
the reason on the request (`release.publishState`, `release.publishDetail`). The step calls
qits-artifacts' APIs itself rather than run the qits CLI: the CLI would read the worktree with the
token in its environment, and this binary comes from the tools image, not from the volume.

### APKs (`type: apk`)

qits-4177, epic qits-2397. A signed Android APK goes to qits-artifacts' apk store, from which
qits-public serves the newest version anonymously:

```yaml
artifacts:
  - type: apk
    name: qits-landing-kotlinapp          # the store's name: [a-z0-9][a-z0-9._-]{0,63}
    path: app/build/outputs/apk/release/app-release.apk   # the signed APK the sign step leaves
```

- `path` is required and names the `.apk` file in the release worktree (not a directory). The
  entry takes no `publish:` (every release publishes it, as a daemon), no `sbom:` (none is
  required), no `link:` or `include:`; any of them refuses the file.
- `stage artifacts` copies the file as `aN.apk` (cap 256 MiB, the store's default size limit);
  the check holds it to be a zip with an `AndroidManifest.xml`. Its content hash is its SHA-256.
- `publish artifacts` sends `HEAD /artifacts/apk/<name>/<version>` first. A version the store holds
  (200) is not uploaded again (`present`); with other bytes than this release's it stops the
  release, unless this release's own record says an earlier attempt stored them (as a daemon).
- Otherwise it `PUT`s the bytes to the same path with two headers the store requires:
  - `X-Artifacts-Apk-Version-Code`: the APK's `versionCode`. The step reads
    `QITS_APK_VERSION_CODE` when its environment sets it, and otherwise computes the same value
    the android-app archetype stamps: whole minutes from 2026-01-01T00:00Z to the UTC time the
    release version `YYYY.MMDD.HHMMSS` names (`internal/apkversion`, `FromCalver`;
    `2026.1218.162526` is 506425). The service puts that value in `QITS_APK_VERSION_CODE` for
    every step of a release worktree (qits-4186, `releaseEnv`), so the android-app archetype
    stamps the APK with the number this step sends, computed once, in Go.
  - `X-Artifacts-Apk-Certificate-Sha256`: the signing certificate's SHA-256, from the
    `Signer #1 certificate SHA-256 digest:` line of `apksigner verify --print-certs` on the
    checked copy. apksigner (the tools image's build-tools, on the step's `PATH`) runs with
    `PATH`, `JAVA_HOME` and `LANG` only, never the token. A missing apksigner, an APK that does
    not verify (unsigned) or one with more than one signer fails the step; nothing is uploaded.

### Android libraries (`android-library`)

qits-4185, epic qits-2397. A Go package bound for Android with gomobile, published as a Maven
`.aar` to the platform's Maven repository:

```yaml
archetype: android-library
android-library: { package: ./tunnel, javapkg: eu.wohlben.qits.tunnel, androidapi: 29 }
artifacts:
  - { type: maven, name: "eu.wohlben.qits:qits-network-access-tunnel", path: . }
```

- `android-library:` is read by `dsl.ReadRelease` and refused unless it holds exactly `package`
  (a Go package, `./dir` relative to the maven artifact's `path:` or an import path), `javapkg`
  (a lower-case dotted Java package) and `androidapi` (a whole number, 21 to 99), and unless
  `artifacts:` declares exactly one `type: maven` entry. Another archetype declaring it is refused
  too. The plan hands the values to every build and publish step of the archetype and the
  repository as exported variables (`QITS_ANDROID_PACKAGE`, `QITS_ANDROID_JAVAPKG`,
  `QITS_ANDROID_API`, `QITS_ANDROID_ARTIFACT`, `QITS_ANDROID_DIR`, `QITS_ANDROID_SBOM`); the
  patterns admit no quote, space or `..`.
- The build is go-library's (`go vet`, gotestsum, coverage), then `smoke bind`: `gomobile bind
  -target android` into the step's own directory, so QA proves the package binds. gomobile runs in
  the maven artifact's `path:`, with ci-slot's `ANDROID_HOME`, `ANDROID_NDK_HOME` and
  `JAVA_HOME=/opt/jdk-21`.
- The publish step `bind aar` binds `<path>/target/<artifactId>-<version>.aar`, and, when the
  maven artifact declares `sbom:`, writes it with `cyclonedx-gomod mod`.
- The pom is the platform's, not the tag's (there is no `pom.xml`): `Bind` makes it
  (`publish.AarPom`: the coordinates, the release version, `<packaging>aar</packaging>`, no
  dependencies, since gomobile links the Go side into the `.aar`) and the manifest carries it and
  its digest. `stage artifacts` writes `aN.aar` and that pom; the check refuses any other pom and an
  `.aar` that is no zip holding `AndroidManifest.xml` and `classes.jar`; the content hash is a
  jar's, over the `.aar`'s entries. `publish artifacts` `PUT`s `<artifactId>-<version>.aar` and
  the `.pom` under the Maven path. The maven artifact takes no `link:` or `include:`.
- Without `android-library:` the plan still composes; `smoke bind` and `bind aar` then stop,
  saying what is missing.
- `memory-probe:` is off: gomobile's peak is not measured yet.
- `stage artifacts` and `publish artifacts` run the tools image's binary
  (`QITS_RELEASE_TOOLS_IMAGE`), which lags this service: until it carries qits-4185 an
  android-library release fails at staging (it looks for a `.jar`), never publishing a wrong file.

### Android apps (`android-app`)

qits-4186, epic qits-2397. One Gradle module `app` (Kotlin DSL, `gradle/libs.versions.toml`),
released as the `apk` artifact above:

```yaml
archetype: android-app
artifacts:
  - { type: apk, name: qits-landing-kotlinapp, path: app/build/outputs/apk/release/app-release.apk }
```

- Every Gradle call is `JAVA_HOME=/opt/jdk-21 gradle --no-daemon -I "$QITS_GRADLE_INIT"`: the
  image's Gradle (never `./gradlew`), ci-slot's JDK 21, the platform's init script, and
  `GRADLE_USER_HOME` the volume's `cache/gradle` (the prologue's, above).
- Each call passes three properties, the only platform values the app reads:
  `-Pqits.domain=$QITS_DOMAIN`, `-Pqits.versionName=…` and `-Pqits.versionCode=…`. In QA they are
  `qa` and `1`; in the release worktree `$QITS_VERSION` and `$QITS_APK_VERSION_CODE` (whole
  minutes from 2026-01-01T00:00Z to the version's time, `apkversion.FromCalver`, the number
  `publish artifacts` sends the store). A release step told no positive versionCode stops before
  Gradle runs.
- dependencies: `gradle dependencies` runs `:app:dependencies` (memory 3000), keyed on
  `settings.gradle.kts`, `app/build.gradle.kts` and `gradle/libs.versions.toml`.
- build: `build and test` (memory 6000) runs `lintDebug testDebugUnitTest assembleDebug`, then
  copies `app/build/test-results/testDebugUnitTest/TEST-*.xml` to `target/surefire-reports/`,
  where `submit reports` collects JVM test results (a Maven build's surefire directory), also when
  Gradle failed.
- publish: `assemble release` (memory 6000) runs `assembleRelease`. The app sets no release
  `signingConfig`, so Gradle leaves `app-release-unsigned.apk`; the step copies it to
  `app/build/outputs/apk/release/app-release.apk`, the path the apk artifact names. It is
  unsigned: the platform's `sign apk` step (below) signs it in place before `stage artifacts`
  copies it, and `publish artifacts` refuses an APK `apksigner verify` does not accept.
- QA (the fold) never signs: its `assembleDebug` APK carries the debug key Gradle
  makes per container, a throwaway. The publish phase, and with it `sign apk`, runs only in the
  release worktree (`KindRelease`).

#### Signing the APK (`sign apk`)

qits-4187, epic qits-2397 ("Signing key" page). A platform step of the android-app archetype's
publish phase, after every step of the archetype and the repository and before `stage artifacts`
(which reads the APK). It runs in the target's preparer (qits-4249), never in the request's
container: the key is in no container that ran repository code. It declares 1000 MB (apksigner's
JVM), so the preparer grows for it. A repository step can not take its name.

- **What it is handed.** The service unseals the platform's key (`internal/signingkeys`,
  `Unseal`) only for this step and puts it in the lease as `QITS_ANDROID_KEYSTORE_SECRET` (the
  PKCS#12 keystore, base64) and `QITS_ANDROID_KEYSTORE_PASSWORD`. The lease asks for secret files
  (qits-3510): the step daemon writes both to `/dev/shm/qits-step.<key>/<KEY>` (directory 0700, files
  0400) and exports only `<KEY>_FILE`, so the key is in no process's environment. Generalised from
  the token: a step that declares secrets (`declaresSecrets`, today only this one) always gets
  them as files, and any other step handed one fails. It is also told
  `QITS_ANDROID_CERTIFICATE_SHA256` (the stored fingerprint, as `qits signing-keys show` prints it)
  and `QITS_SIGN_APK_PATHS` (the paths of release.yml's `type: apk` artifacts, one per line). It
  gets no token.
- **When it starts.** Only when no step of another worktree of the request runs, and no step of
  another worktree starts while it runs (the volume window, as `stage artifacts`), so nothing
  changes the APK while it is signed. With no `type: apk` artifact it is skipped.
- **What it runs** (`internal/dsl/platform/sign-apk.sh`), with the newest build-tools under
  `$ANDROID_HOME` (else `PATH`): it decodes the keystore beside its secret file (0600, a
  directory of its own on the tmpfs, never the worktree), then for each APK, refusing a path that
  leaves the worktree, a worktree reached through a link, and a path that is a link or lies in
  one (it reads and writes from inside the APK's directory, and signs a copy of its own): `zipalign -p -f 4`, then `apksigner sign --ks <file> --ks-type
  PKCS12 --ks-pass file:<file> --ks-key-alias qits-release
  --v2-signing-enabled true --v3-signing-enabled true --v4-signing-enabled false`, then `apksigner
  verify --verbose --print-certs`. The signed APK must verify with schemes v2 and v3 and its
  `Signer #1 certificate SHA-256 digest` must be the stored fingerprint, or the release fails
  and the unsigned APK stays. Only then does the signed file replace the one at `path`. The
  decoded keystore and both secret files are removed when the step ends, whatever its outcome,
  and the runner removes their directory.
- **No key.** With no key stored the release fails before the step asks for a lease: `no Android
  signing key: an admin runs qits signing-keys generate (or generates or imports one on the admin
  page /system/signing-keys), then the release is published again`. Without a sealing key
  (`QITS_RELEASE_SEALING_KEY`) it fails saying the key cannot be unsealed.
- **The fingerprint the store keeps** is not sent by this step: `publish artifacts` reads it from
  the signed APK with `apksigner verify --print-certs` (above), and the apk store's `latest.json`
  serves it as `certificateSha256`.
- `memory-probe:` is off (JVMs).

#### Emulator tests (`requires: [kvm]`)

qits-4188. With `requires: [kvm]` in `release.yml` (see "Target capabilities"), the archetype adds
the build step `emulator tests` (memory 6000, timeout 1800) right after `build and test`, before
`submit reports`; without it the plan has no such step. The request then runs only on a target
whose runner reports `/dev/kvm`, which the `build` user can read and write. The step:

1. fails at once when `/dev/kvm` is not read- and writable;
2. makes a directory of its own on the volume, `$QITS_RELEASE_ROOT/state/emulator/run.XXXXXX`
   (the AVD's disk images take gigabytes, so never `/tmp`, and never under the read-only
   `/opt/android-sdk`), and points `ANDROID_AVD_HOME`, `ANDROID_USER_HOME` and
   `ANDROID_EMULATOR_HOME` into it; such directories older than a day (a killed step's) are
   removed first;
3. builds both APKs (`assembleDebug assembleDebugAndroidTest`) the way `build and test` runs Gradle
   (JDK 21, no daemon, `-I "$QITS_GRADLE_INIT"`, the three `-Pqits.*` properties at `qa` and `1`),
   with Kotlin compiled in Gradle's process, so the compiler's memory is gone before the emulator
   starts;
4. creates the AVD `qits` with `avdmanager create avd --package
   'system-images;android-37.0;google_apis;x86_64'` (ci-slot's image, on JDK 21);
5. starts `$ANDROID_HOME/emulator/emulator -avd qits -port 5554 -memory 2048 -lowram -no-window
   -no-audio -no-boot-anim -no-snapshot -gpu swiftshader_indirect -accel on` in the background,
   logging to a file in that directory (`ANDROID_SERIAL=emulator-5554`); without `-lowram` the
   emulator raises `-memory` to its own minimum for the API level;
6. waits, 300 s at most, for `adb wait-for-device` and then `getprop sys.boot_completed` = 1, and
   fails with the emulator log's tail when it does not boot or exits;
7. removes the results and copied reports of an earlier run, and runs `connectedDebugAndroidTest`
   with a 1 GB Gradle heap. The log says the guest's `MemTotal` and, after the boot and after the
   tests, which processes hold 50 MB or more;
8. copies every `TEST-*.xml` under `app/build/outputs/androidTest-results/connected/` to
   `target/surefire-reports/TEST-connectedDebugAndroidTest-<n>.xml`, where `submit reports`
   collects it with the unit tests', also when Gradle failed;
9. fails when the emulator died before the tests ended, when Gradle failed, or when no instrumented
   test ran (none exist, or all were filtered or skipped, qits-4376);
10. on any exit, in a trap: `adb emu kill`, then the emulator's process (killed after 20 s),
    `adb kill-server`, and the directory. The trap replaces the prologue's, so it also removes
    `QITS_STEP_TMP`.

The app brings its instrumented tests (`app/src/androidTest`, a `testInstrumentationRunner`, the
androidTest dependencies); the archetype brings no test code. An app that has none leaves `kvm` out
of `requires:`. qits-landing-kotlinapp's step peaked at 3834 MB (qits-4376).

## Image builds

A step with `buildkit: true` (java-service, go-service and oci `build image`, daemon `build
daemon`, cli `check tapes`) needs `BUILDKIT_HOST` and a registry credential: its base images come
from the gated registries, and a push needs one too. A build step runs the repository's code and
gets no token, so these steps are OWED and the fold's verdict is `BLOCKED` with reason `BUILDKIT`.
qits-3379 must provide, before they run:

- **A builder that holds no credential the step can read**: either a builder that pulls with its
  own credential and only builds to an OCI archive on the volume (`--output type=oci`), with the
  push left to a publish step that holds a token after the trust check; or a builder that pushes
  under a `rel-` tag with its own credential, scoped so a step cannot push anything else.
- **The memory of the builder.** Open (owner decision), nothing chosen: (a) the builder stays
  outside the pool, as today, and a `buildctl` step leases 1000 MB, which leaves image builds
  unaccounted; (b) a builder per lease inside the step's container, its memory inside the lease,
  which needs a user namespace the hardened step containers do not allow; (c) one builder whose
  cap qits-system takes out of the release pool, each image build asking its share as a lease.

The other build steps need no network credential: they read only what the dependencies phase put
on the volume.

### Recommendation: a platform-owned build lease

No step builds an image. qits-system runs the build in a lease of its own, with BuildKit outside
every step container; this service asks for it, and the repository's code runs only inside BuildKit's
`RUN` sandbox, which holds no credential.

- **The lease kind.** A new slot type `IMAGE_BUILD` in qits-system's `POST /leases`, counted in MB
  of release memory like `RELEASE` (the build's memory comes out of the same pool, so release
  memory stays the one budget): `{slotType: "IMAGE_BUILD", ownerRef: "<request>-image-<version>-<name>",
  projectId, workKey: "<request's volume key>", releaseMemory: <MB>, build: {repository: "<githost
  id>", sha: "<release commit>", dockerfile: "<path in the tree>", image: "<registry>/<name>",
  tags: ["<version>"]}}`. It answers a lease like the others: `GET /leases/{id}` gives the state
  (`STARTING`, `RUNNING`, `SUCCEEDED`, `FAILED`) and, at `SUCCEEDED`, the pushed digest;
  `GET /leases/{id}/log` the build's output (redacted by qits-system); `DELETE /leases/{id}` ends it.
  `GET /leases?ownerRef=` finds it again after a restart, so asking twice adopts the running build.
- **The context.** qits-system makes it itself: a tar of the tree at `sha`, read from the githost
  (`GET /api/repositories/{id}/archive?ref=<sha>`, which the githost must add, or a fetch into a
  fresh repository of the runner's), never the volume. What is built is the tag, byte for byte.
- **The credentials.** The builder pulls bases from the gated registries and pushes to
  `registry.qits.<domain>` with a credential qits-system mints for the lease, scoped to the one
  image name and held in BuildKit's session, not in the build: no `RUN` line can read it, no
  `--secret` is passed, `network: none` for `RUN` unless the Dockerfile asks for the proxy.
- **The runner.** It must run `buildkitd` rootless per lease (or one shared daemon with a cap
  qits-system takes out of the release pool), apply the lease's memory as the daemon's cgroup
  limit, and report the digest. Until it does, qits-system refuses the slot type and this service
  keeps image releases `BLOCKED`.

This service's side is `checkout.ImageBuilds` (`internal/checkout/images.go`): the publish phase
asks it for every declared `docker` artifact and every `buildkit` publish step, on every pass, with
the same `ImageBuild` (request, volume key, version, repository, release commit, name, Dockerfile,
memory). `BUILDING` keeps the phase pending, `FAILED` fails it, `BUILT` publishes the image and
announces it; anything else keeps the phase `BLOCKED` with the builder's reason, which the request
shows in `publishState` and `publishDetail`. The standing builder is `NoImageBuilds`, which answers
"unavailable", so every image archetype (java-service, go-service, oci, daemon, cli) stays `BLOCKED`
until qits-system offers the lease and a client for it replaces it.

**Where an image builds and who pushes it** (qits-3959, qits-4259). Every image build — a step's
(`build image`, `build daemon`, the exports) and a release image's checks, build and SBOM export —
runs as a command in the request's own container, in rootless BuildKit started for it, under the
command's memory. It carries no credential: its docker config is empty, it builds from the
worktree, and it pulls the platform's images and the cache of the release before through the
node's image cache, which reads the registry with the node's own credential. No run waits for
another request's build at a shared gate.

A release image's build does not push. It exports the image as an OCI image layout onto the
request's volume (`--output type=oci,tar=false` at `.qits-images/<owner ref>`, after clearing the
layouts of the builds before it, as the request's images are pushed one after another) and prints
the digest it built (`QITS_IMAGE_DIGEST=`) and the layout (`QITS_IMAGE_LAYOUT=`). A build that
exited 0 and whose log cannot be read, as while its runner reconnects, is not decided: its log is read
again in later passes, for 15 minutes from its end, and then the image is `FAILED` with the reason.
One whose log names no layout is `FAILED` too. Such a build was once `BUILT` with no digest, and
its version was released without its image (qits-5285); that record is no reason to skip a later build. The target's
preparer then pushes that layout with the image's push token, which it takes as a file
(`secretFiles`): `skopeo copy --preserve-digests` from `release-tools` (ci-slot's skopeo), once
for each name (`<name>:<version>`, then `:latest` for a `latest` image), so the layers are the
ones the build made and the manifest lands as it was built. A push that lands under another digest
than the build made fails, and only a push that ran to its end makes the image `BUILT`, with that
digest, as before. The push prints the digest it pushed (`QITS_IMAGE_DIGEST=`), and exits 0 only
once every name answered the build's digest, which is stored with the push. So a push that exits
0 and whose log cannot be read is `BUILT` with that stored digest: the step daemon withholds the log
of a step that took a secret once it restarted (`target.ErrLogWithheld`; under qits-system's
commands a runner upgrade during a large image's push did that to qwoeo-rr-30 and qprod-rr-40,
qits-4267).
A push that exits 0 with a readable log that names no digest fails, and says so. Whatever a build or
push says, its image is `BUILT` only once the registry answers that it holds `<name>:<version>`, one
`HEAD` for each image, and for a preparer's push at the digest it pushed (qits-5285). The publish step
waits for that, so nothing else of a version is published without its image. A registry that does not
answer is asked again for 30 minutes, and then the image fails. A later run of the publish phase
asks it too before it takes an image as built, and builds one that is gone again. A copy
that fails is tried again (qits-5117), at most five times in all, 5, 10, 20 and 40 seconds apart,
and no try begins once two thirds of the push's 30 minutes are gone; the log has each try's error
and its number. Not tried again is what no later try can change: a refusal (401, 403, denied), a
name, manifest, digest or size the registry does not take, a layout that cannot be read or no
longer matches its digest, a full disk, a killed skopeo, a push that landed under another digest. A failed push
fails with the last lines of its log, skopeo's or the registry's error, or, when that log cannot
be read, with why. The preparer shows every request's directory and holds other requests' secret
files, so the push reads no layout through a link, and it copies none (qits-4285: qits-4259's push
copied each multi-GB layout into the preparer's `/tmp`, so a large image took its size two or three
times on a release machine). It enters the layout by its physical path (`cd -P`) and refuses unless
that is exactly `<root>/.qits-images/<owner ref>`, then hard-links it into a snapshot in the
request's git store (`git/.qits-image-push/`), on the same filesystem: no data is copied. The git
store is mounted read-only in the request's container (qits-3510), so the container cannot rename,
swap or add an entry of the snapshot between its check and the push. The snapshot must hold nothing
but directories and plain files, each the same file (device and inode) as at its path in the
request's own layout: that catches a directory swapped for a link while the snapshot was made,
which `cp` would have followed. The container can still write into a linked file, as into its
layout before; that changes what is pushed, never what is read, and the registry and the digest
comparison refuse what no longer matches. Pushed or not, the layout and the snapshot leave the
volume when the push ends (a rerun of the publish phase builds the image again, so nothing pushes
from them twice), removed from inside `.qits-images` entered without a link and by the layout's own
name, never another request's files. A build that fails removes the layout it exported itself, in
the request's container, and the next image build clears `.qits-images` as before. A push or
snapshot that runs out of disk space fails naming the disk error (`no space left on device`), not
"no digest". Whatever is left, a push lost with its preparer included, goes with the work volume
when the request ends (WITHDRAWN, OBSOLETE, FINALIZED, or REJECTED with nothing to run): it is
purged, the git store's volume with it. A preparer without skopeo
fails the push and says so. The push token is commissioned for the push, scoped to the request's
project and repository, and deleted when it ends. A build's or push's token is stored before its start:
a process starts it only while the build still holds that token, and the next ask after one that was cut
off finds the running build or push and keeps its token (qits-4733).

Where the request's container has no builder of its own (the command exits 75), or the Dockerfile has
`RUN --network=none` or `# syntax=`, which that builder cannot run (74, qits-5760), the build goes to
the node's shared builder, an `IMAGE_BUILD` lease outside every request's container, with the
lease's registry auth: it pushes there itself, at the memory it declares, as before qits-3959. A
request whose containers are nodes-control's (qits-5342) has no such builder: there both fail, and the
log says why.

**The context comes from the git host** (qits-3952), on the shared builder. A check and a push
there build the release commit itself: the lease names the repository, and its spec names the address
(`QITS_IMAGE_BUILD_GIT_URL`), the commit (`QITS_IMAGE_BUILD_GIT_SHA`) and the lease's own token
(`QITS_IMAGE_BUILD_GIT_TOKEN`), and no worktree. The runner fetches that one commit into the build
container's `/tmp` and builds there with the same context, Dockerfile, args and cache. The request's
volume does not pin such a lease, so qits-system places it on any release target with builder room
and release memory, and a burst of builds runs on every target at once. Two builds still use the
worktree and so run on the volume's target: an export (it writes into the worktree), and every build
of a commit with a `.gitmodules` (its submodules, and what the steps built in them, are only in the
worktree). A qits-system that refuses a repository on an image build (one from before qits-3952)
gets the worktree build instead. In the request's own container the same build uses the worktree
(`QITS_IMAGE_BUILD_RELEASE_WORKTREE` names it beside the git address): the container holds no
token to fetch the commit with (qits-4259).

`SystemImageBuilds` keeps each image's outcome in Postgres (`release_image_build`, qits-3882): its
lease, its push credential, its state and the pushed digest, per request, version, generation and
image. A restart of qits-release-service follows the stored lease or answers the stored outcome, so
a release resumes at its next unfinished image; a Republish's new generation builds afresh.

A release's images are built before anything of it is published (qits-3884). `SystemImageBuilds`
builds from the release worktree, so the worktree's steps run first, up to and including `stage
artifacts`; the `publish artifacts` step, the one that holds a token and publishes the maven, npm,
go, contract and daemon artifacts and the SBOMs, stays `QUEUED` ("Waiting for the release's images
before publishing") until every image of the worktree's generation is `BUILT`. While one builds the
phase is pending; when one fails the phase fails with the image's reason and `publish artifacts` is
skipped without ever running, so a failed image leaves nothing of the version published. Only once
every image is built does `publish artifacts` run, and the phase passes with what it published and
the images. The hold is decided from the stored builds (`release_image_build`), never from memory, so
a restart holds or releases the step the same way; a Republish's new generation is held for its own
builds.

**The log of a running image build** (qits-5234) is read at the step that waits for it: the log of
`publish artifacts` (`qits release-request step <id> --logs` or `--follow`, the step page) answers
the command that runs now (a check, the build, its push, the SBOM export), each led by a line
`--- build of the image <name> <version>, command <id> ---`. A reader that follows it is taken from
one command to the next, each read to its end first, and at last to the step's own log. Reading
changes nothing. Output that is withheld, gone or cannot be read now is a line or an
empty page. The shared builder's lines carry their time in brackets. A failed build's detail holds the last 10 lines of its whole log. That read is
bounded: the end is found by seeking, 64 KiB of it are read, and after 30 seconds it is given up and
the detail says so.

**The kept log of an image build** (qits-5234). When a command has ended, its log is stored in
`release_image_build_log`, one row per command, before its lease, command or container is ended:
after success and failure, before a build runs again for its memory or on the shared builder, and as
far as it got when a rerun of the publish phase or the end of the request's container stops it. An
image an earlier move of the worktree built is not built again: its logs are at that move's step.
Once `publish artifacts` has ended, or was skipped as its image failed, its log read from the start
answers the kept logs first, in the order the commands ended and with the lines that name them, then
the step's own. While the step runs, a read from the start answers its own log alone. The logs are
only for people to read: every decision reads the step's own log.

- **Redacted before it is stored**, and what the step daemon withholds stays withheld.
- **At most about 1 MiB per log.** A longer one keeps its first 256 KiB, its last 768 KiB and up to
  64 KiB of the error lines between them; a line says how many lines or bytes are missing there.
- **Deleted after 14 days**, and the oldest before that once all logs together exceed 512 MiB of
  text. The checkout pass deletes at most 200 at a time, every 10 minutes and in the next pass while
  more are owed.
- **It never fails a release.** A read is given up after 10 seconds (3 where a running build is
  stopped) and a write after 3. A log not read is a line in its place; a log not
  stored is a warning of the service.

**Slow or hung?** (qits-5234) Each line BuildKit prints for a build in the request's own container
has its time in UTC in brackets, `[2026-12-25T00:13:21Z] #6 DONE 3.0s`, and each full minute without
output a line of its own, `[2026-12-25T00:17:21Z] qits-release: no output for 240 s`. That holds for
every such build: a release image's checks, build and SBOM export (not its push), and QA's `build
image` and `build daemon` and a daemon's export. Silence does not prove a hang: a stage can print
little while a slow disk works. The script's own lines have no time (`QITS_IMAGE_DIGEST=`,
`QITS_IMAGE_LAYOUT=`, the reason a build takes the shared builder), and a failure's detail quotes
the lines without it, a silence as one line. The times never decide a build: its exit code is
`buildctl`'s, and where bash cannot print them the output comes as it is.

### The `build:` map of a docker artifact

qits-3883. A `docker` artifact of `release.yml` says how its image is built in an optional `build:`
map; every key is optional:

```yaml
artifacts:
  - type: docker
    name: qits/qits-system-runner
    sbom: out/sbom.json
    build:
      dockerfile: docker/Dockerfile   # repository-relative; default <dir>/Dockerfile
      target: image                   # the stage pushed; default the last
      check: [check]                  # stages built without a push before the push
      args: { CI_SLOT_IMAGE: "${IMAGE:qits/build-images/ci-slot}" }
      latest: true                    # also push :latest, from the same build
      sbom-target: sbom               # export this stage as the image's SBOM
      central: direct                 # resolve Maven Central directly, not through qits-mirror
      memory-mb: 6000
      timeout-seconds: 5400
      rewrite-timestamp: false        # large images no service rolls out; default true
```

| Key | What it does |
|---|---|
| `dockerfile` | The Dockerfile, relative to the repository; its directory and name go to the lease apart. Without it, `Dockerfile` in the repository's root, or in `docker/` when only that one exists. |
| `target` | The stage built and pushed. Default: the last. |
| `check` | Stages built before the push, from the same Dockerfile and args, pushing nothing, each a lease of its own. One that fails fails the image and the release, naming the stage, and nothing of the image is pushed; `publish artifacts` is then skipped like after any failed image (qits-3884). |
| `args` | Build args, `[A-Za-z_][A-Za-z0-9_]*` names. A value may hold `${QITS_DOMAIN}`, `${VERSION}` (the release's) and `${IMAGE:<name>}`, which is `registry.qits.<domain>/<name>:<version>`: the image `<name>` this release pushes. `<name>` must be another docker artifact of the same `release.yml`; the image is then built after it is pushed. A reference to an image that is not declared, to itself, or a cycle refuses the file. Every build also gets `QITS_DOMAIN` and `GONOSUMDB`. |
| `latest` | Also tags the push `:latest`. It is the same build, so `:latest` and `:<version>` share one digest. |
| `sbom-target` | After the push, this stage is exported (a build that pushes nothing) into the directory of the artifact's `sbom:` path in the release worktree, and the publish step submits that file as the image's SBOM. Needs `sbom:`, a `.json` file in a directory of its own (`out/sbom.json`, not `sbom.json`). The file must be a CycloneDX JSON document; when it is not there, not readable or not CycloneDX, or the export fails, the document derived from the Dockerfile's `FROM` lines is submitted instead. The export is one of the image's builds, so `publish artifacts`, held until every build of the release's images is done (qits-3884), runs only once the file is there; a failed export is done too, and does not hold it. |
| `central` | `direct` sets the build arg `QITS_MAVEN_CENTRAL_URL` empty, which keeps the runner from pointing it at the node's mirror of qits-mirror (for qits-mirror itself, which must not build through itself). The one value; it cannot go with an `args:` of the same name. |
| `memory-mb`, `timeout-seconds` | The build's declared memory (at least what the plan's buildkit build steps declare, and 4000) and its limit (default 3600). Built in the request's container, it asks what it learned it needs, never more (qits-3958, README "Learned memory"). |
| `rewrite-timestamp` | `true` or `false`; default `true`. By default the export sets every file time in the image's layers to 0, so the same inputs give the same digest and an unchanged image is not rolled out (qits-4730). `false` exports the layers with the times they have (qits-5243). See "Large images and `rewrite-timestamp`" below. |

A key it does not know, a target or check that is not `[A-Za-z0-9._-]+`, a path that is absolute,
not clean or inside `.git`, or any value it cannot use refuses `release.yml`: the fold's plan fails
with the line and the reason, and no release is cut.

**Large images and `rewrite-timestamp`** (qits-5243). BuildKit rewrites every layer above the base
image at each export, also a layer that came from the cache and was rewritten before: it
decompresses and compresses it again and gets the same bytes. For an image of several GB that takes
minutes in every release. `rewrite-timestamp: false` leaves only that step out;
`SOURCE_DATE_EPOCH=0` stays, so the config and the history keep their fixed times.

- **Use it** for large images that no service rolls out, such as build and tool images. Leave it out
  for a service's image: its binary is built anew each time, so it needs the rewrite for an equal
  digest, and the rewrite costs it about a second.
- **What it costs.** The digest then stays the same only while the layers come from the layer cache.
  When the cache is lost, the layers are built again and copied files get new times, so the layers
  get new digests once. The manifest's digest may also change once when the key is set or removed.
- **Where it applies.** To the push build in the request's own container. A check and an SBOM export
  make no image. The lease of the node's shared builder does not carry the key. The archetypes'
  own `publish image` steps, whose scripts say `rewrite-timestamp=true`, never run for a declared
  image: the platform builds it.
- **Where it is refused.** A value that is not `true` or `false` (`no`, `"false"` or nothing), the
  key outside `build:`, and a `build:` on an artifact that is not `docker`.

**The layer cache.** Every push exports its layer cache inline (`--export-cache type=inline`:
metadata in the image's config, no extra blobs) and imports one (`--import-cache
type=registry`): `:latest` for a `latest` image, otherwise the image at the repository's previous
published release; none at its first. A ref that is not there costs only the cache. Checks and
exports import the same cache.

**Leases and keys.** A check, the push and the export are three kinds of `IMAGE_BUILD` lease of the
same image, each with its own owner ref; the push keeps the key it always had, and its stored
build follows first its build's command (`imgr-…`) and then the preparer's push (`imgp-…`), so a
restart of this service finds either. Every lease carries the registry credential for BuildKit's
client session, for the shared builder, which the registry does not answer anonymously; a build in
the request's own container is given none of it (qits-4259). Nothing reaches a `RUN` step.

**Without a `build:` map** the image is built plain: `<dir>/Dockerfile`, no target, no build args,
the default memory and limit, not also pushed as `:latest`, no checks. No build is keyed on the image
name; whatever an image needs beyond that, it declares. The name-keyed specs repositories were built
with before they declared `build:` (qits-platform-access-mcp-service, qits-system-runner,
qits-mirror-node, the build-images, qits/project-agent after the daemon image of its release) are
kept only to make the SBOMs of earlier versions (qits-3949) whose release.yml declares no `build:`
map for the image; the SBOM of the version being released is made from the plain build it gets.

### The image of an app without a Dockerfile

qits-5522. An `archetype: app` repository with an image and neither `Dockerfile` nor
`docker/Dockerfile` gets its image from the platform: `internal/dsl/app/Dockerfile` (Node, `curl`,
the app, not root, `node server/server.mjs`). The image build installs and builds nothing. An app
with a Dockerfile, or whose `build:` map names a `dockerfile`, `target`, `check` or `sbom-target`,
is built as any other repository.

- **The build** must leave exactly one `dist/<name>/server/server.mjs`. Everything in `dist/<name>`
  but source maps goes into the image; it brings no `node_modules`, so the server must be bundled.
- **`keep app bundle`** keeps the fold's `dist/` in `/workspace/bundle`, because the move to the
  release commit removes it.
- **`app bundle`** ships that app only if the release commit changes nothing but the version in
  `package.json` or `package-lock.json`, the kept app is of the release's own fold, and no file in it
  holds the version it was built with. Otherwise, as on another volume, it builds the app from the
  release commit. Without an app the release fails; no image is made without one. Its log says which
  of the two it did, and why.
- **Source maps**: with a `@sourcemaps/…` docs artifact, the maps under `browser/` go to
  `.qits-sourcemaps`. The step fails when there is none, when two share a name, or when a script
  names its map. No image holds a map.
- **The context** is the release's worktree, never the commit on the git host, and
  `Dockerfile.dockerignore` lets only the app through. The image's SBOM is made from the platform's
  Dockerfile.

## The deployed pacts

A go-service or java-service that is a pact provider verifies, in `build and test`, the pacts of its
deployed consumers. This service reads them (`internal/deployedpacts`) at qits-maintenance
(`GET /maintenance/api/deployed-pacts`) and qits-artifacts (each pact package's jar), as
`qits artifacts fetch deployed-pacts` does, and needs a token: both admit
`qits:ci-run`, the role of a step token. A build step runs the repository's code and gets none, so
the platform step `fetch deployed pacts` (`platform/deployed-pacts.sh`) fetches them first, in the
dependencies phase of the fold (no other worktree builds, so none mints a token for it).
It runs like the checkout:

1. **With the token**, in the container's own `/tmp`: the tools image's
   `qits-release-service fetch-deployed-pacts` writes the pacts there (qits-4715). It fails when a
   service does not answer (it tries again for up to 105 s), refuses, or a jar lacks the pact. Then
   the step drops the token.
2. **Without the token** (`env -i`): every entry written must be
   `<consumer>/<version>/<file>_<repository>.json`, plain names only, regular files of at most 32 MB,
   1000 at most; anything else refuses all of it. `state`, `state/deployed-pacts` and the volume may
   not be links. The files are copied to `/workspace/state/deployed-pacts/<sha>`, which is made anew.

The names fetched are `contracts.provider` and every name in `contracts.former-providers`. A Go
service that replaced a Java one lists the Java repository there while consumers still publish pacts
for it, so those pacts stay verified until every consumer has moved. Each name is fetched on its own,
each file is checked against the name it was fetched for, and all land in the same directory; the
provider's own test verifies each name (qits-3398).

The build step copies them from there and points `QITS_DEPLOYED_PACTS_DIR` at the copy, keeping
only the consumers its `go.mod` or `pom.xml` pins, as qits-ci did. The pacts are data from other
repositories: nothing runs them. The step's token is deleted when its lease ends, as the checkout's.
Both calls have consumer pacts (`internal/contracts`).

**Until a platform had a pact for a provider** (qits-4846). On a new platform no deployed consumer
has a pact yet, so qits-maintenance rightly answers an empty list and a provider's
`TestConsumerPacts` would fail on it. qits-release keeps in its own database
(`release_deployed_pacts`) which repositories once had a deployed pact, and tells every declared
build step `QITS_HAD_DEPLOYED_PACTS`, always: `true` or `false`. When it is `false` and the fetch
succeeded with no pact at all, go-service's `build and test` leaves `TestConsumerPacts` out and logs
`NO CONTRACT WAS VERIFIED` with the reason, on any release. Once it is `true`, an empty list fails:
it may be a fault of qits-maintenance.

The service learns it from the fetch step, which says how many pacts there are in a line bound to
its nonce (`qits-release-deployed-pacts: <n>`). The line is read whatever the step exits with, and
before the build steps of the same fold start, so the first pact counts from the build that saw it
on, also when that build fails. A fetch that exited 0 and whose line cannot be read runs again. The
repository is what counts, not the name in `contracts.provider`: a new name does not start over.
Every repository with a `FINALIZED` release when `V0057` ran counts as having had a pact. A failed
fetch fails its own step and is never an empty list. java-service needs none of this: its tests also
verify the pacts the `pom.xml` pins, or accept that there are none.

A second line, `qits-release-deployed-pacts-set: <digest>`, says which pacts they are (qits-5294): the
SHA-256 of their sorted paths. qits-release calls a red and then green `TestConsumerPacts` flaky only
when both runs verified the same set (README, "Flaky tests"). A missing or malformed line fails
nothing; the set is then not known.

The step needs a tools image whose binary has the command. One without it fails the step: no release
step downloads the qits CLI any more (qits-4717).

## Example

`release.yml` names `archetype: java-service`. The repository's suite needs more memory and a smoke
test after the image build. Its `release-steps.yml`:

```yaml
memory:
  build/build and test: 8000
build:
  - name: smoke test
    after: build image
    memory: 1500
    script: ./smoke.sh
```

Its build phase is then: check application consistency, check pact parity, build image (2500 MB),
smoke test (1500 MB), build and test (8000 MB), check golden-master coverage,
submit reports. The golden files in `internal/archetypes/testdata/golden/` show every
archetype's whole plan.
