# ferry

A single-binary deploy server. ferry pulls a git repo, optionally builds it,
ships only the files that changed to one or more servers over SSH/SFTP, runs
commands there, and exposes all of it (setup, operation, history, live logs)
over a JSON HTTP API.

One static binary, one data directory, `git` as the only host dependency.

```
git push -> GitHub webhook -> ferry -> git fetch + diff -> build -> SFTP -> your server
                               |
                               +-> JSON API: projects, servers, deploys, history, live logs
```

## Why

Plenty of sites still live on hosts where "deploy" means files in a docroot
over SSH: shared hosting, cPanel, a plain VPS. Hosted deploy services handle
this well but cost money per project and keep your server keys on someone
else's infrastructure. ferry does the same job from a box you own:

- **Incremental, in place.** `git diff` between what the server runs and
  what you deploy decides what to upload and delete. Nothing else on the
  server is touched, so `vendor/`, `.env`, `var/` and user uploads survive
  every deploy.
- **Safe by construction.** Uploads land under a temp name and are renamed
  over the target, so PHP never reads a half-written file. Deletes run only
  after every upload succeeded. A failed transfer is safe to re-run.
- **Keys stay home.** ferry generates every SSH key it uses and only ever
  shows the public half. Host keys must be confirmed by fingerprint before
  the first deploy, and a changed host key blocks deploys.
- **API first.** Everything an operator does is an API call, so any UI (or
  a shell script) can drive it.

## Quickstart

```sh
# 1. Get the binary (or a release from GitHub) and a config.
make build
cp ferry.example.yaml ferry.yaml   # set data_dir and public_url

# 2. Create the first admin token (written to the database directly) and start.
./bin/ferry token create --name admin --scope admin --config ferry.yaml   # prints ferry_...
./bin/ferry serve --config ferry.yaml

# 3. In another shell:
export FERRY_URL=http://localhost:8090 FERRY_TOKEN=ferry_...
api() { curl -sS -H "Authorization: Bearer $FERRY_TOKEN" -H 'Content-Type: application/json' "$@"; }

# 4. A project. The response shows deploy_public_key (add it to the repo as a
#    read-only deploy key) and, once, the GitHub webhook secret.
api -X POST $FERRY_URL/v1/projects -d '{"name":"site","repo_url":"git@github.com:you/site.git"}'
api -X POST $FERRY_URL/v1/projects/site/test             # {"ok":true} once the deploy key is added

# 5. A server. Add the returned ssh_public_key to ~/.ssh/authorized_keys there.
api -X POST $FERRY_URL/v1/projects/site/servers -d '{
  "name":"production","host":"example.com","user":"deploy",
  "remote_path":"public_html","branch":"main"}'

# 6. Learn the host key, verify the fingerprint out of band, confirm it.
api -X POST $FERRY_URL/v1/projects/site/servers/production/test        # host_key_state "pending", fingerprint
api -X POST $FERRY_URL/v1/projects/site/servers/production/host-key/confirm -d '{"fingerprint":"SHA256:..."}'
api -X POST $FERRY_URL/v1/projects/site/servers/production/test        # authenticated, remote_path_exists

# 7. Deploy and watch.
./bin/ferry deploy site production --follow
```

To verify a host key fingerprint out of band, compare it with what the
server itself reports (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`
on the host, or your hosting panel), not with what the network tells you.
ferry asks for the ed25519 host key first.

If the server already runs some commit (you are moving from another deploy
tool), PATCH its `current_revision` to that commit before the first deploy;
otherwise the first deploy uploads the whole tree.

## Running it

### Container / LXC (the way we run it)

Any small Linux container works: ferry itself is one process that idles
quietly; it needs `git`, `ssh` (for git over SSH), and whatever your build
commands use.

```sh
apt install git openssh-client          # plus php, composer, node... if your builds need them
useradd --system --home /var/lib/ferry --create-home ferry
cp ferry /usr/local/bin/ferry
mkdir -p /etc/ferry && cp ferry.example.yaml /etc/ferry/ferry.yaml   # edit it
sudo -u ferry ferry token create --name admin --scope admin --config /etc/ferry/ferry.yaml
cp deploy/ferry.service /etc/systemd/system/ && systemctl daemon-reload && systemctl enable --now ferry
```

ferry must be reachable from the internet for GitHub's webhook (and from
wherever your UI runs for the API). Put it behind your usual reverse proxy
or tunnel and set `public_url` to the outside address. **If a proxy or WAF
sits in front of ferry, it must let GitHub's POST requests through to
`/v1/hooks/github/*`**: bot protection that challenges them breaks
auto-deploy silently.

**Upgrading.** `deploy/ferry-update.sh` upgrades a systemd install to a
GitHub release: it checks the download against the release's checksums,
stops ferry, backs `ferry.db` up to `/var/backups/ferry` (root only, newest
5 kept), installs the binary and that release's unit, and waits for
`/healthz`. If ferry does not come back healthy it restores the previous
binary, unit and database. It refuses downgrades unless `--force`.

```sh
curl -fsSLo /usr/local/sbin/ferry-update \
  https://raw.githubusercontent.com/Xara-AI/ferry/main/deploy/ferry-update.sh
chmod 0755 /usr/local/sbin/ferry-update
ferry-update            # latest release; or: ferry-update 0.2.0
```

### Bare host / systemd

[`deploy/ferry.service`](deploy/ferry.service) runs ferry as its own system
user with `ProtectSystem=strict`, a private `/tmp` and only
`/var/lib/ferry` writable, `UMask=0077`. Logs are JSON lines on stdout
(`journalctl -u ferry`). On SIGTERM ferry stops taking requests and gives
running deployments 45 seconds to finish before killing their commands;
queued ones resume on the next start.

Build commands run on the ferry host, as the ferry user, in a checkout of
the deployed commit. **Installing what they need (php, composer, node...)
is your job.**

### Docker

```sh
docker build -t ferry .
docker run -d -p 8090:8090 -v ferry-data:/data -e FERRY_PUBLIC_URL=https://ferry.example.com ferry
docker run --rm -v ferry-data:/data ferry token create --name admin --scope admin
```

The image contains ferry, git and an SSH client, and **no project
toolchains**: a build step that needs php or node means extending the image
(`FROM` it and install them) or running ferry on a bare host. Isolated
builds (below) are meant for a bare host or LXC; running podman inside the
ferry container is not covered here.

### Isolated builds

By default (`builds.isolation: none`) build commands run with `sh -c` on the
ferry host, as the ferry user. That user can read `ferry.db`, which holds
every private key and secret, and every other project's checkout. That is
fine when one trusted operator sets every project's build commands. It is
not fine once projects belong to different people: whoever can set build
commands can read everything.

With `builds.isolation: container`, each deployment's build runs in one
throwaway container, started at the beginning of the build step and
removed at its end, success or failure:

- It sees **only its checkout**, mounted read-write at `/build` (the
  working directory), and a private writable `/tmp`. Not the data dir, the
  database, `known_hosts`, keys, other projects' mirrors or checkouts, or
  ferry's environment variables. The `FERRY_*` build variables are passed.
- The toolchain comes from an image: `build_image` on the project, else
  `builds.default_image`. One project can build with PHP 8.3, another with
  Node 22, and the host needs neither.
- Network access stays on (composer, npm and pip need it).
- Limits from `builds.cpus` and `builds.memory` (no swap beyond it), at most
  4096 processes, and `no-new-privileges`. Each command keeps its own
  timeout.
- A timeout or cancel kills the whole build: removing the container stops
  everything that was running in it.
- Output streams into the deployment log as before, redaction included.
- The checkout's `.git` points outside the container, so git commands do
  not work inside a build.

```yaml
builds:
  isolation: container
  runtime: podman            # or docker
  default_image: "docker.io/library/php:8.3-cli"
  cpus: 2
  memory: 2g
```

On start, `ferry serve` checks in the background that the runtime is
installed and can start a container from the default image with these
limits (pulling it if needed), and removes build containers a crashed
process left behind. Until the check passes, builds wait for it. If it
fails, ferry logs the error and **refuses builds**: deployments of projects
with build commands fail at the build step with that error, and projects
without build commands keep deploying. Nothing falls back to unisolated
builds. `GET /v1/capabilities` reports the mode and the check's outcome.

**Rootless podman (recommended)**: no daemon, no root. On a Debian or
Ubuntu systemd install, `deploy/enable-isolated-builds.sh` does everything
below, tests podman as the ferry user (with network) before touching
ferry, and puts the config back if ferry's own check then fails:

```sh
curl -fsSL https://raw.githubusercontent.com/Xara-AI/ferry/main/deploy/enable-isolated-builds.sh \
  | IMAGE=docker.io/library/composer:2 bash
```

By hand, as root:

```sh
apt install -y podman uidmap passt fuse-overlayfs
# Subordinate ids for the ferry user's containers (see the LXC note below).
usermod --add-subuids 100000-165535 --add-subgids 100000-165535 ferry
mkdir -p /var/lib/ferry/.config/containers
printf '[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' \
  > /var/lib/ferry/.config/containers/containers.conf
chown -R ferry:ferry /var/lib/ferry/.config
# The systemd drop-in: lets podman map users and apply limits.
mkdir -p /etc/systemd/system/ferry.service.d
cp deploy/ferry-builds.conf /etc/systemd/system/ferry.service.d/builds.conf
systemctl daemon-reload
# Try it as ferry before turning isolation on:
install -d -o ferry -g ferry -m 0700 /run/ferry   # systemd creates it for the service
cd /var/lib/ferry && runuser -u ferry -- env HOME=/var/lib/ferry XDG_RUNTIME_DIR=/run/ferry \
  podman run --rm --cpus 2 --memory 2g --memory-swap 2g docker.io/library/alpine:3.20 echo ok
```

**Inside a Proxmox LXC**, rootless podman also needs the container's
`nesting` feature, and usually `keyctl`. On the Proxmox host, with the
container stopped:

```sh
pct set <ctid> --features nesting=1,keyctl=1
```

podman's rootless network (`pasta`) needs `/dev/net/tun`, which an
unprivileged LXC lacks by default. Add to `/etc/pve/lxc/<ctid>.conf`:

```
lxc.cgroup2.devices.allow: c 10:200 rwm
lxc.mount.entry: /dev/net/tun dev/net/tun none bind,create=file
```

An unprivileged LXC only has 65536 user ids (0 to 65535) to hand out, so
the `100000-165535` range above does not exist inside it and podman fails
with `newuidmap: write to uid_map failed: Invalid argument`. Either give the
LXC a larger id range on the Proxmox host (an `lxc.idmap` change in
`/etc/pve/lxc/<ctid>.conf` plus matching `/etc/subuid` and `/etc/subgid`
entries for root), or use a range that fits inside it, for example
`--add-subuids 10000-65535 --add-subgids 10000-65535`. Images that own
files above the range then fail to unpack; podman's `ignore_chown_errors`
storage option works around that.

**docker** works too (`runtime: docker`): the build runs as the ferry user's
uid inside the container, so its output stays ferry's to upload and clean
up. But using docker means adding the ferry user to the `docker` group,
which makes it root-equivalent on the host. Builds are still isolated from
ferry's data; ferry itself is no longer isolated from the host.

### Configuration

`ferry.yaml` only holds what has to exist before the API does; everything
else lives in the database. Every key can be overridden by an environment
variable.

| Key | Env | Default | |
|---|---|---|---|
| `data_dir` | `FERRY_DATA_DIR` | `./ferry-data` | all state |
| `listen` | `FERRY_LISTEN` | `:8090` | |
| `public_url` | `FERRY_PUBLIC_URL` | empty | builds the webhook URL the API shows |
| `log_level` | `FERRY_LOG_LEVEL` | `info` | debug, info, warn, error |
| `concurrency` | `FERRY_CONCURRENCY` | `2` | deployments at once, across all servers |
| `log_retention` | `FERRY_LOG_RETENTION` | `200` | finished deployments kept per server |
| `builds.isolation` | `FERRY_BUILDS_ISOLATION` | `none` | `none` or `container`, see "Isolated builds" |
| `builds.runtime` | `FERRY_BUILDS_RUNTIME` | `podman` | `podman` or `docker` |
| `builds.default_image` | `FERRY_BUILDS_DEFAULT_IMAGE` | `docker.io/library/php:8.3-cli` | for projects without `build_image` |
| `builds.cpus` | `FERRY_BUILDS_CPUS` | `2` | per build container |
| `builds.memory` | `FERRY_BUILDS_MEMORY` | `2g` | per build container, e.g. `512m` |
| `transfer.archive_threshold` | `FERRY_TRANSFER_ARCHIVE_THRESHOLD` | `200` | uploads from which an `auto` server gets one archive; `0` disables, see "Archive transfers" |

### Data directory and backups

```
<data_dir>/ferry.db           setup, private keys, history, pending deliveries, token hashes (mode 0600)
<data_dir>/logs/<id>.log      one log per deployment
<data_dir>/repos/<p>.git      bare mirrors (re-creatable)
<data_dir>/known_hosts        pinned git host keys (github.com is pre-seeded)
<data_dir>/work/              per-deploy checkouts (temporary, wiped on start)
```

**Backup = copy `ferry.db` and `logs/`.** `ferry.db` contains every private
key ferry generated: treat the backup like a secret, keep it 0600, encrypt
it at rest. Losing it means generating new keys and re-adding them to your
repos and servers; nothing else is lost.

## CLI reference

```
ferry serve   [--config ferry.yaml] [--addr :8090]        # the daemon
ferry token   create --name NAME --scope read|operate|admin [--config ...]   # prints the token once
ferry token   list   [--config ...]
ferry token   revoke NAME [--config ...]
ferry deploy  PROJECT SERVER [--revision REF] [--follow]   # via the API
ferry list    [--project P] [--server S] [--limit N]       # via the API
ferry log     ID [--follow]                                # via the API
ferry version
```

`token` writes to the database directly (the first admin token has to come
from somewhere). `deploy`, `list` and `log` are API clients and read
`FERRY_URL` and `FERRY_TOKEN`. `deploy --follow` streams the log and exits
non-zero if the deployment fails.

## HTTP API reference (`ferry serve`)

JSON in and out. Authenticate with `Authorization: Bearer <token>`. Tokens
have a scope: `read` (GET requests), `operate` (plus deploy, preview,
cancel), `admin` (everything). `GET /healthz` needs no token; the GitHub
hook uses its HMAC signature instead.

Errors are `{"error": "..."}`. Validation errors are HTTP 422 with
`{"error": "validation failed", "fields": {"name": "..."}}`. Malformed JSON
or unknown fields are 400, missing things 404, conflicts (duplicate names,
busy servers, unconfirmed host key) 409. Timestamps are RFC 3339; unset ones
are `null`.

### Projects (admin for writes)

```
GET    /v1/projects
POST   /v1/projects                                   {"name","repo_url","build_commands","build_output_paths","build_image","webhook_secret","paused","paused_reason"}
GET    /v1/projects/{p}
PATCH  /v1/projects/{p}                               any subset of the POST fields
DELETE /v1/projects/{p}                               also deletes servers, history, logs, the mirror
POST   /v1/projects/{p}/deploy-key/rotate             new deploy key; add the new public key to the repo
POST   /v1/projects/{p}/webhook-secret/rotate         new webhook secret, shown once
POST   /v1/projects/{p}/test                          {"ok": true} or {"ok": false, "error": "..."}
GET    /v1/projects/{p}/branches                      {"branches": [{"name","commit"}]}
GET    /v1/projects/{p}/commits?branch=&limit=        {"commits": [{"sha","author","date","subject"}]}, limit 1..200 (20)
```

A project:

```json
{
  "id": 1, "name": "site", "repo_url": "git@github.com:you/site.git",
  "deploy_public_key": "ssh-ed25519 AAAA... ferry:site",
  "deploy_key_fingerprint": "SHA256:...",
  "webhook_url": "https://ferry.example.com/v1/hooks/github/site",
  "webhook_secret": "****",
  "build_commands": [{"name": "deps", "run": "composer install --no-dev", "timeout": 300}],
  "build_output_paths": ["public/build"], "build_image": "",
  "paused": false, "paused_reason": "",
  "created_at": "...", "updated_at": "..."
}
```

- `name` (also for servers): `a-z`, `0-9`, `.`, `_`, `-`, up to 63
  characters. It appears in URLs.
- `webhook_secret` is generated unless you set one (16+ characters). The
  generated value is in the create response once, and `****` everywhere
  after that. A password in an `https://` repo URL is masked the same way.
- Command lists (`build_commands`, and a server's `before_commands` and
  `after_commands`) are ordered arrays of `{name, run, timeout}` and are
  always replaced as a whole. `timeout` is in seconds, 0 means 600.
- `build_output_paths` are relative to the server's shipped subdirectory
  (files or directories the build produces, such as `vendor` or
  `public/build`). They are shipped incrementally against a per-server
  manifest: see "Build outputs" under "How a deploy works".
- `build_image`: the image isolated builds of this project run in, e.g.
  `docker.io/library/node:22`; empty means `builds.default_image`. Ignored
  (with a note in the log) when `builds.isolation` is `none`.
- Renaming or deleting a project is refused while one of its deployments
  is queued or running.
- `paused` / `paused_reason` (up to 200 characters): see below.

#### Pausing a project

`PATCH /v1/projects/{p}` with `{"paused": true, "paused_reason": "code freeze"}`
stops the project from deploying without touching its setup: for a code
freeze, maintenance, or a front end suspending a customer.

- A manual deploy answers 409 `{"error": "project is paused", "reason": "code freeze"}`
  and creates nothing.
- The GitHub hook answers 200 `{"ok": true, "paused": true, "reason": "...", "deployments": []}`
  (a 200, so GitHub does not report a failure you chose on purpose) and
  creates nothing.
- Deployments still queued when the project is paused fail as they would
  leave the queue: `failed_step: "queue"`, `error: "project paused"`, no
  notification. One that already left the queue runs to the end, since
  stopping in the middle of a transfer is worse than finishing.
- Preview, tests, branches, commits and every read keep working.
- `{"paused": false}` unpauses and clears the reason (unless the same
  request sets one). Nothing missed while paused is replayed: deploy or
  push again.

### Servers (admin for writes)

```
GET    /v1/projects/{p}/servers
POST   /v1/projects/{p}/servers                       name, host, user, remote_path, branch required
GET    /v1/projects/{p}/servers/{s}
PATCH  /v1/projects/{p}/servers/{s}                   any subset, including current_revision
DELETE /v1/projects/{p}/servers/{s}
POST   /v1/projects/{p}/servers/{s}/test              connect, report the host key
POST   /v1/projects/{p}/servers/{s}/host-key/confirm  {"fingerprint": "SHA256:..."}
POST   /v1/projects/{p}/servers/{s}/ssh-key/rotate    new login key; install the new public key
```

A server:

```json
{
  "id": 1, "project": "site", "name": "production",
  "host": "example.com", "port": 22, "user": "deploy",
  "remote_path": "public_html", "branch": "main", "auto_deploy": true,
  "subdirectory": "app", "exclude_patterns": ["tests/"],
  "before_commands": [],
  "after_commands": [{"name": "migrate", "run": "php public_html/bin/console doctrine:migrations:migrate --no-interaction", "timeout": 0}],
  "current_revision": "4f2c...", "transfer_strategy": "incremental", "locale": "C.UTF-8",
  "transfer_mode": "auto",
  "archive_probe": {"state": "ok", "error": "", "checked_at": "..."},
  "ssh_public_key": "ssh-ed25519 AAAA... ferry:site/production",
  "ssh_key_fingerprint": "SHA256:...",
  "host_key": {"state": "confirmed", "key": "ssh-ed25519 AAAA...", "fingerprint": "SHA256:..."},
  "lock": {"busy": false, "queued_deployments": []},
  "created_at": "...", "updated_at": "..."
}
```

- `remote_path`: where the shipped files go, relative to the SSH login's
  home directory or absolute. Created if missing.
- `subdirectory`: the part of the repo to ship (empty = the whole repo).
  Its contents land directly in `remote_path`.
- `exclude_patterns`, relative to the shipped root. An excluded path is
  never uploaded and never deleted. `dir/` is that root-level directory and
  everything in it; a pattern without `/` (`*.log`, `.env`) matches a name
  at any depth; a pattern with `/` (`config/local.php`) is anchored at the
  root. `*` and `?` stay within one path segment, `**` crosses segments.
- `before_commands` / `after_commands` run over SSH from the login's home
  directory, in order, stopping at the first non-zero exit.
- `locale`: exported as `LC_ALL` and `LANG` before every remote command
  (silences perl locale warnings on cPanel hosts). Empty = do not set.
- `current_revision`: the commit the server is believed to run. Set by
  every successful deploy; set it by hand when adopting a server, or clear
  it to force a full upload next time. Setting it through the API (even to
  the value it has) also forgets the server's build manifest, and so does
  changing `host`, `port`, `user`, `remote_path` or `subdirectory`: the
  next deploy uploads every build output.
- `transfer_strategy`: only `incremental` exists today.
- `transfer_mode`: `auto` (default: one archive when a deployment uploads
  at least `transfer.archive_threshold` files), `files` (always one SFTP
  upload per file) or `archive` (an archive whenever there is anything to
  upload). See "Archive transfers".
- `archive_probe` (read only): whether the server can extract archives,
  as last checked. `state` is `unknown` (never checked, or checked for
  another `user`, `host` or `port`), `ok`, or `failed` with `error`.
- `host_key.state` is `unknown` (never tested), `pending` (seen, not
  confirmed), `confirmed`, or `changed` (the server now presents a
  different key; `seen_key` and `seen_fingerprint` show it). Deploys need
  `confirmed`.
- Changing `host` or `port` forgets the confirmed host key.

The test response:

```json
{
  "ok": true, "host_key_state": "confirmed", "host_key": "ssh-ed25519 AAAA...", "fingerprint": "SHA256:...",
  "authenticated": true, "auth_error": "", "remote_path_exists": true, "remote_path_error": ""
}
```

ferry only logs in once the host key is confirmed, so the first test of a
new server reports `pending` and the fingerprint, with `authenticated:
false`. Confirm the fingerprint, then test again.

### Notifications (admin for writes)

```
GET    /v1/notifications
POST   /v1/notifications                              {"url","format","project","name","events","enabled","secret"}
PATCH  /v1/notifications/{id}
DELETE /v1/notifications/{id}
POST   /v1/notifications/{id}/test                    sends a sample now: {"ok": true} or {"ok": false, "error": "..."}
GET    /v1/notifications/{id}/deliveries?limit=&before=   delivery history, newest first (admin)
POST   /v1/deliveries/{id}/redeliver                  send a stored delivery again (admin) -> 202
```

- `format`: `generic` or `discord`. `project`: a project name, or empty
  for a global notification. `events`: any of `deployment.started`,
  `deployment.succeeded`, `deployment.failed` (default: all three).
- `url` is write-only: responses show `https://discord.com/api/webhooks/…/****`.
- `secret` (optional, 16+ characters) signs every delivery, see
  "Verifying deliveries". It is write-only too: responses show `"****"`
  when one is set and `""` when not. `{"secret": ""}` removes it.
- `generic` posts:

  ```json
  {"event": "deployment.succeeded", "deployment": {"id": 12, "project": "site", "server": "production",
   "status": "succeeded", "start_revision": "...", "end_revision": "...", "trigger": "webhook", "triggered_by": "github:octocat",
   "started_at": "...", "finished_at": "...", "duration_ms": 41873, "failed_step": ""}}
  ```

- `discord` posts an embed, colored by outcome: what was deployed where,
  the revisions (linked to the diff for github.com repos), duration, who
  triggered it, and the failed step and error when it failed.

#### Delivery

Delivery is durable and runs in the background, so a deployment never
waits on a receiver and never fails because of one:

- When an event happens, ferry stores one delivery per matching enabled
  notification, with the exact request body, and moves on. The `notify`
  step (and `finish`) only records "queued N deliveries".
- A worker inside `ferry serve` sends due deliveries, a few at a time.
  A 2xx is success. A 4xx other than 408 and 429 is permanent: no
  retries. Network errors, 408, 429 and 5xx are retried after 30s, 2m,
  10m, 30m and 1h, then given up: 6 attempts over about 1h45m. A
  `Retry-After` on a 429 or 503 is honored when it asks for less than the
  next scheduled wait.
- Every attempt sends identical bytes with the same `X-Ferry-Delivery`, so
  the signature stays valid and receivers can deduplicate.
- Outcomes are written to the deployment's log as they happen
  (`notification "billing" (#3, generic): delivered deployment.succeeded`,
  `... gave up on deployment.failed after 6 attempts: HTTP 502`). The
  webhook URL is never written.
- Deliveries survive a restart: pending ones, and overdue ones, are sent
  when ferry starts again.
- They are deleted together with their deployment (`log_retention`), and
  delivered ones older than 30 days in any case.

A delivery, from the history endpoint (payloads are not returned):

```json
{
  "id": 41, "delivery_id": "5f0c2a1e-7b9d-4c3e-8a21-0d6e4b1f9c72",
  "notification_id": 3, "deployment_id": 12, "event": "deployment.succeeded",
  "status": "pending", "attempts": 2, "last_status": 502, "last_error": "HTTP 502",
  "next_attempt_at": "...", "delivered_at": null, "created_at": "..."
}
```

`status` is `pending`, `delivered` or `failed`; `next_attempt_at` is set
only while pending. `delivery_id` is the `X-Ferry-Delivery` header. A full
page carries `next_before`, as for deployments. Redeliver sends the stored
body again now, as a new delivery with a new `delivery_id`, and answers
with it; a receiver that deduplicates on the deployment id in the payload
is unaffected. The test endpoint sends once, right away, and stores
nothing.

#### Verifying deliveries

Every delivery, test sends included and whatever the format, carries:

| Header | Value |
|---|---|
| `X-Ferry-Event` | the event, e.g. `deployment.succeeded` |
| `X-Ferry-Delivery` | an id unique to this delivery, the same on each of its retries |
| `X-Ferry-Signature-256` | `sha256=<hex>`, only when the notification has a `secret` |
| `User-Agent` | `ferry/<version>` |

The signature is the HMAC-SHA256 of the exact request body, keyed with the
notification's secret: the scheme GitHub uses for its webhooks, so existing
verification code works unchanged. Check it against the raw body, before
parsing, and compare in constant time:

```python
import hashlib, hmac

def verify(secret: str, raw_body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret.encode(), raw_body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header or "")

# in your handler:
#   if not verify(SECRET, request.get_data(), request.headers.get("X-Ferry-Signature-256")):
#       return "bad signature", 401
```

A receiver that acts on deliveries (billing, CI, audit) should also skip an
`X-Ferry-Delivery` it has already processed.

### Operation (operate)

```
POST   /v1/projects/{p}/servers/{s}/deploy            {"revision": "main", "triggered_by": "Ada", "full_build_upload": false} -> 202 {"id": 12, "status": "queued"}
GET    /v1/projects/{p}/servers/{s}/preview?revision=&full_build_upload= -> files that would change, nothing deployed
POST   /v1/deployments/{id}/cancel                    -> 202, or 409 if already finished
```

- `revision` is a sha, branch or tag; empty means the server's branch.
  Older commits work too: that is a rollback.
- `triggered_by` (optional, up to 100 printable characters) names who the
  deploy is for, when a front end deploys for many people with one token.
  It is stored as given and shown as the deployment's `triggered_by`, in
  the log's "queued" line and in notification payloads; the token's name
  is kept separately as `token`, so the audit trail has both. Without it,
  `triggered_by` is the token's name.
- `full_build_upload` (optional, default false) ignores the server's build
  manifest for this deployment: every build output is uploaded, and a
  fresh manifest is written if it succeeds. The deployment shows it as
  `full_build_upload`.
- A paused project answers 409 (see "Pausing a project").
- Preview:

  ```json
  {
    "start_revision": "4f2c...", "end_revision": "9a1b...", "full_upload": false,
    "uploads": ["src/A.php"], "deletes": ["src/Old.php"],
    "build_outputs": ["vendor"],
    "build_pending": true, "build_uploads": [], "build_deletes": [],
    "build_full_upload": false, "build_full_upload_reason": "", "build_manifest_files": 4210
  }
  ```

  `uploads` and `deletes` are git's part. A preview never runs a build, so
  build outputs cannot be listed: when the project declares
  `build_output_paths`, `build_pending` is true and `build_uploads` and
  `build_deletes` are empty (they are there for clients that expect the
  shape). `build_full_upload` says whether the deploy would upload every
  build output, and `build_full_upload_reason` why (`no current revision`,
  `no build manifest for this server yet`, `build output paths changed`,
  `full_build_upload requested`); otherwise only changed outputs go up,
  compared with the `build_manifest_files` files of the manifest.
  `full_build_upload=true` previews that option.
- Cancel is honored between steps, between commands and between files,
  never in the middle of a command. A cancelled deployment ends as
  `failed` with `"cancelled": true`.

### History (read)

```
GET    /v1/deployments?project=&server=&status=&limit=&before=
GET    /v1/deployments/{id}
GET    /v1/deployments/{id}/log?after=<offset>
GET    /v1/deployments/{id}/files
```

- List: newest first, `limit` 1..500 (50). When a page is full the
  response has `next_before`; pass it as `before` for the next page.
  `server` needs `project`.
- A deployment:

  ```json
  {
    "id": 12, "project": "site", "server": "production",
    "status": "succeeded", "cancelled": false,
    "trigger": "webhook", "triggered_by": "github:octocat", "token": "",
    "revision": "9b0e7d2...", "start_revision": "4f2c1a9...", "end_revision": "9b0e7d2...",
    "failed_step": "", "error": "",
    "queued_at": "...", "started_at": "...", "finished_at": "...", "duration_ms": 41873,
    "steps": [{"name": "queue", "status": "succeeded", "message": "waited 3ms",
               "started_at": "...", "finished_at": "...", "duration_ms": 3}, "..."]
  }
  ```

  `triggered_by` is who the deploy is for (the caller's `triggered_by`,
  else the token's name, or `github:<pusher>` for a push); `token` is the
  API token that asked for it, empty for webhook deploys.
  `status`: `queued`, `running`, `succeeded`, `failed`. Steps, always all
  ten, in order: `queue`, `notify`, `preflight`, `fetch`, `checkout`,
  `build`, `before_commands`, `transfer`, `after_commands`, `finish`, each
  `pending`, `running`, `succeeded`, `failed` or `skipped`.
- Log: `{"data": "...", "next": 18342, "finished": false}`, up to 64 KiB
  per call. To tail live, poll with `after=next` until `finished` is true
  and `data` comes back empty.
- Files: `{"files": [{"action": "upload", "path": "src/Kernel.php"}, {"action": "delete", "path": "old.php"}]}`.
  A transfer that failed halfway lists what it did ship.

### GitHub webhook

```
POST   /v1/hooks/github/{p}
```

In the GitHub repo: Settings, Webhooks, add `webhook_url` from the project,
content type `application/json`, secret = the project's webhook secret,
"just the push event". ferry checks `X-Hub-Signature-256`, answers `ping`,
and on a push to branch B deploys the pushed commit to every server of the
project with `branch: B` and `auto_deploy: true` (servers whose host key is
not confirmed are skipped and listed in the response). There is no polling.

### Misc

```
GET    /healthz                                       {"status": "ok"}, no token
GET    /v1/version                                    {"version", "commit", "date"}
GET    /v1/capabilities                               what this ferry offers (read)
```

`GET /v1/capabilities` lets a front end decide what to offer, for example
whether to let its users set build commands:

```json
{"version": "0.2.0",
 "builds": {"isolation": "container", "runtime": "podman", "default_image": "docker.io/library/php:8.3-cli",
            "available": true, "checking": false, "error": ""}}
```

With `isolation: none`, `available` is true and `runtime` is empty. With
`container`, `checking` is true while the startup check runs, and
`available` is false with the reason in `error` when it failed.

## How a deploy works

Every deployment runs the same ten steps and records each one:

1. **queue**: wait until the server is free (one deployment per server, the
   rest queue in order) and a global slot is free (`concurrency`).
2. **notify**: queue `deployment.started` for delivery (see "Delivery").
3. **preflight**: the repo is readable with the deploy key, SSH works, and
   the server presents the confirmed host key. Nothing has been touched yet.
4. **fetch**: update the project's bare mirror, resolve the revision to a
   commit, and check that the server's current revision exists.
5. **checkout**: a clean worktree of that commit in `<data_dir>/work/`.
6. **build** (if the project has build commands): each runs with `sh -c`
   in the checkout, with a timeout, stopping at the first failure: on the
   ferry host, or in a throwaway container with `builds.isolation:
   container`. They get `FERRY_PROJECT`, `FERRY_SERVER`,
   `FERRY_DEPLOYMENT_ID`, `FERRY_REVISION` and `FERRY_PREVIOUS_REVISION`.
7. **before_commands** over SSH.
8. **transfer**:
   - `git diff --name-status -M <current> <end> -- <subdirectory>`, made
     relative to the subdirectory, excludes applied: added and modified
     files are uploaded, deleted files deleted, a rename deletes the old
     path and uploads the new one.
   - No current revision: the whole tree at the end revision is uploaded,
     nothing is deleted.
   - Build outputs: see below.
   - Uploads go one by one over SFTP, or as one archive (see "Archive
     transfers"). Either way each file goes to a temp name and is renamed
     over its target, so it appears whole. Missing directories are
     created. Executable bits and symlinks are kept.
   - Deletes run only after every upload succeeded.
9. **after_commands** over SSH (typically migrations, then a cache clear).
10. **finish**: on success the server's current revision becomes the
    deployed commit. The checkout is removed, `deployment.succeeded` or
    `deployment.failed` is queued, and history beyond `log_retention` is
    pruned.

Every stored secret (webhook secrets, notification URLs and their tokens,
notification signing secrets, passwords in repo URLs) is masked as `****` in deployment logs, including
when a command prints it.

ferry only deletes what git deleted, and build outputs a previous deploy
shipped that the build no longer produces. Anything on the server that
neither git nor a build put there is invisible to it, and survives every
deploy.

### Archive transfers

One SFTP upload per file costs a round trip each, which is slow for
thousands of small files (a first deploy, a new server, a big dependency
update). So when a deployment has many files to upload, ferry sends them
as one `tar.gz`:

- **When.** `transfer_mode: auto` (the default) uses an archive when the
  deployment uploads at least `transfer.archive_threshold` files (200; 0
  turns this off). `archive` always does, `files` never does.
- **How.** With `<root>` the server's `remote_path` and `<id>` random:
  1. a `tar.gz` of exactly the files to upload (regular files, mode 0755
     or 0644, relative paths only) is built on the ferry host and uploaded
     over SFTP to `<root>/.ferry-<id>.tar.gz`, with a move script
     `<root>/.ferry-<id>.sh` next to it (both mode 0600);
  2. `cd <root> && mkdir -m 700 .ferry-<id>.d && tar -xpzf
     .ferry-<id>.tar.gz -C .ferry-<id>.d` extracts it into a private
     directory beside the live files;
  3. `cd <root> && sh .ferry-<id>.sh` creates missing directories and
     runs `mv -f -- .ferry-<id>.d/<path> <path>` for each file. On one
     file system that is a rename, so every file appears whole, as with
     per-file uploads. A target that is a directory stops it;
  4. `cd <root> && rm -rf .ferry-<id>.d .ferry-<id>.tar.gz .ferry-<id>.sh`
     runs whatever happened (a failure here is logged).

  Symlinks are not put in the archive; they go one by one after it. Every
  command runs like a before/after command (the server's `locale`, the
  default 10 minute timeout), with every path shell-quoted.
- **Probe and fallback.** Before the first archive to a server ferry runs
  `tar --version && gzip --version && command -v mkdir && command -v mv &&
  command -v rm`. A success is remembered until the server's `user`,
  `host` or `port` changes; a failure is believed for 24 hours. If the
  probe fails, or the archive cannot be built, uploaded, extracted or moved,
  the transfer logs why and uploads the files one by one instead. A host
  without `tar` deploys as before; an archive problem alone never fails a
  deployment.
- **Cancel** after the archive upload and before extraction removes the
  temp files and leaves every live file as it was.
- **Logging.** The transfer step says which mode it used and why
  (`transfer mode: archive (412 uploads, threshold 200), 410 file(s) in it,
  2 one by one`, `transfer mode: files (fallback: archive probe failed:
  ...)`), the archive size and upload time, and the extraction and move
  times.

### Build outputs

Build output paths are not in git, so the git diff cannot say what changed
in them. Instead, every successful deploy stores a **manifest** for the
server: each file under the build output paths (excludes applied) with its
size, kind (file, executable, symlink) and SHA-256. The next deploy hashes
what its build produced and compares:

- new or changed files are uploaded, unchanged ones are skipped;
- files in the manifest that the build no longer produces are deleted,
  unless they are excluded or tracked by git in the deployed commit.

The transfer log shows the counts separately (`git: 3 file(s) to upload,
1 to delete`, `build outputs (vendor): 12 file(s) to upload, 4180 unchanged
(skipped), 2 to delete`), and the deployment's file list has build uploads
and deletes like any other.

Every build output is uploaded and nothing is deleted when there is no
usable manifest: the first deploy with builds, a new server, no current
revision, build output paths that changed since the manifest was written,
`current_revision` (or the server's address or paths) set through the
API, or a deploy with `full_build_upload`.

The manifest never claims more than ferry knows. Before a transfer touches
the server, every build path it is about to upload or delete is marked
unknown in the stored manifest; only a successful deploy writes a full
one. So a deploy that fails halfway, is cancelled, or fails in an
after-command leaves a manifest that makes the next deploy send those
files again, never one that skips a file the server does not have. Files
changed on the server by hand are not detected: deploy with
`full_build_upload` to put them back.

**Rollback** is deploying an older commit: the diff simply runs backwards.

## Honest limitations

- **In-place transfer is not atomic as a whole.** Each file is replaced
  atomically, but during a transfer the server runs a mix of old and new
  files, for as long as the upload takes. For most PHP sites that is a few
  seconds of risk on a deploy; if it is not acceptable for you, ferry is
  not there yet (see the next point).
- **No release directories yet.** The `atomic` strategy (upload to
  `releases/<sha>/`, swap a `current` symlink, instant rollback) is planned
  but not built. `transfer_strategy` exists so adding it is not a breaking
  change. It needs a docroot you can point at a symlink, which many shared
  hosts do not allow.
- **Rollback does not undo database migrations.** Deploying an older commit
  restores the old files; your after-commands run again, but nothing rolls
  a schema back. Plan migrations to be backward compatible, or roll back
  the database yourself.
- **A failed deploy can leave the server half updated.** If the transfer or
  an after-command fails, the files uploaded so far stay. The current
  revision does not advance, so the next deploy uploads the same range
  again, which is the fix. A failed after-command (a migration) is yours to
  look at before retrying.
- **The current revision is a belief, not a check.** ferry does not read
  the server to see what is there. If someone edits files by hand, or the
  revision is set wrong, the next diff is computed from the wrong base.
  Clearing `current_revision` forces a full upload.
- **Directories that git emptied are left behind** (they may hold
  untracked files). Submodules are not shipped.
- **Builds are unisolated unless you turn isolation on.** With the default
  `builds.isolation: none` they run on the ferry host with the ferry user's
  permissions, so whoever sets build commands can read `ferry.db`. Turn on
  `builds.isolation: container` before letting people you do not fully
  trust set build commands. Even then a build has network access, so it
  can reach whatever the ferry host can reach on your network, ferry's own
  API included (which still needs a token).
- **No built-in UI.** ferry is an API and a CLI. Xara drives it from its
  admin panel.

## License

MIT. See [LICENSE](LICENSE).

Built and maintained by [Xara](https://xara.bot): we deploy with ferry in production.
