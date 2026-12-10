# Changelog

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
