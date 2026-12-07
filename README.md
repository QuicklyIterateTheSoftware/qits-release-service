# qits-release-service

The qits-release service (epic qits-3367). It owns release requests and runs them. It replaces the
release code of the Java qits-projects, the release automations of qits-maintenance, and qits-ci.
The goal: a new push builds at once, because the checkout and the dependencies are already there.

**This is the skeleton (qits-3374).** The service starts, migrates its databases, checks every
caller's roles as the Java release APIs do, and answers each route with 501 until the feature that
implements the route lands. Its database is still empty (qits-3375 adds the request model).

It deploys as the application `qits-release` at `release.qits.<domain>`, API base `/release/api`.

## The rulings that shape it

Owner rulings of 2026-12-07, in short (the epic has the full text):

- **Built beside the old flow.** Nothing is ported or imported: a fresh database and no request
  history. The Java release code stays until it is removed as a whole.
- **New names**, so both flows can share a repository: a request is `<short slug>-rr-<n>`, numbered
  from 1 (for example `qrels-rr-1`), and release branches are under `rel/`, never `release/`.
- **A standing checkout per request.** A volume on one runner node is kept for the whole life of the
  request, with one worktree per source branch and one per automation.
- **Memory leases.** Checkout and dependency steps run without a lease. Only build steps lease
  memory, in units of 1 MB, as the release DSL declares; qits-system keeps the pool.
- **The fold is made in the githost**, through its merge API.
- **Shadow run by toggle.** While a toggle in qits-toggles is off, the service mirrors every Java
  request and stops before the tag: no tag, no `SCMRelease`, no publish, no deploy, and its events
  carry a prefix. Turning the toggle on makes it the real flow.

## Routes

The release APIs of the Java `qits-projects-service`, with the same sub-paths and roles under
`/release/api` in place of `/projects/api`, so a consumer only swaps the base. `internal/api` holds
them as one table per Java controller, each route with the roles of its `@RolesAllowed` and the
feature that implements it.

| Routes | Count | Feature |
|---|---|---|
| `…/repositories/{repoId}/release-requests` (create, list, get, sources, move, withdraw, commits, changes, diffs, dependency changes), `…/projects/{projectId}/release-requests…`, `…/branch-deliveries` | 16 | qits-3375 |
| `…/{requestId}/approve`, `/decline`, `/approval-eligibility`, `/approvals`, `/pipeline/{phase}/rerun`, `/upstream-overrides` | 6 | qits-3377 |
| `…/{requestId}/automations/{kind}/runs`, `…/automations/waivers` | 2 | qits-3378 |
| `…/{requestId}/deploy-hold`, `…/{requestId}/artifacts` | 2 | qits-3379 |
| `GET /release/q/health/ready`, `…/live`, `…/started`, `GET /release/q/openapi` | | |

A route checks the caller first: no or an invalid bearer is 401, a token without one of the route's
roles 403, and the idp out of reach 503. Then it answers 501:
`{"message": "Not implemented yet: qits-3375 brings this route.", "code": "NOT_IMPLEMENTED"}`.

## Who may do what

- **A caller proves itself with an idp bearer** (`Authorization: Bearer`), checked by
  qits-integrations-golib `auth`.
- **Most routes admit** `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:system` and
  `qits:agent`.
- **Narrower or wider routes**, as in Java: approve and decline do not name `qits:system` (the guard
  admits it all the same, below); the gate
  overrides (`upstream-overrides`, `automations/waivers`) admit people and `qits:desk` only; the
  deploy hold admits people, `qits:desk` and `qits:agent`; the repository's list and `commits` also
  admit a CI step's `qits:ci-run`.
- **`qits:system` may use every API** (owner ruling, qits-3092), so the guard admits it everywhere.
- What a role alone cannot say (a person check, a desk bound to its project) comes with each route's
  feature.

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_RESOURCE_DB_*` | Required. The service's own database. |
| `QITS_RESOURCE_EVENTSTREAM_*` | Required. The eventstream outbox's database. |
| `QITS_RESOURCE_IDP_URL`, `_CLIENT_ID`, `_CLIENT_SECRET` | Required (the URL, or `QITS_DOMAIN`). The service's idp client; it gets its own bearer with them. |
| `QITS_HTTP_ADDR` | Where it listens. Default `:8080`. |
| `QITS_RELEASE_DB_RETRY_DEADLINE` | How long a database call waits out a database that is not there yet. Default `15s`; `15S` and `PT15S` work too. |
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
  `qits:system` 501.
- The schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration.

## Contracts

Declared in `.config/qits/release.yml` and checked by qits-integrations-golib's `contracts` package
from `internal/contracts`. While every route answers 501 only this is declared:

- **This service's own pacts.** Every outbound call is a library's: the idp calls of `auth` and the
  publish of `eventstream`. `TestOwnPacts` writes `pacts/`; `TestEveryCallHasAPact` fails on a
  call no pact covers.
- **The OpenAPI document**, `docs/planned/openapi.yml`: the release part of the Java qits-projects
  document, moved to `/release/api`. Served at `/release/q/openapi`. `TestOpenAPI` holds it to the
  routes. It is not `docs/openapi.yml` yet, because qits-ci's golden-master coverage gate
  (qits-1940) refuses a release whose `docs/openapi.yml` has an operation with no golden master.

Golden masters, a provider name for the consumers' pacts, `docs/openapi.yml` and its `@apidocs`
artifact come with the routes.

Rewrite the pacts with `QITS_GOLDEN_UPDATE=true go test ./internal/contracts/`, and review the diff.
