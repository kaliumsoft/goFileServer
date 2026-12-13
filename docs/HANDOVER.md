# Handover — ncclone

Read this first. Then read `docs/DESIGN.md` (architecture) and `README.md` (how to run).
Last updated: 2026-12-12.

## Current state

Shares and Account use admin-style section tabs. Outgoing shares expand for link access and permission changes. The new share form opens for prefilled paths, errors and empty lists.
- Last commit `985f1ab`: audit repairs (pending-sec items 9–34) with regression tests, pushed to `origin/master`.
- Uncommitted since then: quota units changed to GiB (`admin.go`, `admin.html`); `humanBytes` removed (template func `bytes` now uses `sizeText`, 1024-based); LOCK response XML uses `dav.escape`; account page redesigned (`templates/account.html`, account styles at end of `static/app.css`: header with storage meter, Profile and Password side by side, full-width app passwords and sessions; handlers unchanged); this file.
- `go test ./...`: 186 pass, 14 packages, SQLite only.

## How to verify
```
go build ./... && go vet ./... && go test -count=1 ./...
# PostgreSQL (disposable container, no host mounts):
docker run -d --rm --name ncc-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ncc -p 55432:5432 postgres:17-alpine
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 ./...
```
- `-race` needs gcc, not available on the dev box. CI runs it on Linux.
- `cmd/ncclone/e2e_test.go` drives the HTTP stack like the desktop client (Login Flow v2, PROPFIND, PUT, chunked upload, MOVE, COPY, DELETE, app-password revoke).

## Package map
| Package | Owns |
|---|---|
| `config` | YAML config: `oidc`, `retention`, `trusted_proxies`, `uploads`, `thumbnails` |
| `db` | SQLite/Postgres via `otelsql`; `?` rebound to `$n`; migrations `schema/{sqlite,postgres}/NNN_*.sql` (001–009) |
| `kv` | TTL store (sessions, login flow, throttling). DB-backed or Redis (`redis_url`) |
| `storage` | Backends: `Local` (`os.Root`), `S3` (minio-go, mount-only) |
| `files` | filecache, ETags, folder sizes, reconcile, versions, trash, cross-storage transfer, `file_operations` journal, prune, staging sweep, recover |
| `users` | accounts, bcrypt, app passwords, groups, OIDC provisioning, sessions |
| `auth` | Basic / app password / session cookie, throttling, same-origin check |
| `vfs` | **Authorization layer.** All user-facing file operations go through it. Shares, mounts, group folders, locks, reservations, activity, notifications, favorites |
| `dav` | WebDAV, chunked upload v2, LOCK/UNLOCK, trashbin, versions. Routes through `vfs` |
| `ocs` | status, capabilities, user, shares, sharees, app-password revoke |
| `web` | Browser UI: files, shares, trash, versions, admin, account, activity, notifications, search, thumbnails, jobs, OIDC login |
| `telemetry` | OTLP traces/metrics, only when `OTEL_EXPORTER_OTLP_*` is set |

## Open items

### Must decide or verify before internet exposure
- Re-run a security review. Review #2 fixes are in; the review was code reading only.
- Not yet reviewed: `files.Put/MoveTo/CopyTo`, S3 backend, password and app-password hashing, users/groups admin handlers, group-folder and mount add/update, `web/account.go`, version and trashbin MOVE bodies. Also `govulncheck` and a secrets scan.
- `pending-sec.md` items were not re-checked after the audit repairs.
- Secrets stored unencrypted: S3 keys in `storages.config`, OIDC client secrets in `oidc_providers`.
- Login counters: a store outage fails closed only for the account-password Basic branch (503). Other paths are not handled.
- `.ncc` hiding is case-sensitive (matters on Windows/macOS hosts).
- Real proxy must append to `X-Forwarded-For`; this is not enforced.
- Distributed password guessing needs 2FA or captcha; there is no account-wide lock on purpose.

### Not verified
- PostgreSQL not run for the latest batch. Untested on Postgres: migrations 003 (OIDC), 004 (group folders), 005 (share parent), 009 (indexes); activity search `LIKE`.
- `-race` not run for the audit batch.
- S3 verified once against iDrive e2 only (`TestS3Live`). Not against MinIO.
- OIDC not tested against a real IdP (Authentik). No RP-initiated logout.
- Redis: TLS and cluster untested.
- Desktop client not tested with: large files and chunked upload, versions and trash restore, shares, S3/mount folders, rename/move storms.
- Browser not checked: paged folder listing (page navigation, `sessionStorage` selection, select-all, delete-all dialog); light theme on admin SSO tab; keyboard walkthrough of admin; narrow screens for some pages. Account page redesign not viewed in a browser (checked by tests and template reading only).
- Telemetry tested with unit tests only, not a live collector.

### Known gaps (by design or deferred)
- **Chunked upload:** chunks stay staged until the closing MOVE. Assembly spools the file a second time, so peak disk is about 2× the file. Single spool needs `vfs.Put` to take a re-readable multi-file reader.
- **Locks:** in memory (lost on restart), single node, per user view.
- **Quota:** the whole source size is checked up front. Uploads during a copy can overshoot. Reservations are in memory (a restart forgets them, which is safe). Account page does not show in-flight bytes.
- **Quota units:** `quota_gb` is GiB. Quotas stored before this change keep their bytes: a stored 1e9 bytes now reads back as `0.93` GiB.
- **Group folders:** trash and versions are not counted in the folder quota. Deleting a folder keeps its files on disk. A folder named like a member's own top-level item shows as `Name (2)` for that member.
- **Mount path edit:** creates a new storage row. Shares and trash of files that only existed in the old path stop working.
- **Mount rescan:** web rescan runs inside the request (use the CLI for big buckets). No CLI `mount add`.
- **Shares:** shares created before migration 005 have no parent and are not capped to their parent's expiry.
- **Activity:** not recorded for share expiry edits, mount rescans, or changes made outside the app. Events in admin mounts and group folders reach only the actor. No pagination beyond id cursors. Search window is 20000 rows.
- **Notifications:** shares only. No email or push.
- **Jobs:** not persisted (a restart forgets them). Item-level progress only, no byte-level cancel for S3 mid-object. Errors joined per item; bulk actions stop at the first error.
- **Zip:** skips unreadable files silently. No size cap.
- **Thumbnails:** cache has no size cap; no WebP, HEIC or SVG.
- **Favorites:** not exposed over DAV (`oc:favorite`), so the desktop client does not see them.
- **Sessions:** per browser only (no device names).
- **Move/Copy:** empty folders inside a dropped or chosen folder are not created. No drag-and-drop from the picker.
- **Admin SSO and mount secrets:** not editable in place (unmount and re-add).
- **Telemetry:** no per-job metrics, no Prometheus pull endpoint, no log export, no gRPC.
- **Shortcuts:** `grep -rn "shortcut:"` lists known limits in code.

### Decisions made
- `escape` (XML) and `html.EscapeString` unified on `dav.escape`.
- Size display: `sizeText` only (1024 units). `humanBytes` removed.
- Quota input and display: GiB.
- Render helpers kept as they are: package `render` (headers, template), `h.render` (adds `BasePath`), and the page builders `renderAccount`, `renderAdmin`, `renderShares`. Merging them would not remove code.

## Roadmap (not started)

### R1. Migrate from a remote ownCloud/Nextcloud server
- Admin or user enters remote URL, username and app password. ncclone copies the account's files via the remote WebDAV (`/remote.php/dav/files/{user}`): PROPFIND depth-1 walk, GET each file, write through `vfs.Put` with remote mtime. No new dependency.
- Resumable and idempotent: `migrations` table (id, owner, remote URL, remote user, state) and `migration_items` (remote path, etag, size, status). Re-run skips items whose etag and size match. Dry run counts files and bytes.
- One-way, read-only on the remote. Credentials not stored after the run (or encrypted, if re-sync is wanted). Respect quota, bandwidth limit option, per-file size limit. Verify with `OC-Checksum` when the remote sends one.
- Not in v1: shares, comments, tags, favorites, calendars, contacts, trash and versions of the remote. Users must exist locally first.
- Tests: e2e against a second ncclone instance, including an interrupted and resumed run.

### R2. Tiered storage (cold files move, reference stays)
- Rule example: `*.jpg` not accessed for 2 years moves to the S3 mount. `filecache` row keeps id, path, size, ETag, share and version links. Only bytes move.
- Data model: nullable `filecache.tier_storage_id` and `tier_path`; `filecache.accessed_at` flushed in batches (in-memory map, every minute); `tier_rules` table (owner scope, glob or MIME, min age, target storage, enabled).
- Seam first: every reader must go through one `files.Open(entry)`. Current direct readers: DAV GET, zip, thumbnails, previews, version restore, chunked assembly. This refactor is the real cost.
- Mover (janitor job): select candidates, copy to target, verify size (and checksum), set `tier_*` in one transaction, delete local bytes. Copy before row change; orphan target blobs are harmless. Lock only around the row update and local delete.
- Design before building:
  - `reconcile` must not drop tiered rows as missing.
  - Overwrite or delete of a tiered file removes the remote blob. Move and rename only touch the row.
  - Decide whether old versions tier with their own age.
  - Reads stream from the target (no recall in v1).
  - Show egress and request cost and the single-point-of-failure risk in the rule editor.
- Order: (1) `files.Open` seam, no behavior change; (2) `accessed_at`; (3) migration and mover with one hard-coded rule under test; (4) rules table and admin UI; (5) dry-run report.

## Next steps
1. Decide on the security review scope and run it before exposing the server.
2. Verify S3 against MinIO and OIDC against Authentik.
3. Run the PostgreSQL suite and `-race` on Linux for the latest batch; fix any failures.
4. R1 migration from a remote server, then R2 tiered storage.
5. Later: persist jobs, parallel S3 copies, worker and fsync settings, job metrics, Prometheus endpoint.

## Conventions
- Paths are slash-separated and relative, `""` is root. `.ncc/` is reserved per storage for tmp, versions and trash.
- Every write gives the item and all ancestors new ETags. `files.bump` does this.
- Known limits are marked `// shortcut: <limit>, <when to upgrade>`.
- Download paths use `dav.SafeDownload` (`nosniff`, `CSP: sandbox`, attachment disposition). Do not bypass for new download paths.
- Use one shared `vfs.Service` (per-file path locks in `vfs/locks.go` only work as a singleton).
- Write files with LF line endings.
- Update this file after every finished item, decision and discovered gap.
