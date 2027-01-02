# goFileServer (ncclone)

goFileServer is a self-hosted file server for storing, sharing and syncing files. It provides a browser interface and a WebDAV API compatible with the Nextcloud desktop client, so you can access files from the web or keep folders in sync across computers.

You can upload and download files, organize folders, share files with other users or through public links, and recover deleted files or earlier versions. It supports multiple users, group folders and OpenID Connect sign-in.

Files can live on local disks or S3-compatible storage, with SQLite or PostgreSQL storing accounts and file metadata. The server is written in Go and runs as the `ncclone` binary or in Docker.

## Docker

Build locally with Docker Desktop or Docker Engine (Linux containers):

```sh
docker build -t ncclone:local .
docker run -d --name ncclone -p 127.0.0.1:8080:8080 \
  -v ncclone-data:/data \
  -e NCCLONE_BASE_URL=http://localhost:8080 \
  -e NCCLONE_ADMIN_USER=admin \
  -e NCCLONE_ADMIN_PASSWORD='replace-with-a-long-random-password' \
  ncclone:local
```

Open http://localhost:8080. The image runs as UID/GID `65532:65532`; the named volume holds the SQLite database, files, versions, trash and upload staging. Keep that volume when replacing the container. Admin credentials are used only when the database has no users. Remove the bootstrap password from the container environment after creating the first admin.

For deployment, set `NCCLONE_BASE_URL` to the public HTTPS URL and put a TLS reverse proxy in front. The server refuses to start with an https base URL unless `trusted_proxies` in the config file lists the proxy's address; without it, every client would share the proxy's address for login and public-link throttling. With an https base URL the server also sends `Strict-Transport-Security` for one year: browsers then refuse plain http for that host name, on every port, so do not use the same name for a service without TLS. For PostgreSQL, Redis, OIDC or other settings, mount your config read-only and use `-e NCCLONE_CONFIG=/config/config.yaml`. For example, add `--mount type=bind,source=/absolute/path/config.yaml,target=/config/config.yaml,readonly` to `docker run`. Keep `data_dir: /data`; leave the SQLite DSN empty unless selecting PostgreSQL. The config must be readable by UID 65532, and any bind-mounted storage must be writable by that UID. Do not copy secrets into the image.

Nextcloud clients are told the server is Nextcloud 35.0.4. To report another version, set `nextcloud_version` in the config file or `NCCLONE_NEXTCLOUD_VERSION` (3 or 4 numbers).

Run admin commands with `docker exec ncclone /usr/local/bin/ncclone user list`. Verify a local image with `bash scripts/test-docker.sh ncclone:local` (requires Docker, Bash and curl).

`ncclone -version` prints the version, commit, build time (UTC), Go version and platform. Administrators also see the version, commit and build time at the foot of the web pages.

CI tests Go on Linux (with PostgreSQL and the race detector). If a change touches only `docs/` and Markdown files in the root folder, the `test` check passes without running the tests. It does not build or test the Docker image; run `scripts/test-docker.sh` locally before a release. CI never publishes images, on pull requests or on pushes to `master`.

To release, run the **Release** workflow from the default branch in GitHub Actions, or use `gh workflow run release.yml --ref master`. Like KyroTerm, it starts at `0.0.0` and then increments the patch of the highest stable tag (existing `v` prefixes are accepted). Concurrent release runs are serialized. It runs the same CI checks. The server binary is provided only inside the Docker image (Linux amd64); the GitHub release has notes and no binary files. The workflow publishes the image with version, major/minor, SHA and `latest` tags, then creates the GitHub release with commit notes and the pull command. Tag creation alone does not publish an image. Published images can replace `ncclone:local` in the command above. GHCR package visibility is managed in GitHub; private images require `docker login ghcr.io`.

Set `activity: false` to stop recording the Activity page. Existing events stay.

Stored files are fsynced before a PUT is answered. Set `fsync: false` in the config to skip that for faster uploads, but a file the client was told was saved can be lost on a crash or power failure.

## Moving from SQLite to PostgreSQL

Stop the server, set `database.driver: postgres` and `dsn` in the config, then run:

```sh
ncclone -config config.yaml db migrate-sqlite -from /path/to/ncclone.db -dry-run   # copy and verify, roll back
ncclone -config config.yaml db migrate-sqlite -from /path/to/ncclone.db           # copy, verify, commit, rename the SQLite file
```

The copy runs in one PostgreSQL transaction. Row counts and content digests of every table must match the SQLite source before it commits. The target must be empty. Files on disk are not moved. Keep the renamed `.migrated-*` file as a backup.

## Managing users from the command line

`ncclone -config config.yaml user list|add|passwd|delete|enable|disable|admin`. It reads the database directly, so it works with the server stopped or running. Lost the admin password: `ncclone -config config.yaml user passwd admin`.

A mount's local path or S3 prefix may contain `{username}`, for example `homes/{username}`. The part before it (`homes`) is one storage; each user the mount is visible to sees only their own folder in it, created on first access. The shared trash is limited to the user's own folder. A user who leaves the group loses the mount but the files stay. A new user created with a deleted user's name gets a new home folder with a random suffix (`home/<name>-xxxxxxxx`); the old files stay with the deleted account. Such a mount cannot be SLM-only. SLM jobs and `ncclone scan` treat the base folder like any mount, so they also cover folders added outside ncclone.

`ncclone -config config.yaml mount list` shows the mounts; `mount rescan [id|all]` reads a mount's whole tree now. Outside watched local mirror sources, external edits appear as users open folders or run a rescan. `ncclone scan [-u NAME | -m NAME|ID | -s ID] [-p PATH] [-v] [-P]` (long forms `--user`, `--mount`, `--storage`, `--path`, `--verbose`, `--progress`; refused while the server runs, like `mount rescan`) also reads every file of the chosen home, mount or storage, or only those under PATH, records its SHA-256 and lists files that no longer match it. Use `--verbose` to print each file path before reading it and `--progress` to show when each storage starts and the current file number at most once per second as files are opened. Both write to stdout and can be combined.

A local storage is refused when its folder is empty or has no `.ncc` folder while the database lists files or mirror copies on it, because that is what an unmounted disk looks like. The log names the folder. Mount the disk and the next request works, without a restart.

Each user home counts as a storage of its own. When an account is deleted, its home folder stays and **Admin → Pending tasks** lists it. There an administrator can permanently delete the folder with its trash and older versions. To look at the files or keep them, add the folder on the Mounts tab first: a folder that is in use elsewhere is never deleted, only the old records are. Mirror copies stay on their storage.

If you emptied or replaced the disk on purpose, or restored it without `.ncc`, create the file `.ncc/accept-empty` in that folder. The server must be able to write to `.ncc`. It deletes the file when it opens the storage. Files missing from the disk then leave the index, with their shares and versions, when their folder is listed. Open the folder or run `mount rescan` right away: if the server restarts first, a storage that is still empty is refused again.

## User pictures

On **Account** each user can upload a PNG, JPEG or GIF (up to 5 MB, cropped to a square) or turn on Gravatar, which is off by default. With Gravatar on, the server (never the browser or app) sends a SHA-256 hash of the user's email to gravatar.com; the hash can identify the email address. An uploaded picture wins. Pictures are shown to signed-in users only, in the web UI and in Nextcloud apps.

## Storage Lifecycle Management

SLM implementation status, phase checklists, operational limits and verification steps are in [`docs/STORAGE-LIFECYCLE.md`](docs/STORAGE-LIFECYCLE.md). The current implementation is on `devel/v1.0.0`; destructive retirement remains explicit and approval-bound.

## Database tests

`rtk go test -count=1 ./...` uses temporary SQLite databases and file roots. Set `NCCLONE_TEST_PG` to a disposable PostgreSQL DSN to run the shared database fixtures on PostgreSQL instead. Each fixture creates and removes its own schema; the database role needs permission to create schemas. Existing schemas and the checkout's `data/` are not used. CI runs the suite on Linux with PostgreSQL.

For live test traces, copy the `OTEL_*` settings from `start.ps1` into the test process without running that script (it starts the server). Use `OTEL_TRACES_SAMPLER=always_on` and `OTEL_SERVICE_NAME=ncclone-pg-tests`. Database test packages initialize and flush OTLP automatically, and exporter errors fail the run.

## Server logging

`server start` defaults to text on stderr at INFO. Set `logging.file.path` to append to a file too.
For file only, set `logging.console.enabled` to false. Restart to apply changes.

```yaml
logging:
  console: {enabled: true, format: text, level: info}
  file: {path: /var/log/ncclone/server.log, format: json, level: debug}
```

Each output accepts `text` (key=value) or `json` (one object per line). Omitted formats default to text.
Every line starts with its type, so `grep '^type=access'` or `jq 'select(.type=="access")'` finds one kind:

| Type | Lines |
| --- | --- |
| `app` | Start and stop, jobs, mirrors, cleanup and warnings |
| `access` | One line per web, WebDAV or API request, at INFO: address, user, method, path, status, bytes sent and duration |
| `error` | Everything at ERROR, including one line for each request that failed with a server error |
| `auth` | Sign-in, sign-out, wrong passwords, blocked attempts and refused public links, with the client address |

```text
type=access time=2026-12-23T21:10:04.120Z level=INFO req=7f3a91c2d4e5b607 ip=192.0.2.7 user=alice method=PUT path=/remote.php/dav/files/alice/a.txt status=201 bytes=0 dur=38ms
{"type":"access","time":"2026-12-23T21:10:04.120Z","level":"INFO","req":"7f3a91c2d4e5b607","ip":"192.0.2.7","user":"alice","method":"PUT","path":"/remote.php/dav/files/alice/a.txt","status":201,"bytes":0,"dur_ms":38}
```

`req` is the same on lines that belong to one request. `types: [app, error, auth]` keeps requests off an output; no `types` means all.
A client that signs in with each request, such as a sync client, has a user on its access lines and no `auth` line for success.
Access lines need level `info` or lower. Each level includes the levels above it in this table.

| Minimum level | Events |
| --- | --- |
| ERROR | Server startup or shutdown fails, recovery fails, a request or the HTTP server fails |
| WARN | A retry or fallback is needed, a sign-in fails, a replica is quarantined, cleanup fails |
| INFO | Requests, sign-ins, server starts or stops, a rescan finishes, a missing file is restored |
| DEBUG | Routine mirror jobs, replica reads, file changes and client cancellations. `debugf` is an alias for `debug`. |
| TRACE | Accepted for older configurations. It adds nothing to DEBUG now: requests are access lines. |

Use a private directory outside served storage. Create it first and make it writable by the server.
Relative paths use the process working directory. New files use mode 0600 on Unix. Existing permissions stay unchanged.
Logs include usernames, IPs, file names and errors. A name typed at sign-in is logged, even if it was a password typed in the wrong field.
Passwords, cookies, query strings and the tokens in public links and client sign-in links are not logged.
Sync clients cause many access lines. Limit access and arrange external rotation.
Restart after renaming a log file.

Invalid levels or formats, no enabled output, or failure to open the file stop startup with an error on stderr.
If a later write fails, the server reports the first failure on stderr and keeps trying the file.

## Monitoring (OpenTelemetry)

Off by default. Set the standard OTLP variables and restart to send traces and metrics to a collector, Grafana, Jaeger and so on:

```
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318   # OTLP over HTTP
OTEL_SERVICE_NAME=ncclone                           # optional, this is the default
```

Or set the same in the config file. Each key overrides its environment variable; keys you leave out keep using the environment:

```yaml
telemetry:
  endpoint: "http://localhost:4318"        # base URL; /v1/traces and /v1/metrics are appended
  traces_endpoint: ""                      # full URL, overrides endpoint for traces
  metrics_endpoint: ""                     # full URL, overrides endpoint for metrics
  service_name: "ncclone"
  resource_attributes: {deployment.environment: "test"}   # OTEL_RESOURCE_ATTRIBUTES
  headers: {}                              # OTEL_EXPORTER_OTLP_HEADERS; may hold tokens
  traces_sampler: "parentbased_always_on"  # always_on, always_off, traceidratio, parentbased_* variants
  traces_sampler_arg: 1.0                  # OTEL_TRACES_SAMPLER_ARG, 0 to 1, for the traceidratio samplers
slm:
  time_scale: 1                            # test only: 288 makes one policy day five minutes (env NCCLONE_SLM_TIME_SCALE)
  check_interval: 1h                       # how often the background mirror check runs
  parallel: 4                              # copies uploaded to object stores at once, 1 to 32
  recheck_after:                           # least time between two read-backs of one replica, per storage kind
    s3: 365d                               # left out: 365d
    local: 30d                             # left out: 24h
```

Credentials and paths stay environment-only: `NCCLONE_CONFIG`, `NCCLONE_ADMIN_USER`, `NCCLONE_ADMIN_PASSWORD`, `NCCLONE_PASSWORD`.

You get a span and the standard `http.server.*` metrics (duration, sizes) for every request, a `files.transfer` span for every copy or move (with file count and bytes), and a `ncclone.lock.wait` histogram showing how long requests wait for file locks. Requests that wait for a lock get a `vfs.lock.wait` span; uploads get `vfs.put.body` (or `dav.upload.chunk.body`) spans with the bytes read from the client. Span names hold the method and the kind of endpoint (`GET dav files`, `POST web jobs`), never file paths or user names.

SLM adds `ncclone.slm.jobs` with `action` (`copy` or `tier`) and `result` (`done` or `failed`) attributes, plus `ncclone.slm.bytes` with the action attribute. These attributes are bounded; paths, users, storage IDs and object keys are never metric labels. Alert when failed jobs stay nonzero for 15 minutes, when failures exceed 5 in 10 minutes, or when bytes increase without completed jobs for longer than your largest file needs. `ncclone.slm.bytes` counts bytes as they are sent, including those sent again after an error. Use `ncclone.slm.bytes` as the transfer-volume signal for provider cost budgets. OTLP export is the delivery path; alert routing and budget notifications belong in the collector or monitoring system.

### Continuous mirror policies

Enable `slm.worker: true`, choose one or more distinct SLM-only storages and approve a mirror preview. The worker is off by default; while it is off, Admin > Storage lifecycle shows a warning, and jobs only wait. A storage that holds mirror copies cannot be opened to users until you choose **Break and keep mirrored files**. Each destination has its own optional prefix. Approval covers future matching files for that revision. Running a mirror job copies the matching files once and then keeps mirroring new and changed files; its status says whether the initial copy is running or done. **Pause policy** suspends new copy claims of a mirror, and **Resume policy** continues with the waiting files and finds files that changed during the pause. Saving an edit requires another approval. An edited mirror keeps its old settings until a new job is run. The worker uploads up to `slm.parallel` copies (default 4) to object stores at once, and each upload holds one 16 MiB part in memory. Deletes, tier jobs and copies to local storages run one at a time. Migration 028 preserves existing approvals and maps each legacy mirror to one required destination with a minimum of one.

All destinations receive a copy of the same file version. Required copies run first, then secondary, then optional. Within each role, lower priority numbers run first. Reads and recovery prefer the configured order. A file meets the protection target when every required destination and at least the minimum number of distinct destinations hold verified copies of its current version. Optional copies count. The source and older versions do not count. Check physical independence yourself, since different mounts may share a disk or bucket.

A mirror copy is verified before it is recorded. An object store returns a checksum (the ETag) for each object, and ncclone compares it with the MD5 it computes from the source, so nothing is downloaded. When the checksum proves nothing, for example on a local storage or with KMS encryption, ncclone reads the copy back in full and compares its SHA-256. On such an encrypted bucket, the server-side copy to the final name is checked by size only. An object over 5 GiB is read back once after that copy. A matching checksum shows that the store received the right bytes. It does not prove that the stored bytes are still intact. The background check reads each copy back for that: by default every 24 hours on local storages and every 365 days on other storages. `slm.recheck_after` changes that, with one value for all storages (`recheck_after: 30d`) or one per storage kind (`local`, `s3`). A value is in whole days (`30d`), a duration such as `24h`, or `never`. In the per-kind form, a kind that is left out, and `0`, keep the default. `never` turns off only this full read-back: missing files and changed sizes are still noticed. Restoring a missing file always reads the copy in full and compares SHA-256.

Tier copies are always read back in full once, whatever the store's checksum says, because the original can be released afterwards. So are the copies that tier drains and source migrations make. The background check and `slm.recheck_after` cover tier copies too: by default a tier copy on S3 is read back once a year. A quarantined tier copy is read again after 24 hours at the latest, also with long times or `never`, because its file is unavailable until a read succeeds.

Adding a destination backfills matching files after approval. Reordering leaves verified copies in place. Removing a destination keeps its replicas until an administrator explicitly requests cleanup for the old storage and prefix. The worker checks up to 64 current replicas per minute for missing objects or size changes. Same-size corruption is detected during checksum verification.

With **Restore missing files from mirror** enabled, an approved policy checks for missing source files at worker startup and roughly every ten minutes. While recovery is pending, the web UI and WebDAV keep a missing file visible and readable if its parent folder remains and the current approved policy revision has a verified copy of that version. This also applies to a file deleted directly on disk while its folder remains: it is restored. Files deleted or renamed in ncclone are not restored, nor are files whose whole folder was deleted on disk and then noticed by ncclone; the copies of deleted files move to the mirror trash. If the newest replica is missing, corrupt or quarantined, recovery tries other copies of that version before older verified copies from that policy. The restored file may lack recent edits.

**Mirrors are eventually consistent.** A write succeeds once the main storage has the file; the copy follows in the background. Until the backlog is done, a mirror can miss new files, hold older versions, or still show a file under its old name or after it was deleted. With a large mirror, a rename or delete can wait up to about a minute before it is processed, and longer while a destination is offline. If the main storage is lost, changes that were not copied yet are lost with it. **Admin → Performance** shows how many copy jobs are waiting.

Approved continuous mirrors react to uploads, copies, moves and restores as soon as ncclone commits them. The worker checks for new local source roots every five seconds and groups filesystem events until a path stays quiet for 400 ms. Copy time depends on the worker backlog. The worker also scans filecache at startup and every minute in pages of 1,000 files. Refresh the folder or run a mount rescan for external bucket edits or local changes missed while watches were offline or overloaded. The optional destination prefix is relative to the storage root. Different prefixes can share one destination.

A mirror keeps the source folders and file names under `<destination prefix>/<mount name>/` (homes under `home/<user>/`, group folders under `groups/<name>/`), so files can be copied straight back. The full path on the storage is `<mount prefix>/<destination prefix>/<source name>/<path>`, where the source name is the mount name, `home/<user>` or `groups/<name>`. A file that already lies at that path with the same content is reused instead of copied again, and from then on belongs to the mirror like any copy. A different file there is kept in `.versions/`. When a file changes, the previous copy moves to `.versions/` with a number appended. Renaming or moving a file in ncclone renames its copy. Copies of deleted files move to `.trash/` and are removed after the job's "Keep deleted files" days (default 30; -1 removes them at once, 0 keeps them).

Overwrites and renames create new replicas. Deleting a source keeps its backups. Monitor retained bytes in Admin because older replicas remain until explicit cleanup. Tiering is experimental: an approved policy moves idle files through one to ten ordered storages, one level per idle period. **Pause policy** stops a tier policy at once: queued copies do not start, and a copy that is being uploaded is discarded when it ends. The file stays where it is, moved files stay readable, and **Resume policy** continues with files that are still idle. A job of a paused policy cannot be run. Reads reset the current level's idle clock. Drain a tier to an adjacent level before removing it. Whole-storage source migration moves source data to the first tier and keeps future writes on the same logical storage. Read [Tiering](docs/STORAGE-LIFECYCLE.md#tiering-experimental) before you use it. Retirement does nothing.

## SLM deferred scope

Phase 10 keeps these capabilities out of the default product. Future priority is: encryption and key management; immutability and recovery; credential separation and independent workers; then filesystem integration, audit retention and compression. Each needs a separate design, threat model, migration plan, cost estimate and approval. Operational job records remain required. Deduplication is out of scope. Current placement remains unencrypted and source retirement remains explicit and approval-bound.

## License

GNU AGPL-3.0, see `LICENSE`. If you run a modified version as a network service, you must offer its source to its users.
