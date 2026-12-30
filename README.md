# qits-release-service

The qits-release service (epic qits-3367). It owns release requests and runs them. It replaces the
release code of the Java qits-projects, the release automations of qits-maintenance, and qits-ci.
The goal: a new push builds at once, because the checkout and the dependencies are already there.

**What runs today:** the skeleton (qits-3374), release requests (qits-3375), the standing
checkout (qits-3376), builds, gates and approval (qits-3377), the automations (qits-3378) and the
shadow trigger (qits-3380). A request can be opened, joined,
moved and withdrawn, and the githost folds its sources. Each open request keeps a volume with one
worktree for the fold and one per automation, and runs their checkout and dependency steps at once on
0-MB leases. The fold's worktree builds on leases of the memory its steps declare; its gates and
approval move the request to `READY`. The automations run as steps of the request and fold their
output in.

It deploys as the application `qits-release` at `release.qits.<domain>`, API base `/release/api`.

## The rulings that shape it

Owner rulings of 2026-12-07, in short (the epic has the full text):

- **Built beside the old flow.** Nothing is ported or imported: a fresh database and no request
  history. The Java release code stays until it is removed as a whole. One exception, for history
  (owner decision 2026-12-21, qits-4314): migration `V0049` imports the retired qits-projects'
  requests of 2026-09-10 to 2026-12-11 as `legacy` rows (`<repo name>-rr-<n>`, `release/` branches),
  all ended. They show in listings and are never work, a last release or a timing sample.
- **New names**, so both flows can share a repository: a request is `<short slug>-rr-<n>`, numbered
  from 1 (for example `qrels-rr-1`), and release branches are under `rel/`, never `release/`.
- **A standing checkout per request.** A volume on one runner node is kept for the whole life of the
  request, with one worktree for the fold and one per automation. The source branches have none
  (owner, 2026-12-27, qits-5504): the githost makes the fold, and every check runs on it.
- **Memory leases.** Checkout and dependency steps run without a lease. Only build steps lease
  memory, in units of 1 MB, as the release DSL declares; qits-system keeps the pool.
- **Learned memory** (qits-3958, qits-4007). A step asks for what it really needs, not the worst
  case it declares. Each command reports the most memory its container used while it ran
  (memory.current less file cache, sampled each second; the log's last line, `qits-release: memory
  peak <n> MB`), kept per repository and step in `release_step_memory`. Beside other measured
  commands in one container, a command reports the container's memory less theirs, by the resident
  memory of the processes: one belongs to the command whose `QITS_RELEASE_MEMORY_TAG` it or its
  nearest tagged parent carries (qits-4369: a BuildKit `RUN` step starts without the tag). An image
  build in the request's container is measured and sized like any other step. After 1 measured run
  a step asks for the highest peak of its last 10 plus 25% (at least 256 MB), rounded up to 64 MB, never more than it declares. Its
  container's limit is that figure. A step the kernel kills under it, or one that fails with a
  memory error in its log (a JVM sizes its heap from the limit: `java.lang.OutOfMemoryError`, exit
  1; qits-3985; or a child the kernel killed, which the container's memory.events counts), runs
  once more at its declared figure, charged to no attempt; the kill raises the
  figure (as a peak of its limit plus 25%) for the step's next 5 runs, and the peak of the run
  again for its next 10. Only a run that exited 0 at
  its learned figure, or ran out of memory, teaches. A release image built in the request's
  container learns the same way, under phase `release`, owner `platform`, step `image <name>` (a
  check or export adds its target): it declares its largest buildkit step's memory (at least 4000
  MB; a java-service's 10000), and until one of its own builds was measured it learns from the
  fold's build-phase buildkit steps (`build image`, `build daemon`), the one that learned the most.
  The build that pushes the image never asks less than that step does: its own builds mostly reuse
  the fold's layers, and one that compiles again needs what the step needs (qits-4369).
  Out of memory under that, it runs once more at its declared figure, under a new command id. A
  build on the node's shared builder is measured by nothing and asks its declared figure.
- **Node's own heap** (qits-5647). A step that fails with node's own line of a full JavaScript heap
  (`FATAL ERROR: … JavaScript heap out of memory`, `Worker terminated due to reaching memory limit:
  JS heap out of memory`), and with no failed test or compiler error, runs again once. That is its
  one repeat in all, beside those for its memory and its tests. Without a heap limit of its own node
  takes one from the container's memory, up to a cap; so a step that ran below its declared figure
  runs again at that, and raises what it learned, as after a kill. Any other runs again with the
  same memory and teaches the step's figure nothing. If it ends so again it fails with `MEMORY`, and
  its detail names both ways out: the heap limit, and the step's memory where no limit is set.
- **A kill while a step runs** (qits-5462). When the kernel kills a process of the container for its
  memory, the command says so in its log within about a second (`qits-release: the kernel killed a
  process of the container for its memory`), and once more when it ends. `RunTestCounts` looks for
  that line. A step is broken by the kill when, after it and in the same attempt, a test failed that
  had not failed before, or its log did not grow for 90 seconds; a log that cannot be read is not
  silent. It is stored in `release_step_run.memory_broken_at` (`V0069`), and the checkout pass ends
  the command, keeps its log and, only once the command is gone, runs the step once more at its
  declared figure, charged to no attempt. A step that goes on well after a kill is left alone, and so
  is one at its declared figure, as there is no more memory to repeat it with, and one that publishes.
  A step or image build that exits 0 after a kill has passed and is not repeated. That kill, and one
  in the log of a step a person cancels, raises the figure as any other.
- **One BuildKit per node, where it is switched on** (qits-5447, `QITS_RELEASE_SHARED_BUILDERS`). An
  image build is still a command of its request's container, but it builds in the node's BuildKit,
  so a base image is unpacked once for the node. qits-release asks for the address before it gives
  the step to the container's step daemon ("The door"). qits-system-runner-godaemon deletes what
  neither a pin, an open request nor an image's latest build needs. When the builder goes away, the
  command waits for it up to a minute and builds again; without it, it uses the request's own. Such
  a build teaches no memory figure. A node can have a builder of this service instead, see "The
  shared image builder of a node".
- **The fold is made in the githost**, through its merge API.
- **Shadow run by toggle.** While a toggle in qits-toggles is off, the service mirrors every Java
  request and stops before the tag: no tag, no `SCMRelease`, no publish, no deploy, and its events
  carry a prefix. Turning the toggle on makes it the real flow.

## Release containers at nodes-control

`internal/nodehome` (qits-5342). A new release request goes to nodes-control instead of a lease of
qits-system when its node is on this service's list. The list is empty at first, and while it is empty
every call reaches qits-system as before and nodes-control is asked nothing about releases:

    qits release-request placement-nodes show
    qits release-request placement-nodes set <node> [<node> ...]    # the whole list
    qits release-request placement-nodes clear

- **A request keeps the home it began with.** Its place is a row in `release_node_volume`. A node that
  leaves the list gets no new request, and what runs there ends there. **Before this service goes back to a
  version without `internal/nodehome`, clear the list and wait until `release_node_volume`,
  `release_node_directory` and `release_node_standing` are empty:** such a version does not know these
  containers and gives none of them up, nor does it delete their directories.
- **Placement** (`place.go`, `internal/room`). A new request goes to the node with the least work per CPU, the
  new one included, among those of both homes that have what it requires and now have the memory for its
  largest step; with as much work, to the one with the most free memory (`system.ForNew`). The work is counted
  in requests of 4 CPUs: the requests there, or the node's load when that is more (CPUs busy and all work
  waiting for the disk, rounded to whole requests, with the requests that began and do not show in it yet). So
  an idle node of 24 CPUs gets two requests before an idle one of 12 gets its first. A node whose load is not
  known comes after those where it is; when none has the memory now, the most free memory decides. A node that
  never has the memory for the largest step is left out while another has it. A request's container is asked
  for with 2048 MB, the size of its `/go-tmp`, whatever its first step needs (`room.BeginMB`): a new request
  gets no node without that much free, one that waits for memory does not move there, and when no node can
  ever have it, its step fails and says so. The moves of requests that have a place already still go by free
  memory, and while the list is empty qits-system chooses. A node takes none while it is busy: its
  CPUs are 90 % busy, or its work waits for a CPU 20 % or for the disk 25 % of the time (all of it half of the
  time), over 30 seconds. That holds only while a request of releases does something there or began just now: a
  node that is busy with the work of others takes one more. Nor does it take any while it is in
  maintenance or quarantined in either home (the windows of qits-system are not known to nodes-control), while
  its health check at nodes-control fails (`health`, which counts as a quarantine: what runs goes on), and when
  as many requests began there as may before its load shows them: two with 24 CPUs or more, else one, for about 100
  seconds, as four of five builds begin within 95. When no node takes one, the requests wait by priority and then
  by age, and the detail of their volume says what each node has to do. A request that has a place keeps it.
- **A container** (`containers.go`) is written down with its id before it is asked for, so that one whose
  answer was lost is found. One that is gone, or was started anew, is asked for again under a new id with
  the same files. Three that fail in a row fail the step.
- **Memory** (`memory.go`). A container waits with 128 MB; each step raises the limit
  (`PUT .../memory`) and starts once that limit is in force. nodes-control keeps no place for who waits, so
  the order is made here: the preparer, then by priority and by which request came first. What an earlier
  one still needs, and what a running one had at most, is kept from those behind it. A step that no node
  could run when it is empty but for the standing containers (preparer, keeper and the node's image builder,
  also while that is only switched on) fails at once; one that another node can run moves there. An image
  build with the socket of its node's builder takes what is left beside it instead. A container that nodes-control has no room for keeps its turn in
  the same order (`release_node_container.room_mb`), and its request may move to a node with room: a field
  says that it waits for room (`release_step_run.wait_room_mb`), not the words of nodes-control.
- **A node that is away for 5 minutes** (`loop.go`) loses its requests: they begin again elsewhere, as with
  a volume that qits-system lost. Their containers are given up, so nodes-control ends them when the node
  is back. While nodes-control does not answer, no node counts as away, and a request
  stays while its container still talks to this service, or a preparer that does has a command of it. A
  preparer that talks and runs nothing of it only makes it 30 minutes, for a request with a container
  there. A node that is there and cannot run a container fails the step after 5 minutes in a row.
- The files, the preparer and the container's request are behind `nodehome.Files`, which is
  `internal/releasefiles` ("The files of releases on a node of nodes-control"). A node that was just listed
  has to pull the tools image first. Until its preparer runs, new requests go to leases.

## The shared image builder of a node

`internal/imagebuilder` (qits-5760). On a node that is switched on, this service requests one
container from nodes-control (`https://nodes.<domain>`, contract section 14) in which BuildKit runs
for the image builds of every release request there. No node is switched on by a release: the setting
is a row of `release_image_builder`, and without one nothing of this calls anybody.

    qits release-request image-builders set <node> [--memory-mb 8192]    # on, or another memory
    qits release-request image-builders list
    qits release-request image-builders off <node>                       # back

**Before this service goes back to an older version, switch every node off** and wait until `list` is
empty: a version without the builder gives none up, so each would keep its memory on its node, and that
version's sweep deletes the token of its step daemon. Whoever switches a node on has to know that.

Steps for switching a node on:

1. The runner on it is a version that knows the builder (below), and the node has the memory free.
2. `set <node>`, then `list` until it is `usable`: the first start pulls the tools image.
3. Watch the builds of the next releases there. Each says in its log whether it builds on the shared builder.
4. If something is wrong, `off <node>`. **If this service has to go back to an older version, first
   `off` for every node that `list` shows, and wait until it shows none.**

- **On:** the builder is requested within 15 seconds, and builds go to it once it runs. Until then, and
  whenever it is not usable (it is exchanged, stopped, or its node is away), a build goes where it went
  before: to the runner's builder on a node of `QITS_RELEASE_SHARED_BUILDERS`, else to its request's own.
  Only a build in a container with the builder's socket waits while the builder is exchanged, up to 5 minutes
  from the start of the exchange: its own builder has an empty store. Its step has not started then, so its time does not run.
  An exchange comes with every new tools image, once no build runs, and keeps the store.
- **Off:** new builds go back at once, those in the builder end there, then it is given up and
  its store is removed. Where nodes-control does not take the removal, the store stays on the node for a
  week as an orphan volume. Once it is being given up that is done to the end: a
  node that is switched on again meanwhile gets a new builder with an empty store.
- **Only the step that starts a build gets in.** The RUN steps of all builds are on the builder's network,
  and whoever reaches `buildkitd` controls it. So it takes only clients with a certificate of an authority
  that is made with each container and kept as the step daemon's token is. A build gets a certificate of
  its own, good for a day, with the address; the step daemon takes its key for a secret, and BuildKit gives
  a RUN step nothing of the environment of its client. A handshake takes about 1 ms, and a GB to or from
  the builder about 0.2 s of one processor more.
- **What the keys open.** Whoever has the certificate of a build controls the builder for a day. It is in the
  environment of that build's step in the release container, where a process of the same user can read it. So
  it holds off RUN steps, not a repository whose own release steps look for it beside the build. The runner's
  builder asks for none. A process of 1001 in the builder's container can read what the container was
  started with, and no RUN step is one: the builder's own certificate, which is for a server and signs
  nothing, and the token of its step daemon, which does not expire, but opens only the connection of the
  step daemon of this one builder.
- **Cache mounts are apart for each project** (`BUILDKIT_CACHE_MOUNT_NS`, the project's id). A project keeps
  its warm caches. The first build of each project fills its own, and a RUN step with a cache mount without
  an `id` is taken from the layers of its own project only. The builder takes frontend images
  (`# syntax=`) of `docker/dockerfile` only, as another one could ignore that.
- **No step gets a network of its own.** Neither this builder nor a request's own may make one, so
  `RUN --network=none` and every frontend image (`# syntax=`) fail there. The build's script reads the
  Dockerfile first, sends such a build to the runner's builder, whichever stage has the line, and names the
  line in the log. In a container of nodes-control, which has no runner beside it
  (`QITS_RELEASE_NO_RUNNER_BUILDER`), the build fails with that line and what to do: a check can keep itself
  offline without `--network=none`, as those of qits-workspace-oci do. So does a build whose container has
  no working builder, and no build of a request there is ever asked of qits-system.
- **The runner has to know it:** qits-system-runner-godaemon joins a release container to the network of
  the builder for a build, as long as releases run in leases (qits-5342). It has to be a version that
  makes that network at its start, and does not count this builder as a build in its own.
- **Memory:** 6144 MiB unless the setting names another, changed while it runs. The container is
  permanent (no `job`), so all of it counts for this service on its node for as long as the node is on,
  whether something builds or not. When the step that fails says that it or a process of it was killed, the
  build is made once more in the request's own, whose result counts. So is one that the builder lost
  (`no active session for`): with almost no memory left it kills nothing, but gets too slow for its client.
  The first failure stays in the log.
- **Base images are unpacked ahead of time** (`warm.go`), as a large one takes minutes and a build would wait
  for it. Which ones: those that builds were made from in the last 7 days on any node, in their newest
  version. Each build in a shared builder, also the runner's, says at the end of its log (`QITS_IMAGE_BASE=`), and
  they are kept in the row `bases` of `release_image_pins`. (The builder's store does not name them: the base
  layers of a build with `--import-cache` have the texts of the image's history as their names there.) So nothing is known before the
  first build. When: in a
  builder that does not have them, and after this service published a new version of one. One at a time on a
  node, only while no build runs there and no clean-up is owed. A build that begins ends it within seconds
  and takes what is unpacked by then; it goes on afterwards. So does an exchange of the builder, as soon as it is due. It runs in the builder that is there, within
  its memory. The clean-up keeps these images, and one follows each that was unpacked, so that the version
  before it goes. One that fails is a line in the log and is tried again an
  hour later. The log says `a base image was unpacked ahead of time` with the image, how long it `took`, and
  how many `layers` that were (0: it was there, as after each restart of this service).
- **One per node:** the container's id is stored before it is asked for, and each request repeats it, so
  a lost answer, a crash or a second process of this service never makes a second one. What to do about a
  node is decided under one lock (`internal/pglock`).
- **Updates:** a new tools image or another start script is a new generation of the container, made when no
  build runs in it. After an hour without such a moment new builds go elsewhere until it is done. A builder
  that ended is exchanged at once, and another memory never waits for an exchange. The
  store is the container's own volume and stays.
- **The clean-up** follows each build and each change of the pins, beside the builds, in the process the
  builder's step daemon is connected to. It keeps what a running build or an open request uses, the
  images that qits-maintenance finds pinned (`/maintenance/api/pins` and `/pins/images`), and the latest
  build of each base image. While one of the two lists was never read it deletes nothing.
- **Disk:** no build starts with less than 20 GiB free on the store's disk. The step waits and says so.
- **Nothing in it ever runs as root.** It has `processSandbox`, with which a program that becomes user 0 of
  the container can take over the machine (nodes-control's contract, 14.9). So it runs as 1001 with every
  capability dropped but those that rootless BuildKit needs, and nobody may use `docker exec -u 0` in it,
  add a set-user-ID program to the tools image without looking at what it lets one do, or have
  anything run as root there. Some files of the image that root would run can be written by 1001:
  `/etc/ssl/qits`, which `qits-trust-init` writes at each start, and `/opt/corepack`, where steps put their
  pnpm; and `/usr/local/bin/qits-release-service`, `cyclonedx-gomod` and `sqlc` in tools images from
  before qits-5760. Whoever runs one of them as root there runs what a build could have put there.

## The files of releases on a node of nodes-control

`internal/releasefiles` gives a release that runs in a container from nodes-control (qits-5342) what a lease of
qits-system's runner has. While no node is on the list it asks nobody for anything.

- **The container** (`request.go`): the request's directory at `/workspace` and at `/work/<work key>`, its git store
  read-only, the objects of its repository in the node's git mirror, the node's Go cache, a directory in memory for Go,
  shared memory for browsers, swap (4 GiB, or as much as the largest step of the repository has memory), KVM, and the addresses of the node's mirror in place
  of the platform's registries. `TestRequestHasWhatALeaseHas` names every item: most are missed only by slowness.
- **The directories** are `/srv/qits/releases/<work key>` on the node, each with a row in `release_node_directory` from
  before it is made until it is deleted. So one whose node was away when its request ended is deleted when the node is back.
  It is first moved to `.purged`, so a request that comes back gets a new one at once.
  One whose request is not on the node any more, as `Prepare` can end after the request left, goes after 10 minutes.
  What fails is tried again after a minute, then after two and so on, up to an hour.
- **The node's mirror has to be run by its agent** (`qits nodes mirrors switch`). The runner of qits-system replaces the
  mirror without a look at containers of nodes-control, so with that one the node takes no release here.
- **The keeper** is a small standing container of each node (128 MB, root). It makes, moves and deletes the directories
  through its step daemon: Docker makes `/srv/qits/releases` for root, and a request's own BuildKit leaves files of other
  users. Its scripts (`scripts.go`) go through no link and can be cut off at any place.
- **A command in a standing container** (`command`) runs under a key of its own each time: a step daemon never runs a key
  twice, also not one that it was told to forget. `release_node_command` has the run that is under way, so that any
  process joins it; the row goes once its end was read. An ended run whose log is gone is run again. One that callers have
  waited for in vain for 15 minutes is stopped, and given up when that does not help. A request that waits for its directory
  for 3 minutes is a WARN in the log, and every 10 minutes after that.
- **The preparer** of each node has all directories and the whole git mirror. When the tools image or anything else in its
  request changes, no command starts there any more, and it is exchanged once none runs (qits-5451); a command starts again
  when the step daemon of the new container is connected. The keeper gets a new image first: nodes-control ends a container
  whose next image cannot be pulled, and the preparer waits for no pull that way.
- **The caches:** the pnpm store of an ended request becomes its repository's (`.pnpm/<prefix>`), without the files nobody
  uses, and the next request of the repository begins with links to it (qits-5495); a store that nobody handed on for a day
  goes. A request's directory is put together in `.making` and appears whole, with these links: the preparer takes the first
  step as soon as it is there, and a store that came after that step was lost (qits-5342). Linking gets 30 seconds at most. Of the Go cache, a day goes 3 hours after it ended, and compiled results that nobody used for 3 hours (qits-5474).
- **The node's image builder** is reached through a socket in the volume `qits-release-builder`, which such a container
  mounts read-only at `/builder`: it is on no network with the builder (also one that is requested while the builder is exchanged). All steps of all projects there see it, so it only
  leads to the builder's port with TLS (`internal/imagebuilder/socket.go`): who comes through it needs the certificate that
  each build gets, as on the network. It needs a tools image that has `/builder` and a binary with the command
  `builder-socket`. Without that command there is no socket, and a build in such a container says that the shared builder does not answer, after
  10 seconds, and uses its request's own.

## Release requests

- **A request** is `<short slug>-rr-<n>`, numbered from 1 per repository. The short slug is the
  githost's repository row field (`GET /githost/api/repository-records/{id}`). A repository with no
  short slug yet cannot open a request: 409 `NO_SHORT_SLUG`.
- **Its sources** are main and the branches put on it. A branch is on at most one open request.
- **Its participants** are the callers that opened it, joined it or put a branch on it. The platform
  also opens requests by itself, with nobody asking: qits-maintenance for a dependency bump (a create
  with `changes`) or a memory limit (`"automatic": true`, which only `qits:system` may send). Such a
  participant is automatic, until it asks for the request itself. The request reads
  `automatic: true` while every participant is (qits-5142): one person or branch that joins later
  makes it false. A participant keeps its mark when its branch moves to another request. The role
  alone never marks one, since the platform also opens requests for somebody.
- **An agent's id** (qits-5274) is stored and answered beside each name of who acted on a request:
  `addedByAgentId`, `movedByAgentId`, `approvedByAgentId`, `approverAgentId`, `actorAgentId`,
  `deployHoldByAgentId`, and a thread's `startedByAgentId`, `resolvedByAgentId` and `authorAgentId`.
  It is the UUID in the claim `agent_id` of the caller's token, else in `agent`; null for a person, a
  service or a token without one. It is for display and links only: no rule reads it.
  `participantDetails` lists the participants with their ids, an agent with several tokens once;
  `participants` stays the plain names. Moved and carried over rows keep their ids. Old rows have
  none, until the same name acts on the request again.
- **The fold** is `rel/<qualified id>/fold`. The githost makes it with its merge API
  (`POST /githost/api/repositories/{id}/merges`, `rebuild: true`): main first, then the branches in
  the order they joined.
- **The feature freeze.** A branch that names a work item (`ticket/qits-12`) counts. Once the
  active request holds as many counted branches as the threshold, it is frozen, and a new branch
  goes into the one request queued behind it. The threshold is `feature_freeze` in the repository's
  `.config/qits/release-requests.yml`, else `release_requests.feature_freeze` in the project
  wrapper's `.config/qits/project.yml`, else 3. 0 turns the freeze off. A join that names a frozen
  request is admitted.
- **The queue moves on every conclusion.** The active request holds the slot while it is open
  (`REJECTED` and `FAILED` included). The write that takes it out of the open states (`RELEASED`,
  `FINALIZED`, `OBSOLETE`, `WITHDRAWN`) promotes the request queued behind it to `PENDING` in the
  same transaction. A queue left waiting on a request that is no longer open is promoted by the
  folder's round (at start-up and every interval), and before a new branch is placed, so no newer
  request opens past it.

### States

| State | Meaning |
|---|---|
| `QUEUED` | Waits behind a frozen request. It folds nothing. |
| `PENDING` | Open; its sources changed and no fold has landed since. |
| `FOLDED` | The fold landed; `mergedSha` is its commit. |
| `CONFLICTED` | The sources do not fold; `detail` and `conflict` name the source and paths. |
| `SOURCE_MISSING` | A source is not in the githost; `detail` names it. Its push folds again. |
| `REJECTED` | A gate failed on the fold: an automation, the build, or a decline. A new fold reads the gates again. |
| `READY` | Every gate passed on the fold. It waits for the release (qits-3379). |
| `WITHDRAWN` | Ended. The request queued behind it becomes active, as on `RELEASED`. |

**Refs of an ended request.** When a request ends, this service deletes its refs on the githost:
`rel/<qualified id>/fold` and `rel/<qualified id>/auto/<kind>` for every kind it decided
(`DELETE /githost/api/repositories/{id}/branches/{name}`, `qits:system`, not blocked while the
githost follows Java). A ref that is not there counts as deleted. The folder's loop sweeps the ended
requests every `QITS_RELEASE_FOLD_INTERVAL`; a githost that did not delete is asked again, each
wait twice the last (30 seconds up to an hour). Requests that ended before the sweep existed are
swept too.

Open, join, move and withdraw change the sources and owe the request a fold. So does a push to a
source (main included) or its deletion: the listener `release-branch-moves` hears the githost's
`SCMPublishCommit` and `SCMDeleteBranch`. A deleted source leaves its requests; a request left with
main alone is withdrawn. The commit a deleted branch stood at is recorded on its row in
`…/branch-deliveries` as `deletedCommit` until the branch is pushed again (qits-5789). When the githost keeps the last commit of the deleted branch
(`GET /githost/api/repositories/{id}/contains`), the branch was given up: its row in
`…/branch-deliveries` names that commit as `givenUpCommit` until the branch is pushed again
(qits-5458). The step stays, since qits-projects and the waits decide by it. Pushes to `rel/…` and to the Java flow's `release/…` are ignored. The
folder folds what is owed at once, and again every `QITS_RELEASE_FOLD_INTERVAL` while the githost
cannot be reached.

A retired repository's requests end (qits-4157): on its first round and every five minutes after,
the folder asks the githost about each repository holding a request that has not ended (an open
one or a RELEASED one), and when the repository is deleted from its project (404) or archived it
withdraws every such request, naming the retirement, and supersedes its live releases. Their
containers, leases and volumes then go as for any ended request. A repository the githost does not
answer for is asked again later.

A renamed repository's stored name follows (qits-5157) on all its requests, branch deliveries and
test failures, found by the repository's id. The listener `release-repository-renames` hears
`RepositoryRenamed`, which the githost also sends for an archive and an unarchive, and stores the
name the githost has at that moment. Beside the retirements, on the first round and every five
minutes, the folder compares every stored name with the githost's, one read per project, and
corrects what differs. A deleted repository keeps its last name. Texts already written and events
already sent keep the name of their time. A step takes the address with the name of when it starts:
the githost answers the old name no more, so a step that still has to fetch by it when the rename
comes fails, and has to be rerun (`qits release-request rerun-step`).

### Events

`ReleaseRequestStateChanged` (each state move), `ReleaseRequestChanged` (a new fold commit, with
`preRun: PENDING`; again with `preRun: DONE` once the gates before the build let it start),
`ReleaseRequestSourceMoved` and `ApprovalRequirementChanged` (each approval requirement of a fold,
once per state: `OPEN`, `SATISFIED`, `DECLINED`, and `VOID` when the fold moved on): the Java names
and fields, with the new ids. The review threads add `ReleaseRequestThreadCommented` and
`ReleaseRequestThreadResolved`, which are new (see "Review threads"). The signing key adds
`SigningKeyCreated` and `SigningKeyExported`, new too (see "The signing key").

Each event declares how long qits-events keeps it (qits-5391, the table in `internal/events`):
`ReleaseRequestStateChanged` and `SoftwareRelease` for good; `ReleaseRequestStepChanged`,
`ReleaseRequestPhaseEnded` and `ReleaseRequestAutomationChanged` 10 days; every other one 30 days.

**What is an event (qits-5566):** something happened that another part or a person acts on. Progress,
measurements and settings are none: they are read from the service that has them. So the request's
volume and worktrees are not told (`ReleaseRequestCheckoutChanged` is gone; `GET …/checkout` reads
them), an automation is told when it ended, not while it waits or runs, and a step when it failed, or as
`build and test` when it succeeded. Everything between is on "The live API".

`allowedEvents` in `internal/checkout` holds every name and state that may go out; a test fails on a
new one.

`ReleaseRequestPhaseEnded` (qits-5566) is the end of a build or a publish: one event per worktree,
`generation` and `phase` (`build`, `publish`), once the phase's last step ended, with `state`
`SUCCEEDED` or `FAILED`. A retried step ends nothing; a build that failed ends with its report step,
which runs after the failure; a phase that was superseded, or never began because an earlier one
failed, is not told; a rerun makes a new generation with its own end. Nothing stores that it was
sent: its id and its content come from the stored steps, so a second sending (a restart, the other
replica) is the same event, which qits-events keeps once. A pass looks once a minute for ends of the
last 15 minutes this process did not send; a service that is away for longer leaves those out.

`ReleaseRequestStalled` is new too (qits-4035): it goes out once when a request has stood in one
state on one fold past that state's threshold, so the delivery desk can be told. PENDING and FOLDED
stall after `QITS_RELEASE_STALL_PENDING` (default `2h`), READY after `QITS_RELEASE_STALL_READY`
(default `1h`), RELEASED without a deploy hold after `QITS_RELEASE_STALL_RELEASED` (default `1h`);
`0` turns that check off. No other state stalls. The clock is `state_since`, which a state move or
a new fold commit restarts and a detail-only change leaves alone; the pass that runs with the
folder claims a stay by setting `stalled_at` in one statement, so one stay is announced once across
passes and replicas, and the next state move clears it. The payload carries the request's qualified
id, its project and repository, `backingBranch`, `branches`, `state`, `mergedSha`, `detail` (for
RELEASED, the newest release's detail, else its publish or deploy detail), `version`, `since` and
`stalledAt`. All go out through `internal/events` under their bare names.

An event names a thing by its readable id (qits-4876); the payloads and their fields are the structs
of `internal/events`:

| Thing | Field | Instead of |
|---|---|---|
| project | `projectSlug` | `projectId` |
| release request | `releaseRequestQualifiedId` (`qualifiedId` in `BranchDeliveryChanged`; `fromQualifiedId`, `toQualifiedId` in `ReleaseRequestSourceMoved`) | `releaseRequestId`, `requestId`, `fromRequestId`, `toRequestId` |
| repository | `repoName` (`repository` in `BranchDeliveryChanged`, `repositoryName` in `SCMRelease`) | `repoId` |
| target | `targetName` | `targetId` |

In `SCMRelease`, `SoftwareRelease` and `ApprovalRequirementChanged` `projectId` is itself the slug.
The fields qits-4876 added are absent in older events, and left out, never sent empty, when the
service does not know the value. `repoName` is the name the request was opened under; `targetName` is
the name as the step pass last read it from qits-system (about a minute old at most, and absent for a
target it has not read yet).

The technical ids are gone (qits-4928); an older event still has them:

| Event | Without |
|---|---|
| `ReleaseRequestStateChanged` | `releaseRequestId`, `repoId`, `projectId` |
| `ReleaseRequestChanged` | `releaseRequestId`; `repoId`, `projectId` beside the name |
| `ReleaseRequestSourceMoved` | `fromRequestId`, `toRequestId`, `repoId`, `projectId` |
| `ReleaseRequestStalled` | `releaseRequestId`, `repoId`, `projectId` |
| `ReleaseRequestThreadResolved` | `requestId`, `repoId`, `projectId` |
| `ApprovalRequirementChanged` | `releaseRequestId`, `repoId` |
| `ReleaseRequestStepChanged` | `releaseRequestId`, `repoId`, `targetId`, `projectId` beside the readable ids |
| `ReleaseRequestAutomationChanged` | `releaseRequestId` beside the qualified id |
| `SCMRelease` | `releaseRequestId`, `repository` |
| `SoftwareRelease` | `repository`, which was `repoId` again; `repoId` stays |
| `BranchDeliveryChanged` | `requestId`, `previousRequestId`, `repoId`, `projectId` |
| `ReleaseRequestThreadCommented` | `requestId`, `repoId`, `projectId` |

Every repository has a name in the githost, so only a request from before that can lack one.
`BranchDeliveryChanged` (`repository`) and `ReleaseRequestThreadCommented` (`repoName`) then have the
repository's id for a name. The others leave the name out: qits-maintenance and qits-artifacts would
store the id as a name. `ReleaseRequestChanged` and `ReleaseRequestStepChanged` send `repoId` then, by
which the web app's pages of a repository know that the event may be about it.

A project's slug is missing only when the githost knew none as the request opened. The events without
`projectId` then send it, with the project's id, so that an event always names its project; their
readers take `projectId` where `projectSlug` is missing. qits-events finds a project's events by either
(`?attr=projectid=`, qits-5439); the web app's event lists and `qits checkout-daemon` ask that way.

`ReleaseRequestStepChanged` and `ReleaseRequestAutomationChanged` send `releaseRequestId` when the request
could not be read as the event was written, and a step's event `targetId` while the target's name is not
known. The web app takes such an event as one that may be about any request, or any target.

### The live API

`GET /release/api/live` (qits-5566, `internal/feed`) tells an open page what changes, as server-sent
events; qits-events carries what others act on, this carries the rest and keeps nothing. The hub is
`live` of qits-integrations-golib, whose package documentation has the wire format.

- **`?request=<qualified id>`**: the rows of the request, then `ready`, then each row that changes or
  goes: `request`, `step`, `automation`, `worktree`, `volume`, as `GET …/{requestId}`, `…/steps`,
  `…/automations` and `…/checkout` answer them.
- **`?project=<slug>`**, repeatable, or no parameter for every project (qits-5892): at most once a second
  the qualified ids (`requests`) of what changed, and of the requests whose place in the queue moved.
  `GET /release/api/release-requests/places` with the same `project` parameters reads those places. One
  connection follows them all, and the places are those of the one queue of the chosen projects.
- **A write waits for nothing.** It only says that something was written (`OnChange`), which does
  nothing while no stream is open. One goroutine then looks, at most once a second however many writes
  there were: one statement compares a print of each watched request with the last one (about 5 ms
  for 60 open requests among 8,000; it takes in a row's `xmin`, so it needs no `updated_at`), and one
  per project, or set of projects, that is followed reads the queue. A followed request with another print is read again, about 30
  statements, as opening its page does; nothing else is read. A followed open request is also
  read every 30 seconds, for what qits-system and qits-deployments say of it.
- **Two instances** run during a deployment: every 5 seconds the look comes by itself, while somebody
  is connected, and finds what the other one wrote.
- The streams end with SIGTERM, so a deployment waits for no open page; and with the caller's token.
- The leases have no frames of their own: the page shows of them the node, the memory and what is waited
  for, and has those from the request's `placement` and the steps.

## The standing checkout

`internal/checkout` (feature qits-3376). A pass runs on a ticker (`QITS_RELEASE_STEP_INTERVAL`), and at
once on every request change, on the end of a step's command, and on a change of a lease that lets a step
go on: its state, its exit, or its memory limit once that is applied. Two sources tell the leases, and each
only wakes the loops, which read from qits-system what is so; a state told twice, late or by both changes
nothing:

- **qits-system's live stream** (`GET /system/api/live`, qits-5566, `internal/events/leases.go`): every
  state. Each connect wakes the loops too, for what ended meanwhile.
- **`TargetLeaseChanged`** on qits-events (`internal/events/stream.go`), for the outcomes.

Without either (an older qits-system, a lost connection) the ticker does it. During a deployment both
processes hear every state, and an advisory lock lets one pass run at a time: a pass that finds it taken is
made again 200 ms later, and a step the other process holds is asked again and started in the same pass
(qits-5591).

What a pass does:

1. **Volume.** Every open request is owed a volume: qits-system holds it under the work key
   `rel-<qualified id>`. A failed hold is asked again with backoff. When the request ends, its live
   steps end, then every lease of this service on the work key, whatever its owner ref and state
   (the request container's too, EXITED and FAILED ones too, qits-3998), and the volume is let go;
   a volume still in use is asked again, with backoff, and is a warning in the log only from the
   fifth try on, after minutes (qits-4808). A `REJECTED` request with no live step and every
   worktree done lets its volume go the same way, its worktrees keeping their verdicts; a push, a
   rerun or an approval owes it a new volume.
   A held volume is asked again every 30 s whether qits-system still holds it, and at once when a
   step's lease or command is lost. A volume lost with its node (qits-system answers
   `WORK_VOLUME_LOST` once the node is offline past its grace, qits-3962) is held anew: it is
   purged, held again (on an online node), and every worktree that is not done moves again at its
   commit, so its steps run again from the first in the new volume. The loss counts as no attempt
   of a step. A step that only fills the volume (a dependency fetch) is skipped only
   when it succeeded since the volume was held. What outlives the volume is not done twice: a
   publish step that succeeded at the commit in an earlier move is skipped with that run's record,
   and an image built and pushed in an earlier move is taken as built (an export build, which
   writes onto the volume, builds again).
   qits-system's answers name a node by its name (qits-4940); this service stores the node's id,
   which a rename does not change, and finds it in `GET /targets`. An answer whose node has no name
   there (a node that is gone or just renamed, or names qits-system cannot read) says nothing: a new
   volume stays `COMMISSIONING` and its hold is asked again, which answers the same volume; a held
   one is left where it is, and is held anew only after two answers that name another node; the
   nodes' room counts as not read; and a step waits for the preparer.
   A request that waits on a full node moves to a node with room the same way (qits-3964,
   `internal/checkout/moves.go`): when no step of it runs and one has waited a minute for release
   memory or a builder on its node, while another node can take that step now by qits-system's
   own count (`GET /targets/capacity`), its volume is held anew on that node
   (`PUT /work-volumes/{key}?targetId=`). A move by itself throws no work away (qits-3997): a
   request with a step of the repository's that passed at its commit (its build, its tests) stays
   and finishes where it is. The platform's steps it runs again (the checkout, its checks) are the
   move's cost: the step must have waited a minute (what a move itself takes) plus what they took,
   and plus the longest preparation of a done worktree on this volume, which goes with it
   (qits-4373); and the node must have room for the largest of them too. The wait is timed per step.
   A request whose next step cannot start because its node is in maintenance or quarantined moves
   the same way (qits-5200), and there passed work is weighed: the move costs a minute, the
   preparation as above, and the time the repository's passed steps took that it runs again. When
   the window ends later than that, the request moves at once; when it ends sooner, it stays. A
   build that took ten minutes stays through eight more minutes of maintenance and moves in a
   window of twelve hours. An end nobody knows (a window until cleared, a quarantine) may come any
   moment: the request moves once it waited as long as the move costs. A node that is only offline
   moves nothing: its runner is back within seconds of a deploy of qits-system, and past
   qits-system's grace the volume is lost and held anew (above).
   A request moves by itself at most once in five minutes;
   a burst of waiting requests spreads over the nodes with room. A move goes only to a node that
   takes one more request (qits-4022): qits-system's `releaseMemory.requestsFree` (`GET /targets`),
   the check a new request is placed by, less the moves on their way there; a node gets no more
   requests than it builds at once, however much memory it has free. qits-system holds to that
   bound too: a hold that names a full node is refused, and the request is held without a node, so
   it waits unprovisioned in the one queue at its place (priority, then when it opened) and the
   next free place anywhere takes it. A move keeps its node until its volume is held there
   (qits-4373): the old volume must be purged first, so while it ends and is purged (asked again
   every 5 seconds) no request that names no node is given the place, and the move does not wait
   behind the queue. The place is kept for 5 minutes from the move's start; a purge that takes longer
   is logged once and asked after every 30 seconds. A node that is full, or whose CPUs are busy, when
   the volume can be held is asked for a minute and a half before the request is held without a
   node; one that is offline, quarantined, in maintenance or gone is dropped at once. A move that still
   waits for its step to end keeps no place. A request lost with its node is placed the same way. A
   request whose container ended (an approval not given, the idle cap) counts on no node; when it
   resumes (a new fold, an approval) and its node is full again, qits-system refuses its container there (409
   `RELEASE_TARGET_UNAVAILABLE`, qits-4037). It runs nothing there, not its checkout either: it
   moves to a node with a free place. With none it does not begin to move (qits-4373): it keeps its
   volume, and what is prepared there, and waits at its place in the queue for the first place, on
   its own node or another that reports what it requires; requests behind it in the queue do not
   take that place, unless it passed one up for 5 minutes. A request that waits without a volume for
   a node that reports what it requires (`requires: [kvm]`) holds up only the requests behind it that
   can run nowhere else (qits-4378): the others go to a free place on another node, and none is
   given a place on a node the first one waits for. A resuming request takes no place kept for
   a move or for one that waits ahead of it either. `moves.go` lists who may take a place, in which
   order. A node's bound can fall after its requests were placed, as the requests'
   estimate rises (qits-4049): while qits-system counts more requests on a node
   (`releaseMemory.provisioned`) than it runs at once (`requestsAtOnce`), the requests over the
   bound that run no step leave it, the ones the queue ranks last first, the same way, even with
   work that passed. A step that runs is never stopped: while every request on it runs one, none
   moves.
   `POST .../{requestId}/relocate` (`qits release-request relocate`, the request page's Move
   button) moves it on command, to a named node or the one with the most room and a free place; it
   is refused while a step runs, unless `force`, which makes the move once that step ended and
   starts no other step before. A named node that takes no more requests refuses it too (409
   `NO_ROOM`), unless `force`, which moves it there past that bound (`&force=true` on the hold); force
   with a node named is for a person's own sign-in or an admin agent (403 for an ordinary agent, the desk or a service).
2. **Worktrees.** On a new fold, the fold's worktree (`/workspace/fold`) moves to the fold commit,
   an automation's (`/workspace/auto/<kind>-<hash>`) only when the kind is owed a run. A
   source branch has no worktree: a fault of its lockfiles or migrations fails the same check on the
   fold. One that a version before qits-5504 made is `LEFT` on the next pass, and its steps end. The
   fold's worktree is `LENT` while its release runs in its directory (qits-4251): it stays there
   until a new fold before the tag takes it back.
3. **Plan.** Each move's checkout and dependency steps come from the repository's
   `.config/qits/release.yml` and `release-steps.yml` at that commit; the fold's worktree also
   gets the build steps (below). A fold has one pipeline (`release_pipeline`, unique on request and
   fold commit; qits-4251): every move of a worktree of that fold, the release's, a replan's and one
   on a new volume included, appends its jobs to it.
4. **Steps.** Each checkout and dependency step is one RELEASE lease of 0 MB. A worktree runs one step at a time, in order;
   worktrees run at the same time. A newer move supersedes queued steps and ends a running dependency
   step; a running checkout step finishes. A dependency step whose key files did not change since
   its last good run is skipped. The archetype's and the repository's dependency steps run again
   while they fail for a cause that may pass — a 401, 408, 429 or 5xx, a cut or refused connection,
   a name that did not resolve (`dsl.TransientCause`) — waiting 5 s, doubling to 60 s, for 300 s in
   all, and then fail with a last line naming the cause (qits-3987). A lease that ends without a verdict runs again, three times at most.
   Every lease is ended as soon as its result is read; a lease the pass could not end, or one
   left by a crash, is ended by a sweep (at most 20 a pass) that ends only leases of this service
   whose owner ref names a step run of its database on that run's volume. Two limits hold, from
   times the database keeps: a lease GRANTED on a target that does not start within
   `QITS_RELEASE_STEP_START_TIMEOUT` is ended and asked for again, twice at most, then the step
   fails; a step that runs longer than its timeout and a minute fails, and its lease is ended. A
   QUEUED lease (waiting for a target or its memory) has no limit, but a step token lives only as
   long as its step may need it (30 minutes of queue, the start limits, the timeout and a minute): a
   lease queued past that is asked for again with a new token, which counts as no failure.
   Every step reads its dependencies through its node's mirror (qits-3986): the runner puts the
   node's addresses in each command and holds a command back while the node's mirror is on but not
   routed yet, and such a wait never holds the volume anew.
5. **Tokens.** Only the platform's checkout step and its `fetch deployed pacts` step (pact
   providers) get a token: their own, commissioned at qits-idp and deleted when the lease ends.
   `docs/release-dsl.md` says what it can do and how each step keeps it away from repository code.
   A release image's build and push get one too: each starts only while its build still holds that
   token, and an ask made again finds the running one and keeps its token (qits-4733).

Nothing here pushes, tags, merges or publishes. Every step that ends with an exit code, runs
past its time limit or is cancelled by a person keeps its log (`release_step_log`, qits-4008), redacted, read from qits-system
before its lease or step ends: whole up
to 8 MiB, past that its head, its error lines and its end, a line marking each cut. A failed step
also keeps what its summary and failure are read from (`log_tail`). `GET …/steps/{stepRunId}/log`
pages the live log while the container lives and the kept one after (`stored:<offset>`); with
`wait` (1 to 20 s) it holds an empty page of a live step until the step writes lines, so a reader
follows the log by asking again. A log is never cut inside a word (letters,
digits, `.`, `_`, `-` without a break) and is redacted before anything else cuts it, live and stored
(`tool.Pages`, qits-5633): a live page ends before its last word, and `next` is there, so no two pages show a
bearer in parts (qits-5606), and that word shows once something follows it or the step ends. A page asked
from inside a word starts behind the word. A word of 256 KiB or more reads `<redacted>`, a bearer or not.
The step daemon does the same for the
secrets the step was given (qits-5628). The `publish artifacts` step answers the running image build's log
while it waits for it (`image:<command>:<offset>`, qits-5234), and once it ended the kept logs of its
image builds (`release_image_build_log`, about 1 MiB each, 14 days, 512 MiB in all) before its own. A step that took a secret has its log withheld by its step daemon for
good once that daemon restarted (`target.ErrLogWithheld`, qits-4763): once it ended, the kept log
is answered though the container lives; while it runs, a 503 says it is withheld, and with none kept
the answer is 410 `LOG_GONE`. A step that ends while its log is withheld keeps a note that says so.
The container is asked first, since it can have more than what was kept. When it cannot be asked (its step
daemon is not connected, as during a rollout), an ended step answers its kept log too (qits-5602); a step
that still runs, or one with none kept, answers a 503 that says to ask again.
A log that cannot be read when the step ended (its step daemon is away) is read again on the next passes,
the lease held: for 2 minutes at most, or 10 for a passed step whose summary the release needs. A passed
step waits for its log too, though its verdict needs none (qits-5578). After that it passes all the same,
except where the lost summary decides: the platform's deployed pacts, stage and automation publish steps
run again, and for `publish artifacts` qits-artifacts is asked what it holds (qits-5285). The detail of a
step that passed so says that its log could not be read and why. If nothing of the log was read, the log
that `GET …/log` answers says it too, also for a step that was cancelled or ran past its time limit: the
note is in `log_tail`, never in `release_step_log`.
A step run keeps one log, and `release_step_log.attempt` says of which attempt (`V0075`, qits-5622; null
for an older row, which is answered as it is). A later attempt's log replaces it once it was read. When it
was not, or that attempt ended before it ran, the ended step answers the earlier log between two lines of
`qits-release:` that name its attempt and say that the last one's was not kept, then the note why, or that
the step's detail says how the attempt ended. `log_tail` and `failures` are of the last attempt alone: a new
attempt clears them, and a failure's excerpt never quotes the note but the step's detail.

**The tests of a running step** (qits-5228, `internal/testcount`, `internal/checkout/testcounts.go`).
`tests` on a step, and on a request's `placement` for its running step, says how many tests ran and
failed so far, the first 20 failed names, and how many are expected. Null while none is counted.

- **From the log.** Every 10 seconds `RunTestCounts` reads what is new in the log of each running step
  of the build and of an automation: vitest's line per finished file, and lines starting with
  `qits-release-tests: `, which the archetypes' `count-go-tests.sh` prints from gotestsum's JSON file.
  Another runner's tests (Maven, Gradle, `go test` alone) are not counted. The position is kept in
  memory: a service that starts reads the log from its start once, and the count comes out the same.
- **The store.** `release_step_run.tests` (`V0067`), written only when the count changed, and once more
  from the whole log when the step ends; it stays there, for a failed or cancelled step too. A new
  attempt starts without one. No event tells a new count.
- **`expected` is a guess:** what the last good run of the same step counted; for a build step
  without one the tests of the last green report (`release_report_totals`); else null.
- The `qits-release-tests:` lines are for the service: the running step's log shows them, the kept one
  does not.
- It is information only: no verdict, gate or wait reads it.

A step goes out as `ReleaseRequestStepChanged`, under the same prefix, in two cases (qits-5566): any step
that `FAILED`, a cancelled one too, and `build and test` when it `SUCCEEDED`. The success of another step is
told by the end of its phase (`ReleaseRequestPhaseEnded`, for `build` and `publish`). `QUEUED`, `LEASED`,
`STARTING`, `RUNNING`, `ENDING`, `SKIPPED`, `SUPERSEDED` and `OWED` are no events: "The live API" tells
every change, and `GET …/steps` reads them. The publish step of an automation whose fold moved before it
started ends `SUPERSEDED`, not `FAILED` (qits-5603). An automation that ended (qits-3378: `FRESH`, `COMMITTED` or
`FAILED`) goes out as `ReleaseRequestAutomationChanged`: the request, the automation's id, its kind, its
fold, its state, its redacted detail and its commit. No event tells a kind that does not apply, is owed a
run, runs, waits, is superseded, or carries over from the fold before; the live API and the request's
automations do. The events pact holds no name: qits-events' golden masters
replay the library's own pact event, and a publish is the same call for every name. `GET …/{requestId}/checkout` and `GET …/{requestId}/steps` read them, with the request reads'
roles.

## Builds, gates and approval

`internal/checkout` and `internal/requests` (feature qits-3377).

- **The build.** The fold's worktree runs the build phase after its dependency steps, on the same
  volume. Each build step is a RELEASE lease that asks the memory the step declares, in MB of
  qits-system's release pool. A lease qits-system queues is waited for: a build waits for memory,
  not for a slot, and builds of different requests run side by side as far as the pool allows.
- **No token in a build step.** A build step runs the repository's code and gets no token and no
  credential. A step that builds images through BuildKit needs both, so it is OWED, not run
  (`docs/release-dsl.md` says what it needs).
- **The checks that read the worktree** run as 0-MB platform steps with no token: this service's
  binary in the image `QITS_RELEASE_TOOLS_IMAGE`, one command each. The lockfile origin check
  (`qits-release-service check-lockfile-origins`) runs before any build step; the consistency check
  (`check-application-consistency`, qits-ci's `CiReleaseConsistency`; since qits-5197 it also
  refuses a public claim of `public[.<variant>].yml` or an https endpoint of
  `endpoints[.<variant>].yml` that does not say `access: key` or `access: open`, an open one with its
  reason in a comment beside it; ports are not checked, and the deployer still reads a missing line
  in old tags as open) and the pact parity check
  (`check-pact-parity`, qits-ci's `CiPactParity`) start the build phase. These two run in the
  target's preparer (qits-4252), where no process the repository's dependency steps left running can
  write their log or exit code; `submit reports`, `check golden-master coverage`
  (`check-golden-master-coverage`, a report and never a gate) and the `check <kind>` steps run in the
  request's container. The parity check's
  counterpart is another repository: this service reads its pacts through the githost and hands
  them to the step as JSON in `QITS_PACT_COUNTERPART`. Without the image the fold fails at the
  first of them. The parity check no longer refuses a fold for drift between the two mirrors
  (qits-3721): it tells the drift and passes, and refuses only the fold's own defects (an unknown
  mirror framework, a pact of the fold it cannot read whole); the report below is where drift shows,
  and it is stricter than the old gate, which counted an operation the counterpart's open request
  makes as offered. Whatever its verdict, the parity check also prints its **report** (qits-3721,
  `internal/parity/report.go`): one `qits-release-parity-entry:` line per operation one mirror
  makes and the other does not (provider, operationId, which side makes it, its pact file, and
  `unmatched`, or `ignored` with the exclusion's reason from the side that lacks it), then a
  `qits-release-parity:` line counting them. The counterpart is read at its newest release. The
  step prints it only once `QITS_RELEASE_TOOLS_IMAGE` carries a qits-release that writes it.
  This service stores it with the fold and gives each entry its `introduction`: the commit that
  added the interaction to the pact file of the side that makes it, with the tickets its subject
  names (the githost's `findIntroductions`, one read per pact file within 20 seconds: the
  request's own file at the fold, the counterpart's at the release the check read). An entry the
  githost cannot trace is stored without one.
  Before it stores the report it counts what the qits CLI makes without a pact (qits-4477,
  `internal/parity/commands.go`): an entry the CLI lacks is dropped when the operation has a valid
  `x-qits-action` in `docs/openapi.yml` at its service's newest release, or when a hand-written
  command of the CLI's `docs/commands.md` calls it. `x-qits-no-action: <reason>` on the operation
  makes the entry `ignored` with that reason, and needs no exclusion in the CLI's `release.yml`. A
  spec that cannot be read leaves its entries as they are. The step's own log compares pacts alone.
- **Parity actions** (qits-3721, `internal/requests/parityactions.go`). An entry of the project's
  parity (provider, operationId, madeBy) can be acted on from the parity view, once per entry and
  kind (`release_parity_action`): a second call answers the first one's action, and a call while
  one is pending is refused for two minutes.
  - `POST …/parity/tickets` with `kind` `add` or `remove` files a qits-4976 through qits-projects
    (`createWork`, the service's own bearer). `add` asks for the operation in the app that lacks it,
    `remove` for it to be dropped from the app that makes it. Its description names the commit and
    ticket that introduced the interaction. Every person and agent may file one.
  - `POST …/parity/ignores` is for `qits:admin` and `qits:admin-agent` only. It writes the exclusion, with its reason,
    into `contracts.mirror.excluded` of the `.config/qits/release.yml` of the app that **lacks**
    the operation, which is where the check reads it. The line is inserted as text, sorted among
    its siblings (`parity.AddExclusion`), and the file is read back, so it must differ by that one
    exclusion. The commit goes through the githost (`commitFiles`) on the new branch
    `maintenance/automations/parity-ignore/<provider>/<operationId>`, off that app's main. No push
    may move that namespace (the githost's push hook admits only a bump run's exact ref there);
    the commits door, a `qits:system` route, checks no push scope, so only this service writes it. Its
    subject is `chore(<ticket that introduced it>): …`, or `chore(platform): …` when that commit
    names no ticket. The branch then goes on the app's release request through `Open`.
  - Both writes hold a bound caller (an agent, a desk that is not the platform's) to its own project before the body is
    read: the path's project, by id or slug, must be the token's, or the answer is 403. An agent
    without a `project` claim is refused in every project.
  - Whether an entry is ignored is the lacking app's to say. So the project's parity takes an
    entry's status from that app's own newest released report when the report names the entry. An
    ignore reads ignored once its request releases.
- **The report step** (`submit reports`) collects in a step too (`collect-reports`), in the
  request's container and not in the preparer (qits-4365): it parses the large files the build
  wrote, and a wait for the preparer would delay every green verdict. It prints the
  summary, which this service records on the step run, and uploads the full report (below).
  It also prints the names of the tests that passed (`qits-release-passed:` lines, gzipped), and
  this service keeps when each first passed: the history for flaky tests.
- **The full report** (qits-5225, `internal/reports`, `internal/checkout/reports.go`): every test
  with its message, stack trace and output, coverage by file, pacts and verifications.
  - **The door.** The step sends it to `PUT /release/api/step-report`. The step has no token, since
    the repository's code runs in its container. It sends its own nonce (`Qits-Step-Nonce`), and the
    door takes only that of a `submit reports` step that runs now and belongs to the newest move of
    its worktree. Everything else gets one same 403. The request and the commit come from the step's
    row, never from the body. Code in that container can find the nonce, and so can a reader of the
    step's live log. It lets them replace this one request's report while the step runs, no more than
    a false JUnit file does.
  - **The limits.** 16 MiB, compressed and uncompressed; 50000 tests; 2 MiB for coverage and for each
    other part beside the tests; 64 KiB of output, 16 KiB of message and 16 KiB of stack trace for a
    test. The service redacts every text as it redacts a step log, and cuts it again.
  - **The store.** One report for each request (`release_report`, `release_report_test`): a new one
    replaces it. Its `sha` is the commit it was made from. It is outdated when that is not the
    request's current commit; nothing else decides that.
  - **Pruning.** The tests and the payload of an ended request's report go 14 days after its upload.
    Past 2 GiB in all the oldest go first, those of open requests last. The row keeps its numbers. The
    report goes with its request.
  - **What a request is compared with** (qits-5227): the numbers of the last version released before
    it that has a report, by the rule of the parity reports, never its own nor a later one. They are
    read from that release's own report, whose numbers outlive the pruning.
  - **Numbers that stay** (`release_report_totals`): for each repository those of the last green build
    and of the newest released version, with the tests per suite. A version counts as released when a
    real release of the report's commit was tagged (`release_release.tagged_at`), as for the parity
    reports. A release without a stored report leaves the older version's numbers, which name it.
  - **The reads** (`internal/requests/testreport.go`), under `…/{requestId}/test-report`: the report
    with its numbers and those to compare it with; `/tests`, all of them without their long texts,
    not paged (7000 tests are about 2 MB of JSON); `/tests/{position}`, one with its texts; and
    `/details`, the coverage and the contracts. A request that never had a report answers `report`
    null, and a pruned one names its `prunedAt`. A position counts in one report only, so the read of
    one test names the report by its `stepRunId`, and is a 409 once a newer one took its place.
  - **The changed lines no test ran** (qits-5227, `internal/requests/changedcoverage.go`),
    `/changed-coverage`: the report's uncovered lines that its commit added or changed. It is worked out
    at each read and stored nowhere; no gate reads it. The report's own commit is compared with main as
    that fold took it, so an outdated report stays right about its commit. Where an earlier fold names no
    commit for main, main is where the last release merged before that fold left it. The patches of at
    most 300 files are read, 6 at a time, for 10 seconds; a file left out is named with the reason. A
    githost that does not answer is a 503. A Java build has no measured line (`NO_COVERAGE`), as JaCoCo's
    file is not read.
- **Why a step failed** (qits-4026, `internal/failures`). A failed step's detail, and `failures` beside
  it, name the failed tests and compiler errors read from its log.
  - **The checks before go-service's tests** (qits-5543): `build and test` runs every check and test
    though one is red. The detail names a red `sqlc diff`, `sqlc vet` or `openapigen check` with its own
    message, beside failed tests too; such a step does not run again for flaky tests. What tells that a
    check was red is the script's own sentence, or `go run`'s exit status. A new check in that script
    needs its reader in `internal/failures/checks.go`.
  - **Of a Go test the failed assertion** (qits-5594, `internal/failures/goerrors.go`). `t.Log` and
    `t.Errorf` lines look the same in gotestsum's text, but `go test -json` marks the latter from Go 1.27
    on. After gotestsum, the Go archetypes' `print-go-errors.sh` prints the marked events, each behind
    `qits-release-go-error: `: at most 10 lines of one test and 64 KiB of one module. go test splits a line
    of more than about 1 KiB into several events; the script prints them as one, so that a token in it is
    whole when the log is redacted, and cuts a line at 4 KiB, not inside a token. It never changes the
    step's exit code.
    With parallel tests, `go test` marks only the first line of a message reliably, with `error`: lines
    of other tests get `error-continue`, and lines of the message come without it (qits-5630). So the
    script and the service tell the further lines by their indent: one of 8 spaces belongs to the open
    message, and the script prints it even without a mark; any other is left out. A message ends in the
    last marked event before an event of its package without a mark. When another test's assertion hides
    that, it ends at the test's next `t.Log` line, told by its call site (`    x_test.go:12: `), also
    behind output without a line end.
    What cannot be told apart: output of the test with 8 spaces counts as part of an assertion when it is
    written during it, or after it when another test's assertion hid its end; it can then push later
    lines out of the shown ones. A further line of an assertion that stands behind output without a line
    end is left out.
    A failure shows the first 3 marked lines of its test, at most 300 characters each.
    A test without one shows the lines from its panic on, else its first lines of the form
    `<file>.go:<line>:`, which may be log lines. The marked lines are for the service: the running step's
    log shows them, the kept one does not.
  - **The other runners' error lines** are the message in Surefire's list or block, and in the failed
    test's block of vitest, jest and playwright.
  - **A log that names no failure** is quoted with its last 20 lines. Where those are of passed tests,
    the detail says so and quotes the last lines without them.
- **Flaky tests** (qits-4741, `internal/checkout/flaky.go`). A build step in which only tests failed
  runs again on the same commit, in the same container. When it passes, the request goes on, and the
  step's detail names the tests that failed. When a test fails a second time, the request is
  rejected. The step runs a third time only when the second run failed on other tests than the first.
  - **A test is flaky when it was green, red, green**: it passed before, failed, and passed again on
    the commit it failed at. Red then green alone is not enough, since a new test does that too. A
    failure that a new commit fixes is never flaky.
  - **A pact test needs the same deployed pacts too** (qits-5294). `TestConsumerPacts` and its
    subtests verify what `fetch deployed pacts` reads anew in every QA run, so a later run of the same
    commit may pass only because a consumer's old version is gone. The fetch prints a digest of the
    pacts it got, and a failure keeps the digest of its run. When the two runs' digests differ, or one
    is not known, the test is not called flaky, and the step's detail says why. Attempts of one step
    run always verify the same pacts. Every other test keeps the rule above.
  - Each flaky test gets one BUG ticket in qits-projects, filed within a minute and tried again until
    it is filed; the release never waits for it. A later failure is a comment on that ticket, or a
    new ticket that names the old one once the old one is DONE or DROPPED.
  - Ticket and comment have the test's error lines and below them **its output** (qits-5594): what the
    runner printed of the failed test, with stack, diff and code frame, redacted. At most 16 KiB of it
    are kept (`release_test_failure.output`, `V0074`): of a longer one the first 4 KiB and the last
    12 KiB, with a line between them that says how much was cut. They name `qits release-request step …
    --logs` only while that log is of the failed attempt: a step run keeps the log of its last attempt
    alone, so after a retry they say that the log was replaced.
  - A repository's history starts with its first green build after this was released. Until then no
    test of it is called flaky.
- **The output checks** (`check <kind>`, Java qits-1179). A build step that declares
  `check-outputs: [<kind>]` runs the kind's script, verbatim, after its own, with the larger of the
  two memories. Then `check <kind>` (`check-outputs`) compares the worktree's files under the kind's
  paths with what the fold holds, which this service reads from the githost and hands the step in
  `QITS_CHECK_MANIFEST`. A difference fails it as stale, the paths named; QA never commits the
  output. It reads the worktree only as files, never the volume's git. The screenshot check of a
  fold with `.baselines/` is also told the set of rendered paths the fold holds a reference for, in
  `QITS_CHECK_REFERENCES`, and fails a rendered baseline with none (qits-4053). In
  `QITS_CHECK_DIGESTS` it is told the first 8 bytes of the git blob id of each PNG's reference, and
  fails a rendered PNG that is not the one its reference names, the picture named (qits-5211). The
  frozen pages (`testing/browser/freezes/`) only need a reference: a freeze embeds the whole
  stylesheet and changes when its picture does not. The manifest's
  grammar is frozen (qits-4158): the step runs the release-tools image's binary, which lags this
  service and refuses any line it does not know, so new check data goes in a new environment
  variable, which an older binary ignores.
- **The publish phase** runs in the fold's worktree, lent to the release (qits-4251), and is not in
  the fold's verdict. After the approval nothing the fold prepared is prepared again, unless its
  volume was held anew or the release commit changes more than versions; only the move
  to the release commit and the migration check run, as that check compares with main then
  ([docs/release-dsl.md](docs/release-dsl.md#the-publish-phase)).
- **The verdict** is stored per fold commit (`release_build_verdict`): `GREEN` only when every
  step of the plan has a run of this fold that passed (a dependency step skipped as unchanged
  counts). An owed step makes it `BLOCKED`, a failed one `RED` with its reason (`MEMORY` when the
  kernel killed it for its memory or node reached its own heap limit, `STEP_FAILED`,
  `LEASE_REFUSED`, `LEASE_LOST`, `PLAN`). A new fold
  ends the old fold's running build and supersedes its verdict; it starts again from the dependency
  key check, so nothing unchanged is fetched again.
- **The gates** of each fold, in Java's order, each with its own state per fold
  (`release_gate`): automations (below), upstream in flight
  (Java epic qits-897; only a request of a repository this one pins directly holds it, qits-4222, and not when it pins
  nothing but that repository's `…golden-masters` packages, qits-5532),
  the build, and approval. A failed automation, a red build or a decline
  makes the request `REJECTED`; all passed makes it `READY`, which hands it to the `Releaser`
  (qits-3379; until then it only logs). An earlier `READY` request of the repository and an owed
  fold hold it.
- **Approval** with Java's rules: who holds which approval role, the requirements of a fold, a
  decision bound to one fold by `mergedSha`, a decline lifted by its own approver. Where this
  service is stricter: an approval needs the fold's verdict `GREEN`, read in the transaction that
  records it; `{repoId}` is checked; a bound agent of another project is refused first,
  and one without a `project` claim where the request carries no branch of its own.
- **Two kinds of approval** (qits-4032). Approve takes `kind`: `SHA`, the default, holds for the
  fold `mergedSha` names and lapses on a re-fold (a join, a dependency bump, an automation commit);
  `REQUEST` holds at every later fold of the same request too. Whether a carried `REQUEST`
  approval still holds is decided in one place, `ApprovalCarryPolicy` (`internal/requests/carry.go`,
  default: always), and every reader of the decisions goes through `Service.decisionsAt`. Only
  the decision carries: the build verdict, the automations and every other gate stay per fold. A
  decline is always `SHA`.
- **What an approval covers** (qits-5220). An approval of either kind answers what it was given on. Each
  requirement stores all its items (`release_approval_requirement.items`): its changed paths, for
  `config-directory` each with the hash of its change, modes and blobs (qits-5125); `manual-review` and
  `no-changes` have none. Each approval stores a copy of the requirements its actor could approve, with
  their items (`release_approval.given`). It satisfies a requirement of the same id whose every item it
  was given on, so a shorter list never asks again, and a new requirement or a new path in one does,
  past the 20 paths that `detail` lists too. A path that was approved and changes again asks again under
  `.config/qits/` alone. An actor's approvals since their last decline count together. The items of a
  cut-off list of changes are not known: only an approval given on that very reading, the same fold
  against the same base, answers it. An approval without a copy, from before `V0060`, holds at its own
  fold only.
- **When the requirements are read again** (qits-5220). They are read once per fold and base ("The
  fold's base", below), and again when an evaluation or a decision finds the fold on another base: an
  earlier release finalized, so main reached a commit the fold holds already and the fold stayed the
  same. A request that owes a fold keeps what was read. The new reading replaces the old one under the
  repository's lock. A requirement that is gone goes out as `VOID`; one that needs an approval anew goes
  out as `OPEN` again. An approval that arrives when the list has just grown is a 409.
- **One driver at a time, across replicas.** `internal/pglock` keeps Postgres session advisory
  locks (keyed by schema and name, never waited for): the checkout pass (`checkout-pass`), the
  automations pass (`automations-pass`), the release pass (`release-pass`), each release
  (`release:<request id>`) and each fold (`fold:<request id>`, beside the in-process lock). Work
  whose lock another holds is left to it. The plan cache needs no sharing: a commit's plan never
  changes. The locks of one pool share one connection, held only while a lock is.

## The release (qits-3379)

`internal/release` (what a release makes of a fold) and `internal/requests/release.go` (the
driver). A READY request is released at once on the same volume: the folder's loop runs a release
pass every `QITS_RELEASE_FOLD_INTERVAL`, and the hand-over at READY runs one at once.

- **States after READY**, as Java has them: `RELEASED` (the tag is cut; publish and deploy are
  gates on it, not states), `FINALIZED` (main holds the tag), `FAILED` (the release did not
  happen; `retryable` says a later pass tries again at the same fold, and a new fold re-arms it, as
  for `REJECTED`) and `OBSOLETE` (a red `RELEASED` request whose publish or deployment failed,
  superseded by a later request, named by `supersededByQualifiedId`, matching Java qits-1471). A request keeps its volume while it is open or `RELEASED`, except a `REJECTED` one with
  nothing to run (qits-3998). `FINALIZED`, `OBSOLETE` and
  `WITHDRAWN` end it, and its refs go.
- **The release row** (`release_release`, one per request and fold): mode (`REAL`),
  stage (`PLANNED`, `CUTTING`, `TAGGED`, `PUBLISHING`, `DEPLOYING`, `MERGING`, `FINALIZED`, `FAILED`,
  `SUPERSEDED`), version, Go version, tag, the plan, attempts, the release commit, when it was
  tagged, the publish and deploy gates, main's merge commit. `GET` on a request answers it as
  `release`, beside Java's `version`, `releasedSha`, `mergedToMainAt`, `retryable` and the deploy
  hold fields.
- **The plan**, made from the fold through the githost: the version (`YYYY.MDD.HMMSS` in UTC, no
  leading zeros, Java's `VersionStamp`), the tag (the version itself), the Go module version
  (`v0.YYYYMMDD.HMMSS`), the message (`release(<version>): release request <qualified id>`), the
  manifest edits (path, size, SHA-256) and every artifact of `release.yml` with whether it would
  publish (an image always; an `if-changed` package only when a file under its path changed since
  the newest release tag; the publish step decides again by content hash, and publishes an unchanged
  package too when the newest version's release tag is gone).
- **The manifest bump** is Java's `ManifestVersionBump`, in Go with real parsers: the Maven reactor
  walked from the root `pom.xml` by its `<module>`s (each pom's own version, an in-reactor parent's,
  a literal dependency version naming a reactor module; `${…}` stays), and npm's `package.json`,
  `package-lock.json` (its version and its root package's) and `projects/*/package.json`. Each
  edit splices the version into the span the parser found. A fold with neither manifest is tagged
  itself. A manifest that cannot be stamped refuses the release for good.
- **The release commit and the tag**, under the repository's lock, in transactions that each first
  checks again that the request is `READY` (or `FAILED`, retryable) at exactly this fold, that its
  build verdict is `GREEN` and its automations, build and approval gates `PASSED` on it (upstream
  `PASSED` or `UNKNOWN`), that main stands where the fold took it, and that no other request of the
  repository is `RELEASED` and not finalized (then it waits). On the pipeline runner a step makes
  the commit in the request's object store and pushes it (`docs/release-dsl.md`, "The release
  commit"); the release waits at `CUTTING` while it runs. Else the commit is the githost's
  (`POST /githost/api/repositories/{id}/commits`, `qits:system`): the edits this service computed,
  onto the fold branch, its parent the fold, written only while the branch stands at the fold (or
  at this release's own earlier commit). Then it is proven, not reported: the branch stands at it,
  its one parent is the fold, and the githost's list of its changes is exactly the planned paths.
  The tag (`POST …/tags`) is annotated, named the version, with the commit's message. A taken tag
  stamps a new version, three times at most (Java). The request is `RELEASED` and `SCMRelease`
  goes out.
- **Safe against two drivers and a stale read.** Each release is driven under its advisory lock,
  and the row is read again under it. Every write of a release row is conditional on the stage
  its writer read, and every state change of the request on the state it read; a write that finds
  either moved writes nothing, and its driver stops. Three transactions, each under the
  repository's lock and each checking everything again: the version is stored (`CUTTING`); the
  release commit is written and its SHA stored (`tagging_sha`), before the tag call leaves the
  service; the tag is cut at exactly that SHA in the transaction that records the request
  `RELEASED`. A tag call that does not answer leaves the row `CUTTING` with its SHA, never
  `FAILED`: the tag may be out. **Adoption** is for that case only: a `CUTTING` row whose stored SHA
  a tag of its name points at is taken as released. Content never adopts (a tag on a commit whose
  message, parent and files look like the release's is someone else's), and a `FAILED` row never
  adopts: it stamps a new version. A tag of the name on any other commit is never moved; a new
  version is stamped. On adoption the gates are checked again, except main moving (main takes the
  tag by a merge): a gate that refuses now holds the row at `CUTTING`, saying that the tag is out,
  and a later pass tries again; it is never failed or stamped again, so a tag of ours is never
  left behind. `failure` says why a row is `FAILED`: `GATE`, `GITHOST`, `REFUSED` or `TAKEN`. A
  fold branch already at this plan's own commit is taken as it is (that is the commit, not the
  tag). Who can plant a tag: the githost lets any `qits:system` client push any ref, and a token
  whose `git_refs` lists a tag; the Java flow tags the same `YYYY.MDD.HMMSS` names in the same
  repositories. So a name may be taken ahead of this service; it then stamps a new version. Once a
  tag is ours, the
  release only goes forward (Java): a release row at `TAGGED` or later is never failed, while a
  failed publish or deployment moves the request itself to `FAILED` (keeping its version and release
  row, stopping its live timer) until a rerun moves it back to `RELEASED` or a successor supersedes
  it as `OBSOLETE`. The merge into main is safe to
  ask twice (a commit main holds merges as unchanged).
- **The publish gate.** A release with artifacts asks the publish phase (`requests.PublishPhase`,
  the standing checkout: [the publish phase](docs/release-dsl.md#the-publish-phase)). It is
  `PENDING` while it runs, `BLOCKED` when the tag declares what it does not publish yet (an image,
  contracts; the reason is on the request), `FAILED` with the step's last lines, or `PASSED` with
  what it published. Then one `SoftwareRelease` goes out per artifact published or adopted (qits-ci's
  name and payload; an unchanged `if-changed` package is not announced, and `runId` is left out). A
  release with no artifact passes.
- **The deploy gate.** A tag with `.config/qits/deployments.yml` waits in `DEPLOYING` for its
  deployment verdict; one without goes on. The listener `release-deployments` (storage: never
  rename it) hears qits-deployments' `DeploymentActive`, `DeploymentFailed` and `DeploymentSkipped` (unprefixed, Java's
  fields: `applicationName`, `version`, `status`, `detail`, `variant`) and matches the release by
  application (`deployments.yml`'s `application:`, else the repository's name) and version (the
  tag). A verdict counts until one went live, as in Java (`ReleaseFinalization.java:378-393`,
  `474-481`): a failure is recorded while nothing went live, and a live verdict after a failure
  clears it (qits-1690). It is written in the listener's own transaction with the event's claim,
  conditional on application, tag and a verdict that is neither `PASSED` nor `SKIPPED`. After one of those nothing
  counts; one for another version or with no version changes nothing. The environment is not bound:
  the release names none, and Java's rule stands (any environment counts, the first one wins). Active lets the next release pass merge the
  tag into main; failed moves the request to `FAILED`, `retryable`, with `<status>: <first line of
  detail>`. **Skipped** (qits-5142): the deployer does not deploy an automatic release of a retired
  application and says so with `DeploymentSkipped`. The deploy state, the deployment gate and the
  DEPLOY phase read `SKIPPED`, with "Not deployed: <first line of detail>"; it is as final as a live
  verdict, and the tag is merged into main and the request finalized all the same. A variant's verdict is not read (Java also waits for every declared variant). Any
  environment counts, as in Java. The bus does not bind an event's `publisher` to who sent it
  (qits-events takes `PUT` from `qits:system` and `POST` from admins and desks, and the publisher
  is the sender's own word), so the listener does not trust a publisher name: it trusts the plain
  name only (this service's shadow events carry the prefix, and it never publishes a deployment
  verdict) and the exact match on a `PENDING` release.
- **The merge into main** is the githost's merge API: target main, the release commit as the one
  source, `Release <tag> is deployed; finalizing refs/heads/<main>`. Then the request is
  `FINALIZED`. A merge the githost does not make is tried again.

## Review threads (qits-3639)

`internal/requests` (`threads.go`, `anchors.go`, `threadlisten.go`). New: the Java flow has no review
threads, and nothing of them is ported.

- **A thread** is a list of comments on a request. Any caller of approve's roles comments: the
  first comment starts a thread (`POST …/{requestId}/threads`), later ones reply in it
  (`POST …/threads/{threadId}/comments`). A new thread or a reply needs an open request; a bound
  agent is held to its own project, or without a `project` claim to the requests that carry its
  branch, the platform's desk to none. The author is the caller's principal, never a body field.
- **An anchor** (`{path, lineStart, lineEnd?}`) is taken on the request's current fold: 400 when the
  path is no file there or the lines are not in it, 409 with no fold yet. It **follows the folds**:
  when a fold lands with a new commit (after its own transaction, never inside it), each unresolved,
  not outdated anchored thread is mapped from the fold it stands on to the new one. The githost's
  changes between the two give a rename (`oldPath` → `path`) or a deletion; the file's diff
  (`…/commits/{new}/diff?parent={old}&path=…&oldPath=…`) gives the hunks. Lines before or after
  every hunk shift by the hunks before them; a hunk that touches them, a deleted file, a truncated
  diff, or an old fold the githost cannot diff (404) make the thread `outdated` at its last position
  and fold, the GitHub model. The anchor as it was made stays in `original`. A githost out of reach
  leaves the thread for the next fold.
- **Read state** is per reader and comment, at the revision read. `GET …/threads` lists only what the
  caller has not read (threads with nothing unread are left out), `?includeRead=true` everything, each
  comment with `read`; what is listed is marked read. An edit (`PATCH …/comments/{commentId}`, its
  author only) bumps the revision, sets `editedAt` and is unread again for everyone but its author.
  When an agent is removed (`AgentRemoved` with `tokenSubject`, listener
  `release-thread-reads-gc`), its read rows go; project agents are never removed, so theirs stay.
- **Resolving** (`PUT …/threads/{threadId}/resolved {resolved}`): a person, an admin agent,
  the platform's delivery desk, or the thread's starter; anyone else is 403.
- **An unresolved thread blocks approval.** Approve is 409
  `{"message": …, "error": "THREADS_UNRESOLVED"}`, naming each thread with its anchor and first
  line. The request's `approvalRequirements` and `approval-eligibility` show the live requirement
  `threads-resolved` (with `unresolvedThreads`), read at read time and never stored with the fold's
  requirements. The approval gate stays PENDING while one is unresolved, a fold that needs no approval
  too. Starting a thread, resolving and opening one again read the fold's gates again at once (the
  path a decision takes, in a write of its own), so the last resolve makes a request READY.
- **Events**, through `internal/events`: `ReleaseRequestThreadCommented` per comment write (start,
  reply, edit) and `ReleaseRequestThreadResolved` per toggle, and with `requestEnded: true` for every
  unresolved thread of a request that is WITHDRAWN, FINALIZED or OBSOLETE. A comment's `recipients`
  are computed in the transaction that writes it, each principal once with every rule that names it,
  the author never: `starter`, `participant` (earlier authors in the thread), `mention` (a mention,
  read by qits-integrations-golib `refs`, that is a token subject or a principal the request knows;
  roster names and `@desk` are left to the consumers, which read `mentions`) and `anchor`.
  `anchorBranches` are the fold's sources whose own change writes the anchored lines: each source's
  head is diffed against its merge base with main (the parent of the oldest commit of `main..head`),
  with the source's `addedBy` and the work item a `ticket/<id>` or `epic/<id>` branch names; its
  adder is an `anchor` recipient when it is an agent's token subject. The notices themselves are the
  consumers' (qits-workspaces-goservice, qits-agents-service), not this service's.
- **No one to tell.** `ReleaseRequestThreadUnattended` (qits-workspaces-goservice; listener
  `release-thread-unattended`) files one MAINTENANCE ticket per thread through qits-projects' work
  API (`POST /projects/api/work`, the service's own client) with the comment quoted as untrusted
  text, and puts later comments on that ticket (`POST /projects/api/work/{qualifiedId}/comments`).
  The ticket's id shows as the thread's `unattendedTicket`; the same comment and revision twice adds
  nothing.

## What runs, what runs next, what waits (qits-3953)

`internal/queue`. One place answers, for the whole project, what runs now, what runs next and in
which order, and what waits and why: the parity of the removed `qits ci runs`, `qits ci run`,
`cancel` and `retry`, and the order of every request list.

- **The order is the scheduler's.** A worktree runs one step at a time and asks for the next step's
  lease when the one before it ends. qits-system grants release leases by the request's priority,
  then by when its run started (qits-3950), then oldest ask first, and one that does not fit does
  not hold back the ones behind it. So a step is:
  - `RUNNING`: it runs, or its lease was granted (it holds its memory);
  - `NEXT`: it asked for its lease and waits at qits-system; `position` counts from 1 in that
    order (the turn is the end of the step before it, else when it was planned); `reason` is the
    lease's wait
    (`Waiting: target workstation has 4000 of 10000 MB free`);
  - `WAITING`: it waits for an earlier step of its worktree's move, for the object store, or for its
    request; `reason` says which;
  - `STOPPED` (the step reads only, qits-3973): it has not started, its request does not move by
    itself (`REJECTED`, `CONFLICTED`, `SOURCE_MISSING`, `FAILED`, or ended), and nothing before it
    in its move runs or asks for its lease; `reason` is `The request is <state>: <its detail>`.
    Such steps are not ended: a QA rerun or an approval moves the request on and its steps with
    it, and a push folds it again and makes new steps. They answer after `WAITING`;
  - `FINISHED`: it ended.
- **A request** is `RUNNING` when one of its steps runs, `NEXT` (numbered by its first waiting
  lease) when one waits for its lease, `WAITING` with a reason from its state and gates when it has
  no live step (queued behind another, approval, its release), `STOPPED` with its state's reason when
  it does not move by itself, whatever steps it still has queued (qits-4976), and
  `FINISHED` once it ended. Every request answer carries this as `queue`, and the request lists
  answer in that order: running, next, waiting (those with live steps first, then the oldest), then
  ended, newest first.
- **An agent's requests** (qits-5254). `agent` on `GET …/projects/{projectId}/release-requests` keeps
  the requests an agent takes part in: a participant is its token subject, matched by the part that
  outlives a renewal (`tok-workspace-agent-<first 18 characters of its id>-`), or the one of a
  long-running agent, by its name. A stored agent id (qits-5274) decides before the subject does.
  A long-running agent is found by its name whichever project it was created for, as its subject
  keeps that project's slug (qits-5427); agents of one name in two projects are told apart by id
  only. Such a list has no bound on its ended requests.
- **Predictions.** A step is expected to take the median of the last five good runs of the same
  step of the same repository. A running step ends at its start and that time (now, once past it);
  a `NEXT` step on a target starts when the k-th running step there ends; a step behind another
  when that one ends. Nothing is predicted without a good run.
- **`GET …/projects/{projectId}/steps`** answers the live steps of the project, all of them, then the
  newest ended ones (`limit`, 50 by default, at most 500). `state` takes groups (`RUNNING`, `NEXT`,
  `WAITING`, `STOPPED`, `FINISHED`, `LIVE`, which is the first three) and step states; `counts`
  has each group, `stopped` apart from `waiting`; `repository` a repository's id or name; `request` a
  request's id or qualified id. Each row names its request (and its `requestState`), repository, worktree, target (by name,
  from qits-system's targets, kept a minute), the memory its lease asks and holds, its times, exit
  code, failure and the path of its log; and its job (`jobId`, `place`, qits-4253): `PREPARER` or
  `CONTAINER` as stored when the job was planned, so a changed rule of places rewrites no history,
  both null for a step older than jobs. The ended ones are sought among the newest 2,000 of all projects,
  by an index, and among all only when those do not fill the answer (qits-5892).
- **Several projects in one list** (qits-5892): `GET /release/api/release-requests`, `…/steps`,
  `…/flaky-tests` and `…/release-requests/places` take `project`, repeatable, and none for every project;
  an unknown one is a 404, a blank one a 400. The rows are those of the projects' own lists, each with
  its `projectSlug`, but they stand in ONE queue, as the scheduler serves all projects by one order:
  "next #1" is there once. So a position, and the times predicted from it, are those of the projects
  asked for; states, gates, approvals, reasons and placement never depend on them. The 10 newest
  FINALIZED requests, and `limit`, count over all of them together. The page of one request
  (`GET /release/api/release-requests/{ref}`) and of one step (`GET /release/api/steps/{stepRunId}`)
  give the place in the request's own project. `agent` without a project keeps the places of each
  request's own project (qits-5418).
- **`GET …/projects/{projectId}/release-requests/places?requests=<qualified ids>`** (qits-5566)
  answers `queue` and `placement` alone, of at most 200 requests, as the list answers them: for a page
  that reads them again when the order moved. One statement reads the live steps, one the requests, one
  their volumes and containers, and a few more for all that wait for a gate, a review thread or their
  release. The expected step times are the dearest statement of the lists; this read keeps
  them for a minute.
- **`GET /release/api/preparers`** (qits-4253, the step reads' roles) answers each target's standing
  release preparer: its lease's state, detail, start and memory at qits-system (held, waited for, the
  container's limit), the steps that run (`RUNNING`) and wait (`WAITING`) there, of every project,
  and the last one that finished there, looked for among the newest 2,000 step runs. Most last about
  a second, so an idle preparer is told by its last command. The lease's spec, environment and
  command lines are left out. A release image's push runs there too, but is no step and is not
  listed. The reading of qits-system is kept 5 seconds; when it fails, the answer is 503
  `PREPARERS_UNAVAILABLE`, never an older reading or an empty list.
- **`GET /release/api/nodes`** (qits-5764, the step reads' roles; a service comes with `qits:system`)
  answers which nodes take one more release request now, else why not, how many run and wait there,
  and about how many more fit (`internal/room`). qits-maintenance opens its dependency bumps by it.
  - A node's `home` says who gives a new request its containers there. The requests of both homes
    count on it, since those that began in one end there.
  - `QITS_SYSTEM`, every node today: the figures of qits-system's placement (`requestsAtOnce`,
    `requestsFree`), and none fits while the node is away, quarantined or in maintenance.
  - `NODES_CONTROL`, once releases have their containers there (qits-5342 lists the nodes and sets
    `queue.Reader.Containers`; until then nodes-control is not asked): no fixed number. The free
    memory is the smaller of what the service's allotment (`newJobMb`) and the node (`freeBytes`)
    leave, less what the requests there are still expected to take (one that waits holds 128 MB, one
    in a lease counts whole); a typical request's memory fits into it `fits` times. None fits while
    the node is busy (Placement, above), and at most two begin at once. The memory of a typical request is
    the 75th percentile of the newest 20 ended ones, as at qits-system.
  - A figure that is not known is no room, with the reason `UNKNOWN`: a report older than 60 s, no
    load, one averaged over less than 10 s, nodes-control away. The other nodes are still answered.
  - One read of qits-system and one count of the waiting requests, kept a second, so a burst costs
    one. When qits-system cannot be read the answer is 503 `NODES_UNAVAILABLE`, never an older one.
- **Cancel** (`POST …/steps/{stepRunId}/cancel`, the rerun's roles) runs under the checkout pass's
  lock (it waits up to 15 s, then 503): the step's command or lease ends, and it fails as
  `CANCELLED` with the caller and reason in its detail, as any failed step does: the rest of its
  move is skipped, a fold's build turns red. A step that ended, one whose verdict is being read, and
  a publish step (the publish phase, an automation's publish: it may have pushed part of its output)
  are 409. A lease qits-system does not end is 503, and the step is left as it is.
- **Rerun** (`POST …/steps/{stepRunId}/rerun`) runs the worktree's move that holds the step again,
  at the same commit: a step never runs alone, since the steps before it make what it reads; unchanged
  dependency steps are skipped. A fold's step runs the QA phase again, an automation's step its
  automation, a release's step its publish phase (when it failed). A step of a source's worktree
  (from before qits-5504), a step of an older move, a queued request and an ended one are 409.
- **Where it runs (qits-3961).** Every request answer carries `placement`, flat so a consumer's
  pact binds each field in every request: the node (the target that holds its work volume, else
  the one its running step or container runs on, by name), its volume's state, its live container
  (lease state, the memory it holds and the memory it waits for), the step it runs (`phase`,
  `step`, `since`, with `wait` null) or what it waits for: `wait` is the kind (`MEMORY` on
  `waitNode`, `NODE`, `BUILDER`, `PREPARER`, `TURN`, `STEP`, a request it is queued behind
  `REQUEST`, `GATE`, `UPSTREAM`, `APPROVAL`, `BUILD`, `RELEASE`, `DEPLOY` and the others of
  `ReleasePlacementDto`) and `detail` says it. The volume and container are this service's rows
  (one query per read); qits-system's leases (`GET /leases`, this service's own) are read once for
  every request of a read and kept 5 s, its targets' names a minute. When qits-system does not
  answer, the container's state is null and the rest stands. An ended request's fields are all
  null. After a call that got no answer in time, further calls to qits-system fail at once
  until it answers a read that is tried every 10 s (`internal/system/silence.go`, qits-5960): what
  it did not answer is unknown, never gone. One that refuses connections is asked each time.
- **Release time (qits-3996).** Every request answer carries `releaseSeconds`: how long its latest
  attempt took, null while it runs. Each trigger starts it again: a fold that landed a commit, a
  QA, PUBLISH or DEPLOY rerun, a retry (`release_rerun`). It ends when main took the release, or
  when the attempt ended. Step work and provisioning count (volume, checkout, preparer, container
  start, memory growth, image builds, gates). Two waits are left out: the approval wait, and the
  time a step's lease waits in the queue for its turn, a target or room (a growth behind earlier
  asks too) while no other step of the request holds a lease. The step pass stores each such wait (`release_queue_wait`).
- **Live views** follow "The live API" (qits-5566). `ReleaseRequestStepChanged` tells ends alone; it
  names the request's project, repository and qualified id, the step's target (by name) and
  memory, and the pipeline of its fold and the job it runs in (`pipelineId`, `jobId`, qits-4251).

## The release DSL

`internal/dsl` and `internal/archetypes` (feature qits-3373): the phases of a release, the steps of
each, and the memory each build step leases, with the ten archetypes rewritten in that form. A
repository's own changes go in `.config/qits/release-steps.yml`, which declares no checkout steps:
they belong in the dependencies phase (qits-4387). Nothing runs a plan yet
(qits-3376, qits-3377, qits-3379). `docs/release-dsl.md` describes the format.

## Automations

`internal/automations` (feature qits-3378): the release-request automations of qits-maintenance,
as steps of the request.

- **Decided per fold.** For each new fold the service decides every kind (`release_automation`):
  not applicable, deferred (QA checks it: `cli-tapes`, `entity-diagram`), carried over from the last
  fold (Java's rule: it was fresh or committed there and the fold changed none of its inputs, or
  only automation output), or owed a run. A kind's own commit, which the fold took in, is no changed
  input of it (qits-4154). A fold is made from the sources alone, so it holds a kind's commit only in
  the round that takes it in: a kind whose own output a fold changed otherwise never carries
  (qits-4155). A deferred kind runs only when asked (`regenerate`). The ask holds for the request
  until a run fails: at each later fold the kind carries while the fold holds its output, else it
  runs again, also when its run ended only because the request had no landed fold (qits-5296).
  QA checks `pacts-go` and `screenshot-baselines` too, yet they are never deferred: each is owed a run as any other kind, so a changed pact or page is committed in the request
  (qits-3737, qits-5211).
  The derived kinds wait for the source kinds.
- **CPU priority** (qits-5541). The kinds of a stage run at once, in the request's one container.
  `run golden-recordings-npm` runs there at `nice` 10, so the browser tests of
  `run screenshot-baselines` get the CPU first when the node is busy; on an idle node both run as
  before. This orders the steps of one request only, not the containers of a node.
- **The breaker** (`internal/automations/breaker.go`). Three automation-only folds in a row from the
  same inputs fail the kinds that are still owed a run, once one kind's output was folded more than
  once: kinds that each committed once are no circle (qits-4976). A fold that took in a bump to a new upstream
  release (a dependency not moved before in the row, or moved past every version it had) is the
  first of a new three; a downgrade or a flip back to an earlier version is not (qits-4721). That is
  read from the list the folded commit was made with (`release_automation.changes` of the row whose
  `folded_sha` is the fold), not from the ask the fold was decided under
  (`release_automation_fold.ask`): an ask that lands while the bump runs is newer than its commit. A
  fold whose ask names a release no earlier fold was decided under lets its bump run first. Fifteen
  automation-only folds in a row stop the kinds whatever moved them, so upstreams that keep
  releasing cannot keep a request folding. A fold that a source moved starts both counts again. The
  detail names each kind whose output changed, how often, and its paths.
- **Publish only if changed** (qits-3995). A fold that adds nothing to main (against main as the
  fold read it) runs no derived kind. Once its source kinds end fresh or not applicable and it
  still adds nothing, the gates withdraw the request with that reason, before any build and
  without a person's approval. A request younger than 30 seconds is not judged. A request
  qits-maintenance's ask opens is created with the ask stored in the same transaction, so no
  decision sees it without its bump. A decision reads the ask under the repository's lock, the one
  an ask stores itself under: an ask that joins a request whose fold is being decided is either in
  that decision or finds its row, and a first ask that lands after the fold was decided owes that
  fold's bump a run.
- **The bump goes first** (qits-5530). While the `dependency-bump` of a fold is not saved, the fold starts
  no step that prepares it: the bump's commit replaces it, and its checks took the turns the bump waited for.
- **A run** moves the kind's worktree to the fold and runs, after the checkout and dependency steps,
  `run <kind>` (the Java kind's script, the repository's code, the kind's memory, no token), then
  `publish <kind>` (this service's binary in the tools image, 0 MB). The publish step fetches the
  fold from the githost into a fresh repository of its own, reads the worktree only as files,
  refuses a path outside the kind's allowlist, a link, a non-file or a file over the cap (each named),
  commits with Java's author and subject, and pushes only to `rel/<request>/auto/<kind>` with a
  token commissioned for that ref alone. The token never reaches the step that runs repository code.
  A move of the kind's worktree at the same commit that no run asked for (a replan, the request
  moved to another node) carries the run on: its outcome is the newest move's (qits-3982,
  `release_worktree.asked_generation`). Only a run asked since ends it.
- **Proven, not reported.** A publish step's printed commit is not proof. When it ends, this
  service reads the kind's branch from the githost: it must stand at the commit the step reported,
  that commit's one parent must be the fold, and every path it changes against the fold (the
  githost's listing, not the step's) must be one the kind's rules admit. Anything else fails the kind.
- **Folded in.** The commit this service recorded (not the kind's branch) joins the next fold of
  the request as one more input of the githost's merge, by its id, in the same round as the
  sources. A later push to the branch is never folded. The sources fold by their branches: the
  githost resolves each once, the fold's parents record which commit it took, and the verdict, the
  gates and the approval are bound to the fold's commit. A push to a source during the merge owes
  the request a new fold, which a fold that started earlier does not clear. Nothing joins a Java request; nothing is pushed
  to `maintenance/…` or `main`. A branch that does not fold fails the kind; the sources fold again
  without it. The fold that takes it in changes only the kind's output, so the kind carries over:
  a fixed point after one round.
- **Ignored files.** A new file the run left counts only where git would not ignore it, by the
  fold's own `.gitignore` files, the nested ones too (`internal/automations/ignore.go`): the
  publish step reads them from its own copy of the fold, and the QA check from the worktree only
  once each is the fold's blob (the service lists their ids with the kind's outputs). Not read, on
  purpose: `.git/info/exclude`, `core.excludesFile` and a `.gitignore` the run added or changed.
  Every `.git` and, in the publish step, every nested repository are skipped, as git skips them.
- **Baselines in the blob store** (`.baselines/`, qits-3013, and CLI tape GIFs). When a fold carries
  a `.baselines/` directory, the tokenless run step renders baseline files without downloading or
  uploading them (`cli-tapes` renders GIFs only for changed goldens or missing `.ref`s;
  `screenshot-baselines` matches against `.baselines/` without downloading). After rendering, it
  runs the app's `screenshots:check` script, if it has one, outside update mode: a failure fails the
  automation, and so the request (qits-4746). The tokenless stage
  copies only changed or new baseline files out of the worktree into a private directory and builds
  the candidate `.baselines/<path>.ref` commit; the tokenized publish step re-hashes each staged
  copy and uploads it to `ci-baselines` (skipping blobs `HEAD` reports stored) before pushing the
  commit. A failed upload stops the push, so no committed `.ref` ever names an un-uploaded blob, and
  an edited `.ref` with no rendered file on disk is refused. The reference of a frozen page
  (`testing/browser/freezes/`) the run did not write is removed, unless the run left the page out as unchanged.
- **Unchanged baselines stay unwritten** (qits-5506). The run is told `QITS_BASELINES_CHANGED_ONLY=true`, and
  `@qits/angular/screenshots` then writes no picture and no page whose bytes the reference names. The
  freeze manifest, which every run writes, names the pages that still exist. A run writes everything
  before the first release here, when someone asked for it, and when it runs again. When the store lacks
  one of the 16 sampled references after a run that left files out, the step fails and says to ask for
  the run (`regenerate`).
- **Baselines the store lacks** (qits-4843). A new platform gets a repository with its references and
  an empty `ci-baselines`. A rendered file whose reference is unchanged is uploaded too, where `HEAD`
  says the store lacks it, in two cases: the service says that no release of the repository was
  published here (`QITS_AUTOMATION_ALL_BASELINES`), or the store lacks one of 16 references of the
  fold, picked at random. That sample is all a store that has them is asked for unchanged files. A
  store that lost only a few blobs can pass it; the release's `publish artifacts` still ends on a
  missing blob of the routes site and names it (qits-5507).
- **The list** (`GET …/automations`) answers Java's view. `runIds` are the kind's step runs at the
  fold, oldest first (the CLI shows the newest); `bumpId` is null, since qits-maintenance asks for
  the bump without naming its job, and no consumer reads it.
- **The gate** (`requests.StoredAutomations`): pending while a kind is undecided, runs, waits or
  committed output the next fold takes in; failed when one failed and was not waived; passed
  otherwise. Output that needs a person or an agent (screenshot baselines, CLI tapes, the entity
  diagram, the entity map) is an `automation:<kind>` approval requirement.
- **The dependency bump** (`internal/automations/bump.go`). qits-maintenance asks for the request
  with the change list (`qits:system` only). This service refuses a change that names a
  third-party coordinate (a bump moves `eu.wohlben.qits…`, `@qits/…`, `qits/…` and
  `qits.<domain>/…` only) or a value outside the charsets of Java's script. Before the run it
  resolves what Java's script resolved with a token: a gitlink's tag to its commit (the githost's
  tags), a release calver to a Go module version, and the changelogs and tickets of
  `qits changelog bump-message` (the docs store, with this service's bearer). It fails the kind,
  naming why, on a refusal, and waits when the githost or the docs store does not answer. The run
  step is told the change list, the exact files it may commit and the two npm registries through
  its environment, and only refreshes lockfiles (npm, pnpm, `go get`), edits Dockerfiles and
  makes a pact adopt (Java's editors). The manifest edits are decided in Go
  (`internal/automations/manifests.go`), by the service on the fold's files from the githost
  before the run and again by the publish step on its own copy of the fold: a pom property moves
  only when every use of it in every tracked pom, read with an XML parser, is the `<version>` of an
  internal dependency, plugin, parent or extension, and it is defined once, under
  `<project><properties>`; a version of a Gradle catalog (`gradle/libs.versions.toml` at any
  depth, `catalog.go`, read with a TOML parser) moves only when internal libraries alone use it, no
  plugin does, and the edited file decodes to the same document but for that version; go.mod is read strictly (no `replace`, `exclude` or quoted path naming
  the module); package.json with a JSON parser (no alias, `npm:` specifier, override or
  resolution naming the package). The publish step commits a planned pom, catalog and go.mod as the plan
  says, and refuses a manifest the run left otherwise: a package.json must be the fold's with only
  the planned specifiers set, and no other manifest may change. A pact adopt's poms are not
  recomputed (`bump-pact-adopt.awk` copies an internal pin). The publish step writes the gitlinks and commits `[chore(<tickets>): ]bump(<item>): N dependencies` with
  Java's body and changelogs. The estate pins need no run step: this service reads each sibling's
  newest release from the githost. Their message has Java's subject and body, but not the
  changelogs: Java's qits-maintenance resolves each pin's range of releases (`ChangelogRanges`,
  with its waits for a publish still running), which is not ported.
- **The generated API** (`openapigen`, qits-4859) applies to a Go repository with `internal/apigen`.
  It runs `openapigen generate` with the qits-integrations-golib that `go.mod` names and commits
  `internal/apigen/openapi.gen.go`, with no approval: the document is what a person reviews. A bump
  of the library or a document changed without its code so leaves no stale code on a fold; what no
  longer fits it does not compile. go-service's `build and test` then runs `openapigen check`, but
  for the repositories in `internal/archetypes/openapigen-left-out.yml`, each named with a reason.
  A repository leaves the list with its conversion.
- **The memory limit** (qits-3831) needs no run step either. It applies to a fold that has a
  `.config/qits/deployments.yml`, of a request asked for it: `qits release-request regenerate --kind
  memory-limit` is the ask, stored in `release_automation_ask` (`V0048`), so every later fold of
  the request owes it a run too. At its start the service reads qits-maintenance's decisions
  (`GET /maintenance/api/memory-limits?repository=<name>`, the service's own client) and plans one
  edit per application whose proposed limit differs and is not held: the one top-level `memory:`
  line of the file that declares it, which must still read the limit qits-maintenance decided on
  (a value a source moved by hand stands). Nothing to edit is FRESH at once. The publish step makes
  exactly those edits from the fold's blobs, keeping spacing and comment, refuses any other change,
  and commits `chore(<item>): memory limit <app> <old> -> <new> (<reason>): peak <x> MiB +10% in
  <from>..<until>, step <step>` with one body entry per application.

## The signing key (qits-4180)

The platform's Android signing key lives here, with its one user: the release signs the release APK
with it (epic qits-2397). `internal/signingkeys` keeps it.

- **One key, never replaced.** Table `signing_key` (migration `V0044`), one row per kind (`android`
  only): the PKCS#12 keystore and its password, each sealed, the certificate's fingerprint, its
  source (`generated` or `imported`), when and by whom.
- **Sealed at rest** with AES-256-GCM, a fresh 12-byte nonce per value, the column's purpose
  authenticated with it. The sealing key is `QITS_RELEASE_SEALING_KEY` (32 bytes, base64), a secret
  setting of `qits-release` at qits-deployments: it lives in another database, so a dump of this
  one opens nothing. The first stored key also stores a check value (`sealing_check`) sealed under
  it. A start whose sealing key does not open it stops with an error that says so; nothing is ever
  overwritten. Without the setting the service starts, `GET` still answers, and generate, import,
  export and the sign step's `Unseal` answer 503 `sealing-key-missing`.
- **The key**: RSA 4096, a self-signed SHA256withRSA certificate for `CN=qits, O=<QITS_DOMAIN>`, valid
  50 years, in a PKCS#12 keystore written with go-pkcs12's Modern encoder (PBES2, AES-256-CBC,
  HMAC-SHA-256). Store and key share one password, 32 random bytes in base64url. go-pkcs12 names no
  key, and Java (keytool, apksigner) would call it `1`, so the key bag is given the friendlyName
  `qits-release` and the MAC is computed again (`friendlyname.go`): `--ks-key-alias qits-release`
  works. An imported keystore is stored the same way, under `qits-release`, with its own password.
- **The fingerprint** is the SHA-256 of the DER certificate, uppercase hex pairs joined by colons, as
  `apksigner verify --print-certs` and `keytool -list` print it.

| Door | operationId | Roles | Answer |
|---|---|---|---|
| `GET /release/api/signing-keys/android` | `getSigningKey` | the request reads' roles | `{kind, certificateSha256, source, createdAt, createdBy}`; 404 `no-signing-key` |
| `POST /release/api/signing-keys/android` | `createSigningKey` | `qits:admin`, `qits:admin-agent` | 201 and the `GET` body; 409 `signing-key-exists` |
| `PUT /release/api/signing-keys/android/keystore` `{keystore, password}` | `importSigningKey` | `qits:admin`, `qits:admin-agent` | 201 stored; 200 the same fingerprint, no change; 409 `signing-key-differs` naming both; 400 `invalid-keystore` |
| `POST /release/api/signing-keys/android/export` `{confirm}` | `exportSigningKey` | `qits:admin`, `qits:admin-agent` | `{keystore, password, alias, certificateSha256}`; 400 `confirm-mismatch` unless `confirm` is the fingerprint |

The desk and ordinary agents are refused on every write and on export. Generate and import publish `SigningKeyCreated{kind, certificateSha256, source,
createdBy}`; every export publishes `SigningKeyExported{kind, certificateSha256, exportedBy,
exportedAt}`, `exportedBy` the caller's principal name, or `agent:<its id>` for an admin agent (`createdBy` too), and an export whose event cannot be written
is refused. An export may be done again: a one-time download is a trap.

## The step daemon (qits-5338)

`qits-release-service step-daemon` (`internal/stepdaemon`) runs inside every release container, a
request's and every standing preparer, and is the only way a step runs: qits-system runs no command
in a release container. It dials qits-release's door (`internal/daemonproto`, a WebSocket of JSON
frames) and runs the steps it is offered. The container's first process runs `$QITS_RELEASE_STEP`,
which qits-release sets to `exec /usr/local/bin/qits-release-service step-daemon`: the container
lives as long as the daemon does. The daemon ends, and the container with it, when it is stopped
(SIGTERM, as at the container's end), or at once when its environment names no door or token
(exit 2). It keeps dialling a door that refuses its token (401/403) rather than
exiting; its steps wait, and a request's container is made anew after ten minutes ("The wait for a
step daemon").

- **Environment.** `QITS_RELEASE_DAEMON_URL` (the door's wss URL) and `QITS_RELEASE_DAEMON_TOKEN`
  (the lease's bearer) are required: without either it exits 2. `QITS_RELEASE_DAEMON_STATE` is its
  state directory (`/tmp/qits-step-daemon`), `QITS_LEASE_ID` and `QITS_TARGET_ID` go in its Hello.
  At start it re-executes itself without the URL and the token in its environment, handing them
  over through an inherited pipe (`QITS_RELEASE_DAEMON_TOKEN_FD`), and turns itself non-dumpable:
  the token is in no `/proc/*/environ`, and no step (same uid) reads the daemon's memory. None of
  these variables reaches a step.
- **Version.** The Hello's `version` is the release the binary was built for: `docker/Dockerfile`
  links it into `internal/buildinfo` from the `QITS_VERSION` build argument, which
  `.config/qits/release.yml` sets to the release's version. A binary built otherwise says its
  module version or its revision, and `dev` from the Dockerfile without the argument. The daemon
  in a release container is the binary of the release-tools image, so it says the qits-release
  version that image pins, which may be older than the running service.
- **Spec.** A preparer's Hello names the `spec` its container was made from: the mark in
  `QITS_RELEASE_PREPARER_SPEC`, which reaches no step (qits-5451, "The door").
- **Connection.** `Authorization: Bearer`, a 5 s handshake, frames up to 16 MiB, the system trust
  pool and the proxy of the environment. It reconnects for as long as it runs, also on 401/403,
  after 500 ms·2^min(n,6), at most 30 s, from 500 ms again after a connection that held. Every
  connection opens with Hello (every step it holds), then the sticky frames (Started, Exited,
  Refused) not yet acked, then a heartbeat and a WebSocket ping every 20 s.
- **A dead connection** (qits-5505). A connection can stop to carry data without being closed, and a
  write into it still succeeds. One that brought neither a frame nor a pong for 60 s is given up
  without a close handshake, and so is one that did not take a frame within 10 s. The daemon then
  connects again, within 90 s in all. Frames wait in a queue that one goroutine writes, so a blocked
  write holds up no step. The log says "the connection brought nothing" or "a write failed".
  A log page is not sent again after that: the door asks anew ("The door").
- **Steps.** A key runs at most once for the life of the container: a held key, also a forgotten
  one, answers its state. Beyond 4 running steps a Run is refused Busy and not remembered. A step
  is `bash -c` (`sh -c` without bash) in a session of its own, stdin `/dev/null`, its output to
  `<state>/<key>/log`, in its workdir, `/work/<workKey>` or `/tmp`. A preparer step whose work
  folder is missing is refused with "the work volume of <key> is not held on this target" and not
  remembered, so the same key is offered again; a workdir missing otherwise ends the step 126 with
  a line in its log. `accepted` (the Run without a secret's value) is written before it
  starts, `pid` when it starts and `exit` (`<code|-> <oom 0|1> <ended> <state>`, then `mirror` for a
  step lost to the node mirror) when it ends, each by a rename. With `secretFiles`, each secret variable (`IsSecret`) goes to
  `/dev/shm/qits-step.<key>/<KEY>` (0400 in 0700) as `<KEY>_FILE`; a `/dev/shm` that is no tmpfs
  refuses the step. A log page ends on a whole UTF-8 character and names `next`, where the next one starts (`next == size`,
  or a `next` that did not move: nothing more now); every secret of six
  characters or more read as `***`, also across a page's edge. While the step runs, a page ends before
  an end of the log that is the first part of a secret (one byte is enough) or of a character, until
  more is written or the step ends (qits-5628). A log that ended inside a secret reads `***` there, from six
  characters of it on. SIGTERM ends every running step
  as a cancel does and exits 0.
- **Cancel** (qits-5576, `internal/stepdaemon/ending.go`). TERM once to each process of the step's
  session, in whatever process group (`timeout` makes one of its own), and to all their descendants.
  KILL after 10 s to what is left. The step is CANCELLED once none is left and RUNNING until then; a
  second cancel does nothing. A process that KILL does not end hangs in the kernel: its step stays
  RUNNING, without a time limit, and the daemon's log says "processes of a step do not end after KILL"
  with pid, name and state, 10 s after the first KILL and then each minute. What a step leaves behind
  when it ends by itself runs on. The daemon must not become a subreaper: the node's runner takes
  every child of the daemon for a running step.
- **The node mirror** (qits-5518, `internal/stepdaemon/mirror.go`). The node's runner waits for the
  running steps before it replaces the mirror, and says so in two files under `/run/qits-node-mirror`,
  mounted read-only.
  - While `release-waits` (`{"reason", "until"}`) names a reason and `until` is ahead, a Run is refused,
    not Busy, with that reason and not remembered: the step waits, uses up no attempt and is offered
    again. A build with `QITS_IMAGE_BUILD_BUILDKIT_HOST` starts all the same, as the runner let it in
    already and waits for its end.
  - A step that ends with another code than 0 is LOST, "the node mirror was replaced while it ran", when
    `mirror-stopped` (a time) lies between its acceptance and its end, so that it runs again. One that
    was cancelled, killed for memory or could not start ends as ever. The code is in the daemon's log.
  - Without the directory (an older runner) or with a file that cannot be read, steps run as if the
    mirror stayed; the log says so once per cause.
- **Restart.** At start it reads the state directory: an ended step keeps its state; one with no
  exit whose process is gone (or is another process, by its start time) is LOST, with a sticky
  Exited. The log of a step started with a secret before the restart is withheld: the secrets are
  only in the memory of the daemon that started it.

### The door

qits-release's side is `internal/daemonhost` (the door) and `internal/target/daemontarget`, the
target `internal/checkout` drives: its containers are `systemtarget`'s (qits-system's leases:
`target.Containers`), its steps go through each container's daemon (`target.Steps`).

- **The door**, `GET /release/daemon`, a WebSocket (an `x-qits-subtrees` entry of
  `docs/openapi.yml`, `x-qits-any-caller`). The guard admits any valid bearer, since a daemon's
  token carries no platform role (kind `release-daemon` at qits-idp, no expiry); the door then
  admits only the subject of a token in `release_daemon_token` (403 otherwise). A request
  container's token is its owner ref's and binds the connection to that container's lease (a Hello
  naming another lease is closed, 1008); the preparers share one token (owner ref `preparer`, kept
  across restarts), and a preparer's daemon must name a live standing preparer in its Hello
  (`QITS_LEASE_ID`). A newer connection of a lease replaces the older; one silent for 60 s is
  dropped. The connections of a lease are reconciled one after the other; one accepted before the
  lease's present one is refused, since its Hello does not know what started since, and frames
  that a replaced connection still brings are left: they come again on the newer one.
  A Hello is acked, then reconciled with `release_daemon_step`: a step it lacks that ran
  is LOST, one offered and not taken loses its row and the checkout, which the connection wakes, offers it
  again under the same key. That holds for what was stored before the
  connection was accepted, by the clock of the database; a later row may be about a newer connection and stays.
  Once the connection is registered, the cancels of the lease's running steps are read and sent down it;
  each heartbeat (20 s) sends those asked 10 s ago or more again, since a cancel may have come to another
  process during a rollout (qits-5527). Not earlier: a step that still cleans up would get TERM twice.
  Started, Exited and Refused are stored idempotently and acked. Forget is never sent. A
  step's end, once stored, wakes the checkout at once (`Hub.OnEnded`).
- **A log read** waits 10 s for its page (qits-5578, `Hub.ReadLog`). When its connection ends or is
  replaced meanwhile, the lease's newer one is asked within the same 10 s; with none, the read answers
  "not connected" at once. A connection that brought no frame at all in the 10 s after the question is
  dropped, so that the next read does not hold up the checkout again; the daemon connects anew once it
  notices. One that still brings frames is kept. The checkout reads a log again that it could not read
  ("Every step … keeps its log" above).
- **A step.** A step is offered to its container's daemon (row OFFERED) and Run waits 10 s:
  Started is RUNNING, Refused Busy `target.ErrBusy`, another refusal or no answer
  `target.ErrNotReady` (the step waits and is offered again).
  Each offer has an id in the row (V0073) and is sent once, on the connection that was there before
  the row was stored. The row goes only when the daemon certainly has not the step. A Refused does not say
  so: it comes again until it is acked, and may be about an older offer. So the daemon is asked for the
  step's log on the same connection, after the Refused: it answers `missing` for a step it has not, and
  then the row goes, if no newer offer was stored (the row of an image build stays and is marked,
  `unheld_at`). Any daemon version answers that. Without an answer the row stays until the next Hello, and
  holds its container ("The wait for a step daemon").
  A container whose daemon is not
  connected answers `target.ErrNotReady` ("the step daemon of … is not connected; … waits for it"):
  the step waits for it, and a daemon that connects wakes the checkout at once (`Hub.OnConnected`).
  Its state, log pages (by the daemon's `next` offset) and cancel go down the connection; a RUNNING
  step whose daemon is away and whose container ended is LOST. A step with no row of the daemon's is
  none (`target.ErrNotFound`; cancelling it does nothing). A log the daemon withholds
  (`daemonproto.Withheld`) is `target.ErrLogWithheld`.
- **A preparer step refused for its volume.** The daemon refuses a step whose `/work/<workKey>` is
  not there (qits-5443) and does not remember it, so it is offered again. When that lasts five
  minutes (the request's volume was made while no preparer ran, qits-3956), the checkout, which
  knows the refusal by its words (`daemonproto.VolumeNotHeld`), holds the request's volume anew.
- **A build on the node's shared builder** (`internal/target/daemontarget/builds.go`). A step with
  `QITS_IMAGE_BUILD_SHARED`, its image, asks qits-system for the builder first (`PUT
  /system/api/leases/{id}/image-builds/{buildId}`) and is offered with the address in
  `QITS_IMAGE_BUILD_BUILDKIT_HOST`.
  - Without an address it builds with its request's own builder, and the log says why, once. So it
    does where the runner or qits-system does not know the call; no end is owed then.
    `IMAGE_BUILD_REFUSED` waits; after any other failure the step waits too, and asks again.
  - The step's row (`V0071`) says that a build was asked for before the ask is sent, and that its end
    was said (`DELETE` on the same path). The end is owed once the step is over or cancelled, or,
    with its daemon connected, was offered and not offered again for 5 minutes. It is said at once
    when a read or a cancel tells, else every 10 seconds; one that fails is tried again after 15
    seconds, then after twice as long each time, up to 10 minutes.
  - The build's id is the step's key; a step offered again after its build ended asks under
    `<key>.<n>`, as an ended id gets no builder.
  - A container that ended has its builds ended before its rows go. A row whose end fails goes after
    five tries: the runner then ends the build by itself.
- **Tokens.** End of a request container deletes its token at qits-idp and its rows; a sweep every
  10 minutes does it for containers that went without an End, and deletes `release-daemon`
  tokens at qits-idp that no row holds (older than 10 minutes). The raw token is stored, as
  qits-workspaces stores its lease token, so the same spec is asked for again; it is in the
  container's spec (`QITS_RELEASE_DAEMON_TOKEN`), never logged or answered.
- **Containers.** Every request container and the preparers' spec carry the daemon; no setting
  turns it off (deployment settings are for secrets). A request container runs the tools image
  (`QITS_RELEASE_TOOLS_IMAGE`, defaulted, never empty) alone, since only it carries the daemon: the
  checkout fails a step that names another image when it plans it (`FailPlan`, the message names the
  image), unless it is an image build or runs in the preparer, and daemontarget's Start refuses one
  all the same. No preparer is asked for until the preparers' token exists (`target.ErrNotReady`,
  tried again every 30 s), so no preparer runs without the daemon. The preparers' spec is put once (a
  change waits for the preparers' commands to drain, like a newer image). It waits only for commands
  that run by the target's own answer, never past their time limit, and after 5 minutes the log names
  the one it waits for (qits-5444, `internal/checkout/preparerwait.go`). The door's URL is
  `wss://release.qits.<QITS_DOMAIN>/release/daemon`.
- **The exchange of the preparers** (qits-5451, `internal/target/daemontarget/spec.go`). qits-system
  takes a new preparer spec at once and keeps the lease; each node's runner exchanges the container
  later. A command that starts in between is cut off with the old container. So:
  - Each put adds a mark to the spec's env, `QITS_RELEASE_PREPARER_SPEC`, a hash of the whole spec. The
    same spec has the same mark and replaces nothing.
  - `release_preparer_spec` (one row) holds the mark, written right before the put, and qits-system's
    hash of the spec, stored once it accepted it. A row without a hash is owed: any process puts its
    own spec again as soon as nothing runs in the preparers. No row, no put.
  - Between the row and the put the service looks once more for a command that another replica just
    started (a step of a preparer's daemon, OFFERED or RUNNING, not older than 30 s). With one, the
    put waits for a later pass.
  - A preparer whose connected daemon names another mark is `QUEUED`, "the preparer is being replaced
    with the newer image". Its steps and image pushes wait and say so. `Run` looks again once the
    step's row is stored. A daemon older than the mark names none: it counts once it connected after
    the put. Without a connected daemon a command waits for it.
  - Each node waits for itself. A daemon that connects starts a pass at once. There is no
    time after which a command starts in the old container; after 5 minutes the log names the node
    once per put (`watchExchange`, `internal/checkout/preparerwait.go`).

### The wait for a step daemon

A step waits while the daemon of its container is away, and says so with the time
(`internal/checkout/daemonwait.go`).

- **A request's container** that ran for ten minutes with its daemon away, while a step waited for it, is
  ended and made anew. After two new ones in a row whose daemon never connected, the steps that wait
  fail (`LEASE_NOT_STARTED`), with the door's refusal when it knows of one. The count is read from
  `release_container` (`daemon_connected_at`, `daemon_given_up_at`), so a restart does not forget it.
- **What counts.** Only time in which the node was connected to qits-system and this process looked. The
  ten minutes start anew when the service starts, when the node comes back, and after three minutes
  without a look. A node that is switched off ends nothing.
- **A container in which a step may run is left**: one with a `release_daemon_step` without an end
  (`OFFERED` counts, as its daemon may have taken it). One warning in the log names the request, the step with its kind and id, since when, and what ends
  it, with the whole command; the step's detail says the same: its time limit, `qits release-request
  cancel-step`, or for a publish step, which takes no cancel, `qits release-request withdraw` (only a person
  or an admin agent may once the version is tagged). A step whose end was asked for a minute ago no longer keeps the
  container: only the end of the container carries that out while the daemon is away. No step there holds
  what a push needs: each that does runs in the preparer (`credentialStep`), so a container that is ended
  never leaves a push half done.
- **The decision and the offers exclude one another** in the database (`internal/daemonhost/offering.go`):
  every offer holds the container's row while it is stored, and the decision locks that row, then looks
  for offers. An offer that comes second finds the container ending and waits for the new one.
- **A preparer is left**, and fails nothing: it is qits-system's, one for each node, and every request on
  the node uses it. Its steps wait and say so, and one warning names them. A person can end its lease
  (`qits targets leases end`), and qits-system makes a new one.

## Routes

The release APIs of the Java `qits-projects-service`, with the same sub-paths and roles under
`/release/api` in place of `/projects/api`, so a consumer only swaps the base. `internal/api` holds
who may call each operation, by the Java controllers, with the roles of its `@RolesAllowed`, and
serves them.

`openapigen` makes `internal/apigen`, the types and the routes, from `docs/openapi.yml`. Run it after
a change there and commit what it writes:
`go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`. The release's gate runs its
`check`. A status, a field or an enum value the document lacks does not compile. A refusal of a status
the operation does not name there is a 500, and so is an answer with a stored word its enum lacks: a new
one goes into the document first (`internal/calls`). The routes that are no operation stand in
`openapigen.yaml`. A member the document marks `x-qits-raw` is checked by its operation, in the
operation's own words.

| Routes | Count | Feature |
|---|---|---|
| `…/repositories/{repoId}/release-requests` (create, list, get, sources, priority, move, withdraw, commits, changes, changes/diff, changes/contracts, changes/submodule, changes/submodule/diff), `…/projects/{projectId}/release-requests…` | 15 | qits-3375, qits-5227, served |
| `…/{requestId}/checkout`, `…/{requestId}/steps` (new; Java has no such reads) | 2 | qits-3376, served |
| `…/{requestId}/approve`, `/decline`, `/approval-eligibility`, `/approvals`, `/pipeline/{phase}/rerun` (QA, a 409 while the request is SOURCE_MISSING or CONFLICTED, qits-5232; PUBLISH runs a failed publish phase again, or one that passed whose artifacts qits-artifacts lacks (qits-5285), DEPLOY has qits-deployments deploy the version of a failed deployment again, or waits for a deployment of it that stands already, and is a 409 after a later release or while the image is missing (qits-5295), both under the request's release lock, qits-3379), `/upstream-overrides` | 6 | qits-3377, served |
| `…/{requestId}/steps/{stepRunId}/log` (new: one page of a step's log, redacted) | 1 | qits-3377, served |
| `…/{requestId}/dependency-changes`, `…/automations/{kind}/runs`, `…/automations/waivers`, `GET …/{requestId}/automations` (new here: Java reads it from qits-maintenance) | 4 | qits-3378, served |
| `…/{requestId}/deploy-hold`, `…/{requestId}/artifacts` `…/branch-deliveries` | 3 | qits-3379, served |
| `GET /release/api/branch-deliveries/family` (new: the ledger's rows of a work item's branch and of every `<branch>-<suffix>`, in every project; qits-projects finds by it what is left of an item to release. So a push that cannot be recorded now is offered again) | 1 | qits-5428, served |
| `GET /release/api/shadow/requests`, `GET /release/api/shadow/summary` (new: the shadow run's comparison) | 2 | qits-3380, served |
| `…/{requestId}/threads` (list, start), `…/threads/{threadId}/comments` (reply), `…/comments/{commentId}` (edit), `…/threads/{threadId}/resolved` (new: review threads, no Java equivalent; approve's roles) | 5 | qits-3639, served |
| `GET …/{requestId}/usage` (new: CPU, disk and memory over time, beside the node's) | 1 | qits-5539, served |
| `GET …/projects/{projectId}/steps`, `…/projects/{projectId}/steps/{stepRunId}`, `POST …/{requestId}/steps/{stepRunId}/cancel`, `…/rerun` (new: the project's steps in execution order, a step's cancel and rerun) | 4 | qits-3953, served |
| `GET /release/api/preparers` (new: each target's release preparer and what it runs) | 1 | qits-4253, served |
| `GET /release/api/nodes` (new: which nodes take release requests, and about how many more fit) | 1 | qits-5764, served |
| `GET /release/api/live` (new: every change of a request, or which of some or all projects' changed; see "The live API") | 1 | qits-5566, served |
| `GET …/projects/{projectId}/release-requests/places` (new: the queue and placement of some requests alone) | 1 | qits-5566, served |
| `GET …/projects/{projectId}/last-releases` (new: each repository's newest open request, else its newest released one) | 1 | qits-4011, served |
| `GET …/{requestId}/reports` (new: the fold's pact parity report, with what it adds to and closes of the newest release's), `GET …/projects/{projectId}/parity` (new: each repository's parity at its newest release, its own operations only, each with its actions); stored from the parity check's log in `release_request_report`, never a gate. `POST …/projects/{projectId}/parity/tickets` and `…/parity/ignores` (new: the parity view's actions, see "Parity actions") | 4 | qits-3721, served |
| `GET …/{requestId}/test-report`, `…/test-report/tests`, `…/test-report/tests/{position}`, `…/test-report/details`, `…/test-report/changed-coverage` (new: the full test report of the newest build, see "The full report") | 5 | qits-5225, qits-5227, served |
| `GET …/projects/{projectId}/flaky-tests` (new: the project's flaky tests, each with how often it failed, its newest failure and its ticket) | 1 | qits-4741, served |
| `GET /release/api/release-requests` (new: the release requests of some projects (`project`, repeatable) or of all, each with its `projectSlug`; with `agent` those an agent takes part in; at most the 200 newest ended ones without `limit`) | 1 | qits-5418, qits-5892, served |
| `GET /release/api/release-requests/places`, `…/release-requests/{ref}`, `GET /release/api/steps`, `…/steps/{stepRunId}`, `GET /release/api/flaky-tests` (new: the project's doors of the same names without a project in the path; see "Several projects in one list") | 5 | qits-5892, served |
| `/release/api/signing-keys/android` (get, generate), `…/keystore` (import), `…/export` (new: the Android signing key, see "The signing key") | 4 | qits-4180, served |
| `GET /release/q/health/ready`, `…/live`, `…/started`, `GET /release/q/openapi` | | |

A route checks the caller first: no or an invalid bearer is 401, a token without one of the route's
roles 403, and the idp out of reach 503.

Where the served APIs differ from Java:

- **The changes by page** (qits-5227): `changes` answers one page of the githost's, 2000 files, and
  `offset` reads on. `total` counts all of them on every page.
- **The contract changes** (new with qits-5227, `internal/requests/contractchanges.go`),
  `GET …/{requestId}/changes/contracts`: the pacts the fold adds, removes and changes against the same
  base, with their interactions counted, and the provider states that are new or gone, both those the
  repository declares (`golden-masters.from` of its `release.yml`, `index.json`) and those its pacts rely
  on. It is read from git on both sides at each read and stored nowhere; no gate reads it. The pacts are
  the committed `pacts/*.json`, which the repository writes as consumer: one it verifies as provider is
  in the consumer's repository, and one its build makes and does not commit is not seen. Interactions are
  matched by description and provider states; their order and `comments` do not count, so a file changed
  only there is no change. At most 100 pacts are compared, 4 files at a time, each of at most 2 MiB (the
  githost's text limit), for 10 seconds, and at most 1000 states named; `leftOut` names the rest with the
  reason. The files are the repository's own, so one that is no pact is left out, never an error.
- **The fold's base.** `commits`, `changes` and the diffs read the fold against a base: main as the
  fold took it, that is main's commit on the fold. Where another source contains main the fold names
  none; an open request is then read against main's head now, and one that ended against the head the
  fold found, kept on the request's main source (`release_request_source.head_sha`): main now may hold
  the fold itself, and a merged request keeps answering what it merged (qits-5176). A request that
  kept no such head, a legacy row (`V0049`) or one from before qits-3381, is read as Java read it,
  against the release before it: the newest fold main took before the request ended, or the release
  commit on it. With no release before it the base is the empty tree: `changes` lists the whole tree
  and `commits` says it cannot tell. `baseTag` is the version of the release whose commit the base is
  (qits-5227), null when it is no release's commit. One function, `baseOf` in
  `internal/requests/changes.go`, decides it, for the approval requirements and the threads' anchors
  too. So an open request's base may move while its fold stays; its requirements are then read again
  (qits-5220).
- `commits`: `sources` are the fold's sources with the commit the fold took for each, not each
  ref's head now. A source another one contains has no `tipSha`: the fold took no commit for it. The
  request's own `sources[].headSha` names the head the last fold found on every source, a contained
  one too (qits-5178). A fold parent is `SOURCE` or `UNMATCHED`: every fold is rebuilt from the
  sources, so there is no `PREVIOUS_FOLD`. Past the githost's cap (1000) `detail` says the list is
  cut.
- `changes` also carries `total`, and the diffs `truncated`, as the githost answers them.
- The submodule reads pass the githost's answer through: the githost follows the chain from the
  path to the submodule, with Java's sentences.
- The sentences say "what it was folded onto" where Java says "the previous release".
- A githost that does not have the repository is 404, one that refuses the read (a bad path) 400,
  and one out of reach 503.
- The list's `state` filter takes this service's states, or `all`; an unknown word is 400. Without
  it the list holds the open requests.
- A project's list for a project id that nobody has is an empty list, not 404. An unknown slug or
  name is 404.
- A request carries its fold's gates (`qualityGates`), `buildVerdict` (new) and approval fields;
  no release fields yet. The automations are read with `GET …/{requestId}/automations`.
- `GET` on one request (by the repository or by the project, with its qualified id) also answers
  `checkout` beside `request`: the volume, the worktrees and every step run, newest first, each with
  its state, lease id, the MB its lease asks for (`memoryMb`) and the target it was placed on
  (`targetName`). One read follows a request with no CLI:
  `GET /release/api/projects/{projectId}/release-requests/qsysl-rr-1`.
- `POST …/release-requests` takes `changes` (the dependencies a bump moves) from `qits:system`
  only: qits-maintenance asks for a request that carries an owed bump this way; anyone else is 403.

## Names in the place of ids

A path takes a name where it takes an id (qits-4393). `API.named` puts the ids in its place
before an operation runs, so each check of who may do what sees ids only: a name passes no check that
its id fails. The rules are in `internal/requests/names.go`:

- **`{projectId}`**: the slug, the name or the id. The requests hold ids and slugs; for any other
  name the service reads the slugs and names of qits-projects (503 `PROJECTS_UNAVAILABLE` without
  it). A project that no request or branch has goes on by its slug: its lists are empty.
- **`{repoId}`**: the name or the id. The githost says who has a name now, because a request can
  still have the old one for some minutes, and that of a deleted repository for good. `-` is the
  repository of the request.
- **`{requestId}`**: the qualified id (`qits-ci-service-rr-12`) in any case, the id, or the start of
  the id. `open` is the repository's only open request, and `-`, on a step's routes, the request of
  the step.
- **`?project=`** on the repository routes narrows the names to one project.

The githost's row of a repository names its project by the slug. The project's id, which a request is
stored with and a caller's token names, comes from the repository's own requests and branches, else
from qits-projects by that slug: the first request of a repository is 503 `PROJECTS_UNAVAILABLE`
without it, and 409 when neither knows the project. That is the one read of a project's id
(`projects.Client.ProjectID`, qits-4962). A pushed branch is then not recorded, and a warning says so.

The answers name a thing by its readable id alone (qits-4928): a request by `qualifiedId`, a project by
`projectSlug`, a repository by `repoName` or `repository`, a target by `targetName` or `node`. Where a
name is not known the answer says so with null, with `""` in a step's `repository`, and with the
repository's id in a branch delivery's `repository`. One technical id stays beside a readable one: `projectId`
of `GET …/branch-deliveries/family`, by which qits-projects finds the project of an old row without a
slug. A step's `logPath` holds the ids, as a path that every caller can follow as it is.
`internal/apispec` (`TestNoAnswerNamesAThingByItsTechnicalID`) has the list of the ids an answer may have.

A name that nobody has is 404 and the message has it; a name of several is 409 and the message has
the choices. A text that has not the form of a name goes into no query and no call: it is 404. With ids alone the service asks nobody.
`mergedSha: current` approves or declines the fold the request is on when the call arrives, and the
fold's own sha is stored; without `mergedSha` the call stays a 400.

`x-qits-action` in `docs/openapi.yml` makes an operation a command of the qits CLI
(qits-integrations-golib, `actions`).

## Who may do what

- **A caller proves itself with an idp bearer** (`Authorization: Bearer`), checked by
  qits-integrations-golib `auth`.
- **Most routes admit** `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:system` and
  `qits:agent`.
- **Narrower or wider routes**, as in Java: approve and decline do not name `qits:system` (the guard
  admits it all the same, below); the gate
  overrides (`upstream-overrides`, `automations/waivers`) admit people, admin agents and `qits:desk` only; the
  deploy hold admits people, `qits:desk` and `qits:agent`; the repository's list and `commits` also
  admit a CI step's `qits:ci-run`.
- **`qits:system` may use every API** (owner ruling, qits-3092), so the guard admits it everywhere.
- **An admin agent is the equal of a person with `qits:admin`** (owner, 2026-12-27, qits-5558): its token has the
  `context_kind` `workspace-admin` and the roles `qits:agent` and `qits:admin-agent`. In every project it
  satisfies an approval requirement that admits `person`, on its own work too, although `admits` names
  `person` alone; it waives, overrides, resolves any thread, withdraws a tagged request, relocates past a
  node's bound, ignores a parity entry, and makes, imports and exports the signing key. What it did is recorded under its token's
  subject, and its agent id where the record has one, an approval with the role `admin-agent`, the signing key
  under `agent:<its id>`: never as a person. A withdrawal of a tagged request and a forced move are logged with
  the same name. An ordinary agent and
  the desk have none of this from it. `Caller.Admin` (`internal/requests/approvers.go`) is the one check.
  **Before a rollback to a version without qits-5558** look for open requests that an admin agent declined
  (`GET …/approvals`: `DECLINED` with the role `admin-agent`): that version ignores its decisions, so it asks
  again for an approval the agent gave, but releases a request the agent declined once a person approves it.
- **Bound callers**, as in Java: an agent (`qits:agent` without a wider role) acts only in the
  project of its `project` claim (`*` covers all), and opens, joins or moves only branches its
  `git_refs` cover. In another project (qits-5047, not in Java) it opens and joins with such a
  branch, reruns a request that carries one, and withdraws a request that carries no branch but
  those and main; every other write there is refused. `main` never counts as its own there, nor does
  a pattern that covers every branch. The delivery desk (`qits:desk` without a wider role) never
  opens or joins; it moves any source. Within the caller's own
  project, priority and withdraw check no branch. `internal/requests/rules.go` holds one rule per
  write, each naming its Java method.
- **An agent without a `project` claim** (absent, null or blank; qits-5427) is held to its items, not
  to a project: in any project it may do what an agent with the claim may do in its own, when the
  branch it opens or joins with, or the request it acts on, is or carries a branch its `git_refs`
  cover. `main` and a pattern that covers every branch do not count; without such a branch every
  write is refused, and so are the parity writes, which are about no request. It withdraws a request
  that carries others' branches too. Kind `workspace` or `workspace-admin` holds the approval role
  `agent` on a request that carries its branch, and on no other; the authors stay excluded. The
  token's `context_kind` is `workspace`, `workspace-admin`, `project-agent`, `named-agent`,
  `refinement` or `desk-session`; any other token without the claim is refused, and so is one whose
  claims `agent` and `agent_id` differ.
- **One delivery desk serves every project** (qits-5058): that of the project with the slug `qits`
  (`internal/requests/platformdesk.go`). Its token carries `qits:desk`, no wider role and that
  project's id as its `project` claim; the id is read for each request of a desk, and while it cannot
  be read (no request or branch of `qits` is known, or the read fails) the desk is held to its own
  project and approves nothing. A token with `qits:desk`, no wider role, no `project` claim (absent,
  null or blank) and the `context_kind` `desk-delivery` is that desk too (qits-5426); it needs no
  read of the id. The desk approves in every project what `front_desk.delivery.approves` of
  `qits`'s own `.config/qits/project.yml` lists; without a readable list, nothing. What another
  project's file says of its desk is ignored, and another project's desk approves, waives and
  overrides nothing. Requirements keep the approvers they were read with for the fold: a list that
  changes counts from the next fold on. Authors stay excluded where a requirement excludes them.

## Direct ingress (qits-3260)

With `tls: wildcard` in `.config/qits/deployments.yml` the deployer hands the service the platform
certificate (`QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`) and its names (`QITS_SERVED_HOSTS`). With
both files set, the service serves its own host, with no edge in front of it (qits-integrations-golib
`tlsserve`, `auth.Normalizer`, `cors`; `internal/ingress`):

- **TLS on 443**, HTTP/2 offered. A TLS request for a name not in `QITS_SERVED_HOSTS` gets 421.
  Port 8080 stays and serves everything. Callers reach 443 directly (`ingress: direct`, the only
  mode), and qits-dns points the name at the service.
- **The gate**, on 443 and on 8080. Every credential form arrives at the routes as
  `Authorization: Bearer <JWT>`: Bearer JWT is checked offline; Bearer or Basic `qits_tok_` (an
  agent's or the CLI's `QITS_TOKEN`, a CI run's token) is introspected at idp with the service's own
  client; a Basic client id and secret is spent at idp. A refusal is 401 with a Bearer and a Basic
  challenge; idp out of reach is 503 with `Retry-After`. `X-Qits-*` headers pass only with a
  `qits:system` JWT. The rules under "Who may do what" still apply behind the gate.
- **Open without a credential**: `/release/q/health`, `/live`, `/ready` and `/started` (exact
  paths), and `/release/api/step-report`, which checks a step's nonce itself ("The full report").
  Nothing else, `/release/q/openapi` included. A credential that is
  presented is always checked.
- **CORS** with the rules the retired edge used: https pages under `QITS_DOMAIN` with credentials, loopback pages
  without; a preflight is answered before the gate.

Without the certificate nothing of this is on, and the service behaves as before. One certificate
file without the other, or a pair that does not load, stops the start. Settings turn parts off
without a release: `QITS_INGRESS_TLS_ENABLED=false` (all of it), `QITS_INGRESS_AUTH_ENABLED=false`
(the gate), `QITS_INGRESS_CORS_ENABLED=false`. `ingress_test.go` runs the whole service from its
environment and takes each caller's credential form through the gate on both ports.

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_RESOURCE_DB_*` | Required. The service's own database. |
| `QITS_RESOURCE_EVENTSTREAM_*` | Required. The eventstream outbox's database. |
| `QITS_RESOURCE_IDP_URL`, `_CLIENT_ID`, `_CLIENT_SECRET` | Required (the URL, or `QITS_DOMAIN`). The service's idp client; it gets its own bearer with them. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | The plain and the TLS listen address. Default `:8080` and `:443`. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`, `QITS_SERVED_HOSTS` | Set by the deployer for `tls: wildcard`: see "Direct ingress". |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_AUTH_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | Turn parts of direct ingress off. Default `true`. |
| `QITS_RELEASE_DB_RETRY_DEADLINE` | How long a database call waits out a database that is not there yet. Default `15s`; `15S` and `PT15S` work too. |
| `QITS_RELEASE_GITHOST_URL` | The githost's origin. Default `https://githost.qits.<QITS_DOMAIN>`; with neither the start stops. |
| `QITS_RELEASE_PROJECTS_URL` | qits-projects' origin, for the tickets of unattended review threads. Default `https://projects.qits.<QITS_DOMAIN>`. |
| `QITS_RELEASE_FOLD_INTERVAL` | How often owed folds are tried again. Default `30s`. |
| `QITS_RELEASE_STALL_PENDING`, `_READY`, `_RELEASED` | How long a request may stand in PENDING or FOLDED, in READY and in RELEASED (without a deploy hold) before `ReleaseRequestStalled` announces it. Default `2h`, `1h` and `1h`; `0` turns that check off. |
| `QITS_DOMAIN` | Required. A step's registries, its git address (`https://githost.qits.<domain>`) and its image registry derive from it. |
| `QITS_GO_MODULE_PREFIX` | What the platform's own Go modules start with, as the sources' `go.mod` files carry it. Default `qits.<QITS_DOMAIN>`. Set it (the same in qits-artifacts-goservice) on a platform whose domain is not the sources': modules are published, bumped and checked under it, a step is told it by the same name, and `GONOSUMDB` names it and `qits.<QITS_DOMAIN>`. No address of this platform follows it. Its domain is the sources' domain, so it also names the registry their `package-lock.json` files carry, `https://registry.<prefix>/` (qits-4826): the lockfile check and the dependency bump take that host beside the platform's own, and every `npm ci` fetches from the platform's own whichever of the two a lock names. It must be `qits.` and a domain name; any other value, a blank one too, stops the start. |
| `QITS_SYSTEM_URL` | qits-system's origin. Default `https://system.qits.<QITS_DOMAIN>`. |
| `QITS_RELEASE_STEP_INTERVAL` | How often the standing checkout follows its volumes and steps. Default `10s`. |
| `QITS_RELEASE_STEP_START_TIMEOUT` | How long a step's lease may stay granted on a target and not start before it is ended and asked for again. Default `900s`: a cold pull of a step image on a slow target can take minutes. |
| `QITS_RELEASE_CONTAINER_IDLE_CAP` | How long a request's container may idle at the memory floor (at a gate, an upstream wait, between its steps, between the build and the release) before it ends; the request gets a new one when it can run. Default `60m`. A kept container holds its node's request place. |
| `QITS_RELEASE_SHARED_BUILDERS` | The targets whose image builds use the node's one shared BuildKit, comma-separated: `*` is every target, `none` is none. Default `workstation`. Elsewhere each request builds with its own (qits-5447). |
| `QITS_RELEASE_NODES_URL` | nodes-control's origin, for the shared image builders ("The shared image builder of a node"). Default `https://nodes.<QITS_DOMAIN>`. |
| `QITS_RELEASE_PREPARER_EXECS` | The most commands one preparer runs at once, for all requests on its target. Default `4`, from 1 to 64; any other value stops the start. |
| `QITS_RELEASE_CONFINE_GIT` | Whether the checkout steps have the kernel hold git to the worktree (`docs/release-dsl.md`, "The volume"). Default `true`. If confined git breaks checkouts, `false` turns it off with no release, for every step that starts after the redeploy: `echo false \| qits deployments settings set --application qits-release --environment dev --key QITS_RELEASE_CONFINE_GIT && qits deployments redeploy --application qits-release --environment dev`. |
| `QITS_RELEASE_TOOLS_IMAGE` | The step image, under `qits/build-images/` with a tag or a digest, that holds this service's binary: the image of every request container and preparer, whose first process is the step daemon, and of the checks that read the worktree (`internal/tool`). A step that names another image fails when it is planned. Default `qits/build-images/release-tools:latest`, which each request resolves to a digest once, as qits-ci does with its step images. Set it only to override: a fixed version tag breaks once the registry collects it. |
| `QITS_RELEASE_SEALING_KEY` | Optional, secret. 32 bytes in base64 (`openssl rand -base64 32`) that seal the signing key at rest. Without it the signing-key doors answer 503 `sealing-key-missing`; a value that is not 32 bytes of base64, or that does not open the stored check value, stops the start. Never change it once a key is stored. |
| `QITS_TELEMETRY_ENDPOINT` | Optional. Where logs, traces and metrics go; without it nothing is exported. |

A missing required setting stops the start, with an error that names it. There is no flag that
lets the service start without them.

Events name the publisher `qits-release-service`, fixed.

## Run it

The deployer injects every setting. To run it by hand, give it two Postgres databases and an idp
client:

    QITS_RESOURCE_DB_URL=postgres://… QITS_RESOURCE_EVENTSTREAM_URL=postgres://… \
    QITS_RESOURCE_IDP_URL=https://idp.qits.<domain>/idp \
    QITS_RESOURCE_IDP_CLIENT_ID=… QITS_RESOURCE_IDP_CLIENT_SECRET=… \
    go run .

The image: `docker build -f docker/Dockerfile .` (the Dockerfile says which build args and secrets
it takes).

## Building and tests

    go vet ./... && go test ./...

- No test skips (owner ruling): a test runs or fails. The tests that need Postgres start an
  embedded one per package with qits-integrations-golib's `pgtest`. They need `QITS_DOMAIN` and
  go's credential for qits-mirror (`GOAUTH`, unset means netrc); see `pgtest` in
  qits-integrations-golib's README.
- The contract tests link libpact_ffi (CGO): `CGO_LDFLAGS=-L<dir> LD_LIBRARY_PATH=<dir>`; see
  qits-integrations-golib's README.
- `run_test.go` starts the whole service and checks that each missing setting stops the start.
- `internal/api` tests every route: no bearer 401, a wrong role 403, each named role and
  `qits:system` reach the route. It also drives the served APIs end to end.
- `internal/requests` tests the operations, the fold, the fold's reads and the listener against a
  fake githost (`testkit.Githost`), which speaks the githost's wire and keeps a commit graph;
  `Answer` fixes what one read answers. `internal/store` tests the queries.
- The queries are `internal/store/queries/*.sql`; run `sqlc generate` and commit the result.
- The schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration. A deploy is start-first, so a migration runs beside the previous binary, which may be
  rolled back to on the new schema: it drops only what that binary no longer names, and one that
  takes an exclusive lock sets a `lock_timeout` first (`V0053`).
- **Rolling back past lent worktrees** (qits-4251): a version before `V0052` knows no `LENT`. Stop
  this one, run the two statements in the comment of `migrations/V0052__lent_worktree.sql` on
  `qits_release`, then start the older one; without them no lent release publishes. A version
  before `V0051` does not run on this schema.
- **Rolling back past qits-5764**: an older version has no `GET /release/api/nodes`. A
  qits-maintenance that reads it counts the 404 as busy and opens no dependency bump until this
  service is forward again or qits-maintenance is rolled back too. Nothing is lost: the bumps stay owed.
- **Rolling back past qits-4717**: an older version plans the step `fetch the qits CLI` again. It
  needs the setting `QITS_ARTIFACTS_CLI_PACKAGE` and the column `release_pipeline.cli_version`, which
  this one only reads, for `GET pipelines`. A `build and test` of an app, a `publish package` or a
  `run screenshot-baselines` that this version planned and the older one starts fails with "no
  version is pinned": run it again.

## Contracts

Declared in `.config/qits/release.yml` and checked by qits-integrations-golib's `contracts` package
from `internal/contracts`:

- **This service's own pacts.** The idp calls of `auth`, the publish and the listener's catch-up
  reads of `eventstream`, and the githost calls of `internal/githost`, built from the githost's Go
  golden masters (`qits.<QITS_DOMAIN>/qits-githost-golden-masters`). `TestOwnPacts` writes
  `pacts/`; `TestEveryCallHasAPact` fails on a call no pact covers. The githost's file diff
  (`…/commits/{sha}/diff`) has no row: the githost recorded it only without a parent (and without
  `oldPath`, which the review threads' anchors send for a rename), and this service always sends
  one. The work API calls of `internal/projects` (an unattended review thread's ticket and comments)
  are built from qits-projects-goservice's Go golden masters (`qits.<QITS_DOMAIN>/qits-projects-goservice-golden-masters`).
  The calls to nodes-control (`internal/nodescontrol`) are built from a committed copy of its
  golden masters, `internal/contracts/foreign/nodescontrol`: it is of the project nodes (qits-5177).
- **The OpenAPI document**, `docs/openapi.yml`: the release part of the Java qits-projects
  document, moved to `/release/api`, and the reads that are new here. Served at
  `/release/q/openapi`. `TestOpenAPI` holds it to the routes, and qits-ci's golden-master coverage
  gate (qits-1940) holds `golden-masters/` to its operations: every one has a golden master.
  A request's states are its enum `ReleaseRequestState`, which `internal/apispec` holds to
  `requests.AllStates`. It is `x-qits-raw`, unlike the other enums: after a rollback a state only
  the newer version has is answered as stored, not as a 500 (qits-5217).

- **The golden masters**, `golden-masters/` (`contracts.golden-masters`, published as the Maven
  `eu.wohlben.qits:qits-release-golden-masters`, the npm `@qits/release-golden-masters` and the Go
  module `qits.<QITS_DOMAIN>/qits-release-golden-masters`): this
  service's answer to every operation of `docs/openapi.yml`, in provider states that write real rows
  (qits-3669).
  - `internal/contracts/states_test.go`: the states qits-landing-app and the qits CLI name, for the
    reads they make (`getReleaseRequest`, `getProjectReleaseRequest` with its placement in the two
    release memory states (qits-3961) and while an automation runs (qits-5146), `getReleaseRequestStepLog`, `listShadowPairs`,
    `getShadowSummary`, `listProjectReleaseRequests`, `listReleaseRequests`, `listProjectLastReleases`), written straight into the tables at fixed
    ids and instants (the Java request, its repository and project and the target at the ids the
    consumers' stand-ins used). Each state's own repository reads `listShadowPairs?repoId=`; the
    whole run's read, with no `repoId`, has states of its own ("a shadow run with …"), since a
    consumer finds one recording per state and operation. The same states also hold the checkout's
    reads, the QA rerun of a failed build, a finalized request's approvals and artifacts, and the
    refusals of a thread on a request with no fold and of a deploy hold on a finalized request.
  - `internal/contracts/flows_test.go`: the rest of the API, each state made the way the service
    makes it, through its own API against the test's githost, as a person's sign-in that also holds
    `qits:system`: a branch to open a request with (and a repository without a short slug, 409), a
    folded request with two branches (its reads, its sources' writes, withdraw, the deploy hold, a
    thread, and the 409s of an upstream override and a publish rerun), a request held by a building upstream
    request (its override) and the same request with its gates read (its upstream gate PENDING,
    the upstream's qualified id its one check), a request waiting for a
    person's approval, one with a review thread and one with that thread resolved (opened again),
    one carrying a dependency bump with a failed automation, a pipeline runner's build, a finalized release whose steps were kept from its fold (qits-4253), a merged
    request that still answers its commits and changes (qits-5176), a request on a released version
    whose changes take two pages (qits-5227), three whose fold changes contracts, none or one that
    cannot be read (qits-5227), a folded request with a branch
    merged into another one and an automation's commit as its fold (qits-5178), one in state
    SOURCE_MISSING, a branch of which left the githost before it folded again (qits-5217; its QA rerun is a 409, qits-5232), and an unknown request id (the 404 of every request
    read and of two writes). Only what another component decides, a build's verdict or an
    automation's run, is written straight into its table.

  `golden-masters/index.json` declares the interactions; `TestGoldenMasters` replays them and
  holds the answers to the committed files (rewrite them with
  `QITS_GOLDEN_UPDATE=true go test -run TestGoldenMasters ./internal/contracts/`).

  Beside each answer is the payload of every event the request publishes
  (`<operationId>.<Event>.json`). The events no request publishes are recorded in
  `golden-masters/events/` by the scenarios of `internal/contracts/scenarios_test.go`, which drive
  the service's own passes: a release (also with its deploy held), a stall, an approval that became
  required, and a fold that conflicts or misses a branch. The services that listen for these events
  build their message pacts from the recordings (qits-5244).

- **The consumers' pacts.** `contracts.provider` is `qits-release-service`: qits-landing-app and
  the qits CLI (qits-platform-access-monorepo) publish their pacts under that name, built from these
  golden masters, and `TestConsumerPacts` verifies every one a deployed or rollback version of a
  consumer was built against (fetched with `qits artifacts fetch deployed-pacts`, or from
  `QITS_DEPLOYED_PACTS_DIR`), in the provider states above, as the same person's sign-in. An event a
  consumer reads is published again, and that payload is held to the pact.

Rewrite the pacts with `QITS_GOLDEN_UPDATE=true go test ./internal/contracts/`, and review the diff.

### The `@contracts/<application>` bundle a release publishes

Every repository's release, not only this service's, publishes a docs bundle at
`@contracts/<contracts.application>` (`internal/publish/contracts.go`), from the release commit:

- `golden-masters/`, from `contracts.golden-masters.from`, beside the golden-masters packages;
- `entities.json`, from `contracts.entities`, and `database/` with its `index.json`, from the
  generated diagrams under `contracts.database`;
- `excluded-calls.json` (qits-3877), from `contracts.excluded`: the repository-relative path of the
  committed file its contract guard writes (`docs/excluded-calls.json`, `{"formatVersion":1,
  "repository", "guard":"go|java", "excluded":[{"kind","name","reason","where","count","stale"}]}`).
  A path outside the tree, one that is no file at the tag, a file that is not that format version 1,
  or the key without `contracts.application` refuses the release;
- `contracts.json`: the packages and the versions they stand at, and, when the repository declares
  `contracts.excluded` or exclusions under `contracts.mirror.excluded`,
  `"excluded":{"callSites":<entries of excluded-calls.json, or 0>,"mirror":[{"provider","operation","reason"}]}`,
  the mirror rows read as the pact parity check reads them, sorted, with `"operation":"*"` for a
  provider excluded whole.

Every file but `contracts.json` and `database/index.json` is held to its digest at the tag, as the
packages are. A repository with no golden masters still gets the bundle when it declares
`contracts.excluded` (a consumer-only repository, such as qits-landing-app or the qits CLI): then
it holds no `golden-masters/` and `contracts.json` lists no packages. Mirror exclusions alone give
no bundle, since the landing UI and ui-builder still expect golden masters in one; they only ride
along in `contracts.json` when the bundle exists for golden masters or `contracts.excluded`. A
bundle that carries an excluded calls file or mirror rows is published on every release, not only
when a package moved.
