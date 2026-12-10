# ferry v0.3: fast transfers

v0.2 is live (2026-12-10). The first real project with a build (a PHP app,
`composer install` in a container, `vendor` as a build output path) works,
but every deploy uploads the whole `vendor/` directory, thousands of small
files, one SFTP round trip each. A deploy that changes one PHP file takes
minutes.

Two independent fixes, both general features, useful to any ferry operator:
no product-specific names or behavior. Tag the current `main` as **v0.2.0**
first if it is not tagged yet. The constraints in `CLAUDE.md` still apply.

Work in this order; each item is its own commit (or a few), with tests, and
the README (and the pipeline description in it) updated in the same commit.

---

## 1. Incremental build outputs

Today build output paths are "uploaded in full, every time, never deleted".
Replace that with: upload only what changed since the last successful deploy
to that server, and delete what disappeared.

- **Manifest per server.** After a deployment to a server **succeeds**,
  store the build output manifest it shipped: for every file under the build
  output paths (after excludes), its path relative to the shipped root, size
  and a content hash (SHA-256). New table (migration `0007`), keyed by server,
  replaced whole on each successful deploy. Store it compactly (one row per
  server holding a compressed blob is fine; tens of thousands of files must
  not be a problem).
- **Planning.** At transfer time, hash the freshly built outputs and compare
  with the server's manifest:
  - new or changed (hash differs) -> upload;
  - unchanged -> skip;
  - in the manifest but no longer built -> delete on the server, unless the
    path is excluded or is also a tracked git file in this deployment's tree
    (never delete something git just uploaded or still owns).
- **No manifest** (first deploy with builds, a new server, a server whose
  `current_revision` was cleared, or the project's build output paths
  changed since the manifest was written) -> upload all outputs, delete
  nothing, as today. Store the build output paths alongside the manifest so
  the last case can be detected.
- **Failed or cancelled deploys** never write a manifest. A partially
  transferred deploy leaves the old manifest in place; the next deploy may
  re-upload a few files that were already sent, which is correct and cheap.
  Never let a stale manifest cause a skip of a file the server does not have:
  when in doubt, upload.
- **Escape hatch.** `POST .../servers/{s}/deploy` accepts optional
  `"full_build_upload": true` to ignore the manifest for that deployment
  (upload all outputs, then write a fresh manifest). Also clear the manifest
  whenever `current_revision` is changed through the API, since that means
  the operator is re-baselining the server.
- **Preview** (`GET .../preview`) reports build outputs the same way: the
  files that would be uploaded and deleted, using the manifest, instead of
  only listing the output paths. Keep `build_outputs` for compatibility and
  add `build_uploads` and `build_deletes` (same shape as `uploads`/`deletes`).
  Preview cannot know a build's result without running it, so: if it would
  require a build, say so (`build_pending: true`) and list nothing for
  build files rather than guessing. Pick whichever is simpler and document it.
- **Log and files.** The transfer step logs counts separately: git uploads,
  git deletes, build uploads, build skipped (unchanged), build deletes. The
  deployment's file list records build uploads and deletes like any other.
- **Deletes respect the remote root.** The same path safety as git deletes
  (never outside `remote_path`, never an excluded path).

## 2. Archive transfer for large batches

Even with item 1, full uploads still happen (first deploy, new server, a big
dependency update). Send many files as one archive instead of one by one.

- **When.** If a deployment has at least `transfer.archive_threshold` files
  to upload (config, default 200; 0 disables archives), and the server allows
  it, upload them as one archive.
- **How.**
  1. Build a `tar.gz` of exactly the files to upload (paths relative to the
     shipped root, regular files and their modes; no symlinks escaping the
     root, no absolute paths, no `..`).
  2. Upload it over SFTP to a temp name inside `remote_path` (e.g.
     `.ferry-<random>.tar.gz`).
  3. Extract over SSH, from `remote_path`, into a temp directory next to it,
     then move each file into place, so a half-extracted archive never
     overwrites live files: e.g. extract to `.ferry-<random>/`, then a single
     remote shell step that renames each extracted file over its target
     (creating directories). Keep the "each file appears atomically" property
     the per-file upload already has; document the exact commands.
  4. Remove the archive and the temp directory, also on failure (best
     effort, logged).
  5. Deletes still run as today, after the uploads.
- **Capability check, with fallback.** Before the first archive transfer to a
  server (and cached per server, re-checked when the server's host or user
  changes), run a harmless probe over SSH (`tar --version`, `gzip --version`,
  and whatever the move step needs). If the probe fails, or extraction fails
  for any reason, log why and fall back to per-file SFTP for that deployment,
  so a host without `tar` still deploys. Never fail a deployment only because
  the archive path is unavailable.
- **Per-server override.** Server gains `transfer_mode`: `auto` (default,
  the threshold rule above), `files` (never archive) or `archive` (always
  archive when there is anything to upload, still with fallback). Settable
  with the server API, returned on every server response.
- **Commands only through the existing remote command runner**, with the
  same locale handling and timeouts as `before_commands`/`after_commands`,
  and with every path shell-quoted. No user-controlled string reaches a shell
  unquoted.
- **Cancel** between the archive upload and extraction leaves the server
  untouched apart from the temp files, which are cleaned up.
- **Logging.** The transfer step says which mode it used and why (threshold,
  forced, fallback reason), the archive size, and timings for upload and
  extraction.

## 3. Release

- README: rewrite the transfer section of the pipeline description, the
  build outputs paragraph ("uploaded in full, every time" is no longer true),
  the new server field and deploy option, the config key, and the preview
  fields.
- Changelog entry, tag **v0.3.0**, deploy to the LXC with `ferry-update`.
- End with a short summary of API changes for front ends: new fields, new
  options, changed preview response, anything a client must handle.
