# Changelog

## v0.3.1 (2026-12-16)

### Changed

- **Discord notifications are embeds** instead of one line of text:
  colored by outcome, with short revisions linked to the GitHub diff (for
  github.com repos), duration, who triggered the deploy, and the failed
  step and error when there is one. The `generic` format is unchanged.

## v0.3.0 (2026-12-10)

Fast transfers. A deploy that changes one file no longer re-uploads every
build output, and large uploads go as one archive. Upgrading from v0.2
needs nothing: migrations 0007 and 0008 run on start, and new servers and
existing ones get `transfer_mode: auto`.

### Added

- **Incremental build outputs.** After a successful deploy ferry stores a
  per-server manifest of the build output files it shipped (path, kind,
  size, SHA-256). The next deploy uploads only new or changed outputs,
  skips unchanged ones, and deletes outputs the build no longer produces
  (never excluded paths or files git tracks). Without a usable manifest
  (first deploy, no current revision, changed output paths) everything is
  uploaded and nothing deleted, as before.
- **`full_build_upload`** deploy option to ignore the manifest once.
- **Archive transfers.** A deployment with at least
  `transfer.archive_threshold` uploads (default 200) ships them as one
  tar.gz, extracted beside the live files and renamed into place file by
  file. A cached probe checks the server first; any archive problem falls
  back to per-file SFTP, so hosts without tar still deploy.
- **`transfer_mode`** on servers (`auto`, `files`, `archive`) and a
  read-only `archive_probe`.
- Preview reports `build_pending`, `build_uploads`, `build_deletes`,
  `build_full_upload`, `build_full_upload_reason` and
  `build_manifest_files`, and accepts `full_build_upload=true`.
- The transfer log counts git and build files separately and says which
  transfer mode was used and why.

### Changed

- Build outputs are no longer uploaded in full on every deploy, and can
  now be deleted from the server when the build stops producing them.
- Setting `current_revision` through the API, or changing a server's
  host, port, user, remote_path or subdirectory, forgets its build
  manifest (the next deploy uploads every build output).

## v0.2.0 (2026-12-10)

Makes ferry safe and practical to run behind a front end that serves several
customers. Upgrading from v0.1 needs nothing: the database migrates itself on
start (migrations 0002 to 0006) and every new behavior is opt-in or
backward compatible.

### Added

- **Project pause.** `paused` and `paused_reason` on projects. A paused
  project creates no deployments: manual deploys answer 409 with the reason,
  the GitHub hook answers 200 with `"paused": true`, and deployments still
  queued fail at the queue step with `project paused`.
- **Signed notifications.** An optional write-only `secret` per
  notification. Every delivery carries `X-Ferry-Event`, `X-Ferry-Delivery`
  and `User-Agent: ferry/<version>`, plus `X-Ferry-Signature-256`
  (HMAC-SHA256 of the body, GitHub's scheme) when a secret is set.
- **Reliable delivery.** Notifications are stored and sent by a background
  worker, retried after 30s, 2m, 10m, 30m and 1h, honoring `Retry-After`,
  and survive restarts. New endpoints:
  `GET /v1/notifications/{id}/deliveries` and
  `POST /v1/deliveries/{id}/redeliver`.
- **Caller-supplied attribution.** `triggered_by` on deploy; the token
  name is kept separately as the deployment's new `token` field.
- **Isolated builds.** `builds.isolation: container` runs each
  deployment's build in a throwaway podman or docker container that sees
  only its checkout, with CPU and memory limits and a per-project
  `build_image`. New `GET /v1/capabilities` reports the mode.
  `deploy/ferry-builds.conf` is the systemd drop-in for rootless podman.

### Changed

- The `notify` step no longer waits for receivers; it records
  `queued N deliveries`. Delivery outcomes appear in the deployment log as
  they happen, possibly after the deployment finished.
- The generic notification payload gains `deployment.triggered_by`.
- `User-Agent` of notifications is now exactly `ferry/<version>`.

## v0.1.0 (2026-12-10)

First release: projects, servers, host key confirmation, incremental
SFTP deploys from git diffs, build and SSH commands, GitHub webhook,
notifications, full JSON API and CLI. Proven live end to end against a
cPanel host.
