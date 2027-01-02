# KaliumStorage

[Website](https://kaliumsoft.dev/kaliumstorage/)

KaliumStorage is a self-hosted file server for storing, sharing and syncing files. It provides a browser interface and a WebDAV API compatible with the Nextcloud desktop client, so you can access files from the web or keep folders in sync across computers.

You can upload and download files, organize folders, share files with other users or through public links, and recover deleted files or earlier versions. It supports multiple users, group folders and OpenID Connect sign-in.

Files can live on local disks or S3-compatible storage, with SQLite or PostgreSQL storing accounts and file metadata. The server is written in Go and runs as the `kaliumstorage` binary or in Docker.

## Docker

Build locally with Docker Desktop or Docker Engine (Linux containers):

```sh
docker build -t kaliumstorage:local .
docker run -d --name kaliumstorage -p 127.0.0.1:8080:8080 \
  -v kaliumstorage-data:/data \
  -e KALIUMSTORAGE_BASE_URL=http://localhost:8080 \
  -e KALIUMSTORAGE_ADMIN_USER=admin \
  -e KALIUMSTORAGE_ADMIN_PASSWORD='replace-with-a-long-random-password' \
  kaliumstorage:local
```

Open http://localhost:8080. The image runs as UID/GID `65532:65532`; the named volume holds the SQLite database, files, versions, trash and upload staging. Keep that volume when replacing the container. Admin credentials are used only when the database has no users. Remove the bootstrap password from the container environment after creating the first admin.

For deployment, set `KALIUMSTORAGE_BASE_URL` to the public HTTPS URL and put a TLS reverse proxy in front. The server refuses to start with an https base URL unless `trusted_proxies` in the config file lists the proxy's address; without it, every client would share the proxy's address for login and public-link throttling. For PostgreSQL, Redis, file-based [OpenID Connect](#single-sign-on-with-authentik) or other settings, mount your config read-only and use `-e KALIUMSTORAGE_CONFIG=/config/config.yaml`. For example, add `--mount type=bind,source=/absolute/path/config.yaml,target=/config/config.yaml,readonly` to `docker run`. Keep `data_dir: /data`; leave the SQLite DSN empty unless selecting PostgreSQL. The config must be readable by UID 65532, and any bind-mounted storage must be writable by that UID. Do not copy secrets into the image.

Nextcloud clients are told the server is Nextcloud 35.0.4. To report another version, set `nextcloud_version` in the config file or `KALIUMSTORAGE_NEXTCLOUD_VERSION` (3 or 4 numbers).

Run admin commands with `docker exec kaliumstorage /usr/local/bin/kaliumstorage user list`. Verify a local image with `bash scripts/test-docker.sh kaliumstorage:local` (requires Docker, Bash and curl).

`kaliumstorage -version` prints the version, commit, build time (UTC), Go version and platform. Administrators also see the version, commit and build time at the foot of the web pages.

CI tests Go on Linux (with PostgreSQL and the race detector). If a change touches only `docs/` and Markdown files in the root folder, the `test` check passes without running the tests. It does not build or test the Docker image; run `scripts/test-docker.sh` locally before a release. CI never publishes images, on pull requests or on pushes to `master`.

To release, run the **Release** workflow from the default branch in GitHub Actions, or use `gh workflow run release.yml --ref master`. It releases the highest stable tag, such as `1.0.0` or `v1.0.0`. To release another tag, fill in the `tag` field or add `-f tag=1.0.0`. A tag that does not exist yet is created on the current `master`, and must be higher than all others. The tag must be on `master` and not released before. Concurrent release runs are serialized. It runs the same CI checks on the tagged commit. The GitHub release has static Linux binaries for amd64 and arm64 with a `SHA256SUMS` file. The Docker image is Linux amd64 only. The workflow publishes the image with version, major/minor, SHA and `latest` tags (an older tag does not move major/minor and `latest`), then creates the GitHub release with commit notes and the pull command. Tag creation alone does not publish an image. Published images can replace `kaliumstorage:local` in the command above. GHCR package visibility is managed in GitHub; private images require `docker login ghcr.io`.

Set `activity: false` to stop recording the Activity page. Existing events stay.

Stored files are fsynced before a PUT is answered. Set `fsync: false` in the config to skip that for faster uploads, but a file the client was told was saved can be lost on a crash or power failure.

## Single sign-on with Authentik

This example uses `https://cloud.example.com` for KaliumStorage and `https://auth.example.com` for Authentik. Substitute your public URLs. Keep a local admin session open while you test.

### Register KaliumStorage in Authentik

1. Create an application with the slug `kaliumstorage` and an [OAuth2/OpenID Connect provider](https://docs.goauthentik.io/add-secure-apps/providers/oauth2/). Choose a confidential client and enable the **Authorization Code** grant. KaliumStorage uses PKCE (S256).
2. Open **Admin → Single sign-on → Add a provider** in KaliumStorage. Enter `authentik` as the **Provider ID** and click **Copy URL**. Register the copied URL in Authentik as a strict redirect URI. For this example it is `https://cloud.example.com/login/oidc/authentik/callback`.
3. Select a signing key and the `openid`, `profile` and `email` scope mappings. Include claims in the ID token. Copy the issuer URL, client ID and client secret from Authentik.

### Connect KaliumStorage

Return to the provider form. Expand **Scopes, profile and group access** for the optional fields. Enter the values below and click **Save provider**.

| Field | Value |
| --- | --- |
| Provider ID | `authentik` |
| Button name | `Authentik` |
| Issuer URL | `https://auth.example.com/application/o/kaliumstorage/` including the trailing slash |
| Client ID | The provider’s client ID, for example `kaliumstorage` |
| Client secret | Paste the exact secret. When editing, leave this blank to keep the saved secret. |
| Scopes | Leave blank for `openid profile email` |
| Groups claim | Enter `groups` to sync memberships when the ID token contains a list of group names |

For group sync, check the Authentik `profile` mapping first. If it already supplies `groups`, the default scopes are sufficient. If a separate mapping supplies the claim, add its scope to the full list, for example `openid profile email groups`. Leave **Admin groups** and **Admin claim** blank unless you intend to grant administrator access.

To configure the provider in YAML instead, replace `oidc: []` with `oidc:` in your copy of [config.example.yaml](config.example.yaml), uncomment the provider block, fill in your values and restart KaliumStorage. Edit file-defined providers in the file. Keep the provider ID stable after the first sign-in. KaliumStorage identifies accounts by provider ID and subject, even when two accounts share an email address.

### Link a login to an existing account

If you already have a KaliumStorage account, sign in with its local password first. In **Account → Profile → Single sign-on**, enter that password again, choose **Link Authentik** and sign in to Authentik. Check that the provider shows as **Linked**. You can now use either login with the same username and files. Matching email addresses or usernames alone never link accounts. To remove a login, enter your password and choose **Unlink**; an administrator can also do this under **Admin → Users**. Unlinking does not end sessions: change your password to sign out anyone who used that login.

If you already signed in through Authentik and got a second account, contact an administrator. Only an administrator can merge an SSO-only duplicate into a local account.

1. In **Admin → Users**, open the duplicate. Verify the provider and both usernames with the owner. The SSO login will give access to the destination account.
2. Choose **Merge**, enter the local username to keep and type the duplicate username to confirm. Ensure the destination has room for the files and no existing `Files from <duplicate>` folder.
   The merge runs in the background and shows its progress at the top of the page; it can be cancelled. A server restart stops it, so start it again.
3. Check that the local account can sign in both ways and open **Files from <duplicate>**. The duplicate is disabled and its sessions and app passwords are revoked. The original home stays with the disabled account as a recovery copy. Shares, group memberships, access grants, mounts, trash and version history stay separate. Provider claim mappings still apply at the next SSO sign-in.

### Test sign-in

Open a private window, choose **Authentik** on the KaliumStorage sign-in page and sign in. Check the user’s memberships under **Admin → Groups** after sign-in.

- **The identity provider refused the sign-in.** Check the authorization code grant, the exact redirect URI and the user’s access to the application.
- **Sign-in could not be completed.** Check the KaliumStorage log for `oidc exchange`. For `invalid_client`, verify the client ID and paste the secret again. A trailing space or a shell prompt copied with the secret can cause this error.

## Upgrade note: the internal storage folder is renamed

The internal folder of every storage (versions, trash and temporary files) is now `.kaliumstorage`; it was `.ncc`. The first start renames it on all local disks and buckets and rewrites the database to match.

1. **Back up the database first.** Rolling back to an older version is not possible without that backup: the old version does not find `.kaliumstorage`. Restoring the backup also means renaming the folders back to `.ncc` by hand.
2. Stop every server and command that uses the database, on all hosts.
3. Make all storages reachable: mount the disks and check the bucket keys.
4. Preview with `kaliumstorage -config config.yaml upgrade -dry-run`. It reports each storage and each database table and changes neither.
5. Start the server.

In a bucket the objects are copied, verified by name and size, and the old ones are deleted only after the database is saved. This needs time, free space for a second copy and permission to write and delete. An interrupted upgrade continues at the next start. Commands such as `user`, `mount` and `scan` are refused until it has finished.

The server does not start, and leaves the database unrewritten, when a storage it needs is unreachable, missing or empty, or when both folders hold files. A folder of your own named `.kaliumstorage` in the root of a storage must be renamed with the old version first: the name is reserved now. `.ncc` stays reserved in this version.

## Moving from SQLite to PostgreSQL

Stop the server, set `database.driver: postgres` and `dsn` in the config, then run:

```sh
kaliumstorage -config config.yaml db migrate-sqlite -from /path/to/kaliumstorage.db -dry-run   # copy and verify, roll back
kaliumstorage -config config.yaml db migrate-sqlite -from /path/to/kaliumstorage.db           # copy, verify, commit, rename the SQLite file
```

The copy runs in one PostgreSQL transaction. Row counts and content digests of every table must match the SQLite source before it commits. The target must be empty. Files on disk are not moved. Keep the renamed `.migrated-*` file as a backup.

## Managing users from the command line

`kaliumstorage -config config.yaml user list|add|passwd|delete|enable|disable|admin`. It reads the database directly, so it works with the server stopped or running. Lost the admin password: `kaliumstorage -config config.yaml user passwd admin`.

A mount's local path or S3 prefix may contain `{username}`, for example `homes/{username}`. The part before it (`homes`) is one storage; each user the mount is visible to sees only their own folder in it, created on first access. The shared trash is limited to the user's own folder. A user who leaves the group loses the mount but the files stay. A new user created with a deleted user's name gets a new home folder with a random suffix (`home/<name>-xxxxxxxx`); the old files stay with the deleted account. Such a mount cannot be SLM-only. SLM jobs and `kaliumstorage scan` treat the base folder like any mount, so they also cover folders added outside KaliumStorage.

`kaliumstorage -config config.yaml mount list` shows the mounts; `mount rescan [id|all]` reads a mount's whole tree now. Outside watched local mirror sources, external edits appear as users open folders or run a rescan. `kaliumstorage scan [-u NAME | -m NAME|ID | -s ID] [-p PATH] [-v] [-P]` (long forms `--user`, `--mount`, `--storage`, `--path`, `--verbose`, `--progress`; refused while the server runs, like `mount rescan`) also reads every file of the chosen home, mount or storage, or only those under PATH, records its SHA-256 and lists files that no longer match it. `-v` lists every file read; `-P` prints the files and bytes read so far every few seconds.

A local storage is refused when its folder is empty or has no `.kaliumstorage` folder while the database lists files or mirror copies on it, because that is what an unmounted disk looks like. The log names the folder. Mount the disk and the next request works, without a restart.

If you emptied or replaced the disk on purpose, or restored it without `.kaliumstorage`, create the file `.kaliumstorage/accept-empty` in that folder. The server must be able to write to `.kaliumstorage`. It deletes the file when it opens the storage. Files missing from the disk then leave the index, with their shares and versions, when their folder is listed. Open the folder or run `mount rescan` right away: if the server restarts first, a storage that is still empty is refused again.

## Storage Lifecycle Management

SLM implementation status, phase checklists, operational limits and verification steps are in [`docs/STORAGE-LIFECYCLE.md`](docs/STORAGE-LIFECYCLE.md). The current implementation is on `devel/v1.0.0`; source retirement is not available.

## Storage Lifecycle Management

SLM implementation status, phase checklists, operational limits and verification steps are in [`docs/STORAGE-LIFECYCLE.md`](docs/STORAGE-LIFECYCLE.md). The current implementation is on `devel/v1.0.0`; source retirement is not available.

## Database tests

`rtk go test -count=1 ./...` uses temporary SQLite databases and file roots. Set `KALIUMSTORAGE_TEST_PG` to a disposable PostgreSQL DSN to run the shared database fixtures on PostgreSQL instead. Each fixture creates and removes its own schema; the database role needs permission to create schemas. Existing schemas and the checkout's `data/` are not used. CI runs the suite on Linux with PostgreSQL.

For live test traces, copy the `OTEL_*` settings from `start.ps1` into the test process without running that script (it starts the server). Use `OTEL_TRACES_SAMPLER=always_on` and `OTEL_SERVICE_NAME=kaliumstorage-pg-tests`. Database test packages initialize and flush OTLP automatically, and exporter errors fail the run.

## Server access and sync

Forwarded requests over HTTP or HTTPS require a peer listed in `trusted_proxies` and a valid `X-Forwarded-For` chain. The server returns HTTP 400 for untrusted or malformed forwarding information. Configure the proxy to append the connecting address. A proxy that sends no forwarding headers appears as a single direct client.

The server processes up to eight Depth 1 file listings at once. Further requests wait. A listing includes the entire folder, even above 100,000 children.

WebDAV locks persist in `data_dir/dav-locks.json` until expiry or release. Keep this file private and writable by the single server instance. An invalid snapshot stops startup.

A share works only while its item is in the sharer's own home. What a recipient deletes, moves out or overwrites stays in the owner's trash or older versions, and only the owner can delete it permanently. Older versions need edit rights on the file. One user can have 500 shares with users and groups; public links do not count.

Web and OCS recipient searches require the exact username. They share a limit of 30 searches per minute per signed-in user. Group names still support partial matches.

## Server logging

`server start` defaults to text on stderr at INFO. Set `logging.file.path` to append to a file too.
For file only, set `logging.console.enabled` to false. Restart to apply changes.

```yaml
logging:
  console: {enabled: true, format: text, level: info}
  file: {path: /var/log/kaliumstorage/server.log, format: json, level: debug}
```

Each output accepts `text` (key=value) or `json` (one object per line). Omitted formats default to text.
Each level includes the levels above it in this table.

| Minimum level | Events |
| --- | --- |
| ERROR | Server startup or shutdown fails, recovery fails, HTTP server failures |
| WARN | A retry or fallback is needed, a replica is quarantined, cleanup fails |
| INFO | Server starts or stops, an admin is created, a rescan finishes, a missing file is restored |
| DEBUG | Routine mirror jobs, replica reads, file changes and client cancellations. `debugf` is an alias for `debug`. |
| TRACE | Individual HTTP requests with method, endpoint category, status, duration, protocol and declared body length |

Use a private directory outside served storage. Create it first and make it writable by the server.
Relative paths use the process working directory. New files use mode 0600 on Unix. Existing permissions stay unchanged.
Logs can include usernames, IPs, file names and errors. Limit access and arrange external rotation.
Restart after renaming a log file. TRACE is independent of OpenTelemetry.

Invalid levels or formats, no enabled output, or failure to open the file stop startup with an error on stderr.
If a later write fails, the server reports the first failure on stderr and keeps trying the file.

## Monitoring (OpenTelemetry)

Off by default. Set the standard OTLP variables and restart to send traces and metrics to a collector, Grafana, Jaeger and so on:

```
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318   # OTLP over HTTP
OTEL_SERVICE_NAME=kaliumstorage                           # optional, this is the default
```

Or set the same in the config file. Each key overrides its environment variable; keys you leave out keep using the environment:

```yaml
telemetry:
  endpoint: "http://localhost:4318"        # base URL; /v1/traces and /v1/metrics are appended
  traces_endpoint: ""                      # full URL, overrides endpoint for traces
  metrics_endpoint: ""                     # full URL, overrides endpoint for metrics
  service_name: "kaliumstorage"
  resource_attributes: {deployment.environment: "test"}   # OTEL_RESOURCE_ATTRIBUTES
  headers: {}                              # OTEL_EXPORTER_OTLP_HEADERS; may hold tokens
  traces_sampler: "parentbased_always_on"  # always_on, always_off, traceidratio, parentbased_* variants
  traces_sampler_arg: 1.0                  # OTEL_TRACES_SAMPLER_ARG, 0 to 1, for the traceidratio samplers
slm:
  time_scale: 1                            # test only: 288 makes one policy day five minutes (env KALIUMSTORAGE_SLM_TIME_SCALE)
  check_interval: 1h                       # how often the background mirror check runs
  parallel: 4                              # copies uploaded to object stores at once, 1 to 32
  recheck_after:                           # least time between two read-backs of one replica, per storage kind
    s3: 365d                               # left out: 365d
    local: 30d                             # left out: 24h
```

Credentials and paths stay environment-only: `KALIUMSTORAGE_CONFIG`, `KALIUMSTORAGE_ADMIN_USER`, `KALIUMSTORAGE_ADMIN_PASSWORD`, `KALIUMSTORAGE_PASSWORD`.

You get a span and the standard `http.server.*` metrics (duration, sizes) for every request, a `files.transfer` span for every copy or move (with file count and bytes), and a `kaliumstorage.lock.wait` histogram showing how long requests wait for file locks. Requests that wait for a lock get a `vfs.lock.wait` span; uploads get `vfs.put.body` (or `dav.upload.chunk.body`) spans with the bytes read from the client. Span names hold the method and the kind of endpoint (`GET dav files`, `POST web jobs`), never file paths or user names.

SLM adds `kaliumstorage.slm.jobs` with `action` (`copy` or `tier`) and `result` (`done` or `failed`) attributes, plus `kaliumstorage.slm.bytes` with the action attribute. These attributes are bounded; paths, users, storage IDs and object keys are never metric labels. Alert when failed jobs stay nonzero for 15 minutes, when failures exceed 5 in 10 minutes, or when bytes increase without completed jobs for longer than your largest file needs. `kaliumstorage.slm.bytes` counts bytes as they are sent, including those sent again after an error. Use `kaliumstorage.slm.bytes` as the transfer-volume signal for provider cost budgets. OTLP export is the delivery path; alert routing and budget notifications belong in the collector or monitoring system.

### Continuous mirror policies

Enable `slm.worker: true`, choose one or more distinct SLM-only storages and approve a mirror preview. The worker is off by default; while it is off, Admin > Storage lifecycle shows a warning, and jobs only wait. Each destination has its own optional prefix. Approval covers future matching files for that revision. Saving an edit requires another approval. Running a mirror job copies the matching files once and then keeps mirroring new and changed files; its status says whether the initial copy is running or done. **Pause policy** suspends new copy claims of a mirror, and **Resume policy** continues with the waiting files and finds files that changed during the pause. An edited mirror keeps its old settings until a new job is run. The worker uploads up to `slm.parallel` copies (default 4) to object stores at once, and each upload holds one 16 MiB part in memory. Deletes and copies to local storages run one at a time. Migration 028 preserves existing approvals and maps each legacy mirror to one required destination with a minimum of one.

All destinations receive a copy of the same file version. Required copies run first, then secondary, then optional. Within each role, lower priority numbers run first. Reads and recovery prefer the configured order. A file meets the protection target when every required destination and at least the minimum number of distinct destinations hold verified copies of its current version. Optional copies count. The source and older versions do not count. Check physical independence yourself, since different mounts may share a disk or bucket.

A mirror copy is verified before it is recorded. An object store returns a checksum (the ETag) for each object, and KaliumStorage compares it with the MD5 it computes from the source, so nothing is downloaded. When the checksum proves nothing, for example on a local storage or with KMS encryption, KaliumStorage reads the copy back in full and compares its SHA-256. On such an encrypted bucket, the server-side copy to the final name is checked by size only. An object over 5 GiB is read back once after that copy. A matching checksum shows that the store received the right bytes. It does not prove that the stored bytes are still intact. The background check reads each copy back for that: by default every 24 hours on local storages and every 365 days on other storages. `slm.recheck_after` changes that, with one value for all storages (`recheck_after: 30d`) or one per storage kind (`local`, `s3`). A value is in whole days (`30d`), a duration such as `24h`, or `never`. In the per-kind form, a kind that is left out, and `0`, keep the default. `never` turns off only this full read-back: missing files and changed sizes are still noticed. Restoring a missing file always reads the copy in full and compares SHA-256.

Adding a destination backfills matching files after approval. Reordering leaves verified copies in place. Removing a destination keeps its replicas until an administrator explicitly requests cleanup for the old storage and prefix. The worker checks up to 64 current replicas per minute for missing objects or size changes. Same-size corruption is detected during checksum verification.

With **Restore missing files from mirror** enabled, an approved policy checks for missing source files at worker startup and roughly every ten minutes. While recovery is pending, the web UI and WebDAV keep a missing file visible and readable if its parent folder remains and the current approved policy revision has a verified copy of that version. This also applies to a file deleted directly on disk while its folder remains: it is restored. Files deleted or renamed in KaliumStorage are not restored, nor are files whose whole folder was deleted on disk and then noticed by KaliumStorage; the copies of deleted files move to the mirror trash. If the newest replica is missing, corrupt or quarantined, recovery tries other copies of that version before older verified copies from that policy. The restored file may lack recent edits.

**Mirrors are eventually consistent.** A write succeeds once the main storage has the file; the copy follows in the background. Until the backlog is done, a mirror can miss new files, hold older versions, or still show a file under its old name or after it was deleted. With a large mirror, a rename or delete can wait up to about a minute before it is processed, and longer while a destination is offline. If the main storage is lost, changes that were not copied yet are lost with it. **Admin → Performance** shows how many copy jobs are waiting.

Approved continuous mirrors react to uploads, copies, moves and restores as soon as KaliumStorage commits them. The worker checks for new local source roots every five seconds and groups filesystem events until a path stays quiet for 400 ms. Copy time depends on the worker backlog. The worker also scans filecache at startup and every minute in pages of 1,000 files. Refresh the folder or run a mount rescan for external bucket edits or local changes missed while watches were offline or overloaded. The optional destination prefix is relative to the storage root. Different prefixes can share one destination.

A mirror keeps the source folders and file names under `<destination prefix>/<mount name>/` (homes under `home/<user>/`, group folders under `groups/<name>/`), so files can be copied straight back. The full path on the storage is `<mount prefix>/<destination prefix>/<source name>/<path>`, where the source name is the mount name, `home/<user>` or `groups/<name>`. A file that already lies at that path with the same content is reused instead of copied again, and from then on belongs to the mirror like any copy. A different file there is kept in `.versions/`. When a file changes, the previous copy moves to `.versions/` with a number appended. Renaming or moving a file in KaliumStorage renames its copy. Copies of deleted files move to `.trash/` and are removed after the job's "Keep deleted files" days (default 30; -1 removes them at once, 0 keeps them).

Overwrites and renames create new replicas. Deleting a source keeps its backups. Monitor retained bytes in Admin because older replicas remain until explicit cleanup. Tiering stays manual.

## SLM deferred scope

Phase 10 keeps these capabilities out of the default product. Future priority is: encryption and key management; immutability and recovery; credential separation and independent workers; then filesystem integration, audit retention and compression. Each needs a separate design, threat model, migration plan, cost estimate and approval. Operational job records remain required. Deduplication is out of scope. Current placement remains unencrypted and source retirement is not available.

## License

GNU AGPL-3.0, see `LICENSE`. If you run a modified version as a network service, you must offer its source to its users.
