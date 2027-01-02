# ncclone — design

A file server that speaks the Nextcloud sync protocol, without the rest of Nextcloud.
No calendar, contacts, talk, office, apps, notifications, activity.

## Decisions (agreed 2026-12-10)

| Topic | Choice |
|---|---|
| Language | Go, one static binary, web UI embedded (`html/template` + small vanilla JS, no Node build) |
| Metadata DB | SQLite (default, pure Go `modernc.org/sqlite`) **and** PostgreSQL (`pgx`) |
| File storage | Storages = local directory or S3 bucket/prefix. Mounted per user, per group, or for everyone at a path. Every user gets a home storage. |
| Web UI | End users: browse, upload, download, shares/links, versions, trash. Admins: users, groups, quotas, storages and mounts. |
| SSO | Generic OIDC, several providers at once. Authentik is the reference provider. Users are created on first login, and groups and admin rights can come from the token's claims. |
| Cache | Short-lived shared state goes in the `kv` package, backed by the DB. Redis can be dropped in later; it is needed only when running more than one server. |

## Compatibility surface (Nextcloud desktop client)

- `GET /status.php`
- Login Flow v2: `POST /index.php/login/v2`, browser page `/index.php/login/v2/flow/{token}`, `POST /index.php/login/v2/poll`
- Client then uses HTTP Basic with `loginName:appPassword` on everything below
- OCS: `/ocs/v{1,2}.php/cloud/capabilities`, `/ocs/v{1,2}.php/cloud/user`, `DELETE /ocs/v2.php/core/apppassword`, share API `/ocs/v2.php/apps/files_sharing/api/v1/shares`
- Our own sync client only: `GET /api/sync/v1/version` returns the server's real version as plain JSON to a signed-in user. `status.php` and capabilities keep the imitated Nextcloud version (default 35.0.4; `nextcloud_version` or `NCCLONE_NEXTCLOUD_VERSION` overrides it, 3 or 4 numbers, else startup fails)
- File search in the Nextcloud apps: `/ocs/v2.php/search/providers` and `/ocs/v2.php/search/providers/files/search?term=…&limit=…&cursor=…`. It compares names only and skips SLM-only volumes. `vfs.Search` serves it and the web page `/search`
- WebDAV: `/remote.php/dav/files/{user}/…` (+ legacy `/remote.php/webdav/…`)
- Chunked upload v2: `/remote.php/dav/uploads/{user}/{transfer}/…`

## Data model

The DB is the source of truth for file identity (file ID, ETag). Storages hold the bytes, at their real paths,
so an S3 bucket or local folder stays readable outside the app. The exception is a file moved by a tier policy:
its bytes are only on the tier storage (table `slm_tiered`), and its real path is empty.

```
users(id, username, display_name, email, password_hash?, is_admin, quota, disabled)
groups(id, name)  group_members(group_id, user_id)
identities(provider, subject, user_id)          -- SSO links
app_passwords(id, user_id, name, hash, last_used)
storages(id, kind local|s3, config json)        -- home storages are rows too
mounts(id, storage_id, mount_point, user_id?, group_id?, read_only)   -- neither id = everyone
filecache(id, storage_id, path, parent_id, name, is_dir, size, mtime, etag, checksum)
versions(id, file_id, storage_id, blob_path, size, mtime, created_at)
trash(id, user_id, storage_id, blob_path, original_path, is_dir, size, deleted_at)
shares(id, owner_id, file_id, type user|group|link, share_with?, token?, permissions, password_hash?, expires_at, target_name)
kv(key, value, expires_at)                      -- sessions, login-flow tokens, locks
```

Each storage keeps its internal data in a reserved `.ncc/` folder at its root (`versions/`, `trash/`), which is hidden from listings and cannot be created by users.
Versions and trash copies stay on the same backend as the file. On S3 that is a server-side copy.

### User view (VFS)

A request resolves a user path → (storage, path in storage, permission mask) through the user's mount table:
the home storage at `/`, external mounts at their configured paths, and received shares at `/<target_name>`.
A share counts only while its item is in the sharer's own home.
The ETag of a folder that contains mount points is a hash of its own ETag and those mount roots' ETags.
That way a change inside a share or mount changes the receiver's root ETag, which is what the client polls,
without writing to other users' rows.

### Change detection

The app updates the ETag of every changed node and of its ancestors inside the same storage.
Changes made to external storages behind the app's back are picked up when someone lists the folder,
or when an admin rescans: `mount rescan [id|all]` (with the server stopped) or the rescan buttons on the admin Mounts tab.
There is no periodic scan.

## Planned storage lifecycle management

[Storage Lifecycle Management](STORAGE-LIFECYCLE.md) extends the default real-path model with optional managed placements for current files, versions and trash. Logical identity stays in the database even when local bytes move.

## Milestones

1. **Core sync**: config, DB plus migrations for both dialects, local users, admin bootstrap, app passwords, Login Flow v2,
   status/capabilities/user OCS, WebDAV, chunked upload v2, local storage. *Exit: the real desktop client syncs both ways.*
2. **S3 + mounts**: S3 backend, storages and mounts per user, group, or everyone, moves across storages, mount rescan.
3. **Versions + trash**: saved on overwrite and delete, restore, retention rules.
4. **SSO**: OIDC providers from the config file, works inside Login Flow v2, group and admin mapping from claims.
5. **Shares**: user, group and public link shares, permission bits, expiry, link passwords, public link page, OCS share API.
6. **Web UI**: file browser plus management pages for users and admins.
7. **Ops**: optional Redis `kv`, Docker image, docs.
8. **Generic WebDAV (maybe)**: `LOCK`/`UNLOCK` and `PROPPATCH` so Windows Explorer and macOS Finder can write (rclone and davfs2 already work against the same endpoint).
   Optionally a remote WebDAV server as a third storage backend.

## Out of scope

Server-side encryption, end-to-end encryption, federation, previews/thumbnails (client copes), activity/notifications, apps, SAML (add later if needed), bulk upload.
