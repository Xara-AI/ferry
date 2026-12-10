# ferry v0.2: multi-tenant readiness

v0.1 is proven live (2026-12-10): project setup, deploy key, server key, host
key confirmation, a full first upload, preview, the GitHub webhook and an
incremental auto deploy all worked against a real cPanel host. Tag the current
`main` as **v0.1.0 before starting** this work.

v0.2 makes ferry safe and practical to run behind a front end that serves
several customers (Xara's client dashboard is the first one). Every item below
is a general feature, useful to any ferry operator, and must be documented and
designed that way: no Xara-specific names, payloads or behavior in this repo.

The non-negotiable constraints in `CLAUDE.md` still apply. Where an item below
needs to relax one, it says so explicitly.

Work in this order; each item is its own commit (or a few), with tests, and
the README updated in the same commit.

---

## 1. Project pause

A switch that stops a project from deploying, without touching its setup.
Uses: a code freeze, maintenance, or a front end suspending a customer.

- Project gains `paused` (bool, default false) and `paused_reason` (string,
  optional, up to 200 chars). Settable with `PATCH /v1/projects/{p}`; both
  are returned on every project response.
- While paused:
  - `POST .../servers/{s}/deploy` answers **409**
    `{"error": "project is paused", "reason": "<paused_reason>"}` and creates
    no deployment.
  - The GitHub hook answers **200**
    `{"ok": true, "paused": true, "reason": "...", "deployments": []}` and
    creates no deployment (a non-2xx would only make GitHub show a failure
    the operator chose on purpose). Log it at info level.
  - Deployments already **queued** for the project when it gets paused fail
    at the moment they would leave the queue, with `failed_step: "queue"`
    and error `project paused`. A deployment already past the queue runs to
    the end (stopping mid-transfer is worse than finishing).
  - Preview, test, branches, commits and every read keep working.
- Unpausing has no side effects: nothing missed while paused is replayed.
- Migration `0002`. Store, API, README (projects section and a short
  "Pausing a project" note).

## 2. Signed notifications

Any receiver that acts on a notification (billing, CI, audit) has to be able
to tell a real one from a forged one.

- Notification gains an optional `secret` (write-only like `url`: accepted on
  create/patch, never returned except as `"****"` when set, `""` when not;
  16+ characters when set; `"secret": ""` on patch removes it).
- Every delivery, test included, carries:
  - `X-Ferry-Event: deployment.succeeded` (the event name)
  - `X-Ferry-Delivery: <delivery id>` (unique per delivery, stable across its
    retries, see item 3)
  - `X-Ferry-Signature-256: sha256=<hex>` when a secret is set: HMAC-SHA256
    of the exact raw body with the secret, the same scheme GitHub uses, so
    existing verification code works unchanged.
  - `User-Agent: ferry/<version>`
- Discord-format notifications get the headers too (harmless; Discord ignores
  them).
- README: a "Verifying deliveries" section with a 10-line example in a common
  language (PHP or Python) using constant-time comparison.

## 3. Reliable delivery

Today a delivery is tried twice inside the `notify` step and then only noted
in the deployment log. A receiver that is down for a minute loses the event
for good. Make delivery durable and asynchronous.

- New `deliveries` table: id, notification id, deployment id, event, payload
  (the exact body, so a retry sends identical bytes and the signature stays
  valid), attempts, next attempt at, last HTTP status, last error, delivered
  at, created at.
- Emitting an event inserts one delivery per matching enabled notification
  and returns immediately. The `notify` step (and the final notification in
  `finish`) only records "queued N deliveries"; a deployment never waits on a
  receiver and never fails because of one.
- A background worker (started by `ferry serve`, stopped cleanly on shutdown)
  sends due deliveries. Schedule after a failure: 30s, 2m, 10m, 30m, 1h, then
  give up (6 attempts in total, about 1h45m). A 2xx is success; 4xx other than
  408/429 is a permanent failure (no further retries); network errors, 408,
  429 and 5xx are retried. Respect `Retry-After` on 429/503 when it asks for
  less than the next scheduled wait.
- Delivery outcome is still written to the deployment's log as it happens
  ("delivered to discord #deploys", "gave up on billing hook after 6
  attempts: HTTP 502").
- Deliveries survive a restart: on start, due and overdue ones are sent.
- API (admin):
  - `GET /v1/notifications/{id}/deliveries?limit=&before=` newest first, same
    paging shape as deployments, each with status (`pending`, `delivered`,
    `failed`), attempts, last status/error, timestamps. Payload is not
    returned in the list.
  - `POST /v1/deliveries/{id}/redeliver` sends the stored payload again now,
    as a new delivery with a new delivery id (receivers that dedupe on the
    deployment id, which is in the payload, are unaffected).
- Retention: deliveries are pruned together with the deployment they belong
  to (`log_retention`), and delivered ones older than 30 days in any case.

## 4. Caller-supplied attribution

A front end deploys with one token for many people; history should name the
person, not the token.

- `POST .../servers/{s}/deploy` accepts an optional `triggered_by` (string,
  up to 100 chars, printable). When present it is stored as given and
  returned as `triggered_by`; the token's name is stored separately as
  `token` on the deployment (new column) so the audit trail keeps both.
  Without it, behavior is unchanged (`triggered_by` = token name).
- Shows in the log's "queued" line and in notification payloads.

## 5. Isolated builds

Build commands run as `sh -c` on the ferry host, as the ferry user. Anyone who
can set a project's build commands can therefore read `ferry.db` (every private
key, every secret) and every other project's checkout. Fine for a single
trusted operator; unacceptable once projects belong to different customers.
This is the one item that may relax the "git only" runtime constraint, and
only when the operator opts in.

Requirements, whatever the mechanism:

- A build sees **only** its own checkout (read-write) plus a writable temp
  dir. No access to the data dir, the database, `known_hosts`, keys, other
  projects' mirrors or checkouts, or the ferry binary's environment
  variables. The `FERRY_*` build variables from the README are still passed.
- Network access stays available (composer, npm, pip need it).
- CPU, memory and wall-clock limits, configurable in `ferry.yaml`
  (defaults: 2 CPUs, 2 GiB, the command's own timeout).
- The toolchain comes from an image or root filesystem, chosen per project
  (`build_image` on the project, with a global default in `ferry.yaml`), so
  one project can build with PHP 8.3 and another with Node 22 without the
  operator installing either on the host.
- Cancel and timeouts kill the whole build, nothing keeps running after.
- Output streams into the deployment log exactly as today, redaction
  included.

Configuration:

```yaml
builds:
  isolation: none        # none (today's behavior) | container
  runtime: podman        # podman | docker, when isolation is container
  default_image: "docker.io/library/php:8.3-cli"
  cpus: 2
  memory: 2g
```

- `isolation: none` keeps v0.1 behavior and stays the default, so a single
  operator upgrading notices nothing.
- `isolation: container` runs every build command of a deployment in one
  throwaway container (created at the start of the build step, removed at
  its end, success or failure), with the checkout bind-mounted at `/build`
  as the working directory and nothing else mounted.
- Recommended mechanism: rootless **podman** (no daemon, no root), driven
  through its CLI like ferry drives `git`. Document that inside a Proxmox
  LXC this needs the container's `nesting` feature (and usually `keyctl`)
  enabled, with the exact `pct set` line. If you find podman cannot work in
  an unprivileged LXC, stop and say so with the error, rather than falling
  back silently to `none`.
- Startup check: with `isolation: container`, `ferry serve` verifies the
  runtime is installed and can start a container; if not it logs a clear
  error and **refuses builds** (deployments of projects with build commands
  fail at the build step with that error). Projects without build commands
  keep deploying.
- `GET /v1/version` (or a new `GET /v1/capabilities`) reports the build
  isolation mode, so a front end can decide whether to offer build commands
  to its users.

Tests: unit tests for the command construction (mounts, limits, env), and an
integration test that runs only when the runtime is available (skipped
otherwise, like any test needing external tools) proving a build cannot read
`<data_dir>/ferry.db`.

---

## Out of scope for v0.2

- Atomic (release directory) transfers.
- Multi-tenancy inside ferry itself (accounts, per-tenant tokens). The front
  end owns tenancy; ferry stays a single-operator engine with an API.
- Deploy keys shared across repositories (GitHub forbids it).

## Release

When all five items are done and green in CI: README "Honest limitations"
updated (builds are no longer necessarily unisolated), CHANGELOG entry, tag
**v0.2.0**, deploy to the LXC, and report what changed in the API so the Xara
side can be updated: new fields, new endpoints, new headers.
