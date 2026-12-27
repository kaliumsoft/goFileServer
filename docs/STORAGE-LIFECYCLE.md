# Storage Lifecycle Management

Current branch: `devel/v1.1.0` (experimental tiering; mirrors are the same as on `devel/v1.0.0`)<br>
Current status: SLM implementation and documented Project 10 release gates are complete. Crash power-loss injection and broader provider evidence remain limitations. See [HANDOVER.md](HANDOVER.md) for current repository and release status.

## Product contract

SLM moves file bytes between local and S3-compatible storage without changing the user-visible namespace. File IDs, paths, metadata, versions, shares and permissions remain DB-owned. Reads use `files.Service.Open`. An approved tier policy deletes source files automatically, see below. Nothing else does.

## Implemented capabilities

| Phase | Result | Merged PRs |
|---|---|---|
| 1 | Common content reader, generations, refs, copies and observation | #17, #19 |
| 2 | Durable jobs, verified copies, manifests, multipart checkpoints and recovery | #20–#30 |
| 3 | Asynchronous mirrors, backlog recovery and verified-replica failover | #31, #32, #34 |
| 4 | Persisted policy evaluation, selectors, CLI previews, pins and minimum copies | #36, #40, #50, #52, #53, #54 |
| 5 | Guarded tiering, transparent reads and identity-preserving retirement | #37, #43, #51, #55 |
| 6 | Reverse plans, materialization, cutover, reconciliation and guarded live S3 tests | #38, #41, #45–#48 |
| 7 | Bounded generation-scoped read cache, seekable partial reads and explicit promotion | #60 |
| 8 | Administrator dashboard, guarded JSON API and CLI policy controls | #52, #57, #58 |

Phases 9 and 10 describe observability and deferred capability priorities below; they are not implementation milestones in this table.

## Safety rules

- Destructive actions require a persisted policy plan and explicit approval.
- Mirrors are eventually consistent: a write does not wait for its mirror copies, so a mirror can be behind the main storage. See [Continuous mirror policies](../README.md#continuous-mirror-policies).
- Pinned paths are excluded from tier and retirement plans, and never move while pinned.
- Minimum verified-copy constraints block unsafe tier and retirement decisions.
- Reads fail closed when no primary or verified newest-generation replica exists.
- Source files are deleted only by an approved tier policy, after the copy was read back in full and checked (a matching ETag is not enough), and only if the file has not been read, changed or renamed since.
- Cache promotion is explicit. Cache entries are keyed by generation and path.

## Tiering (experimental)

A tier policy has one to ten ordered destinations. Each destination sets the idle days required on the preceding level. The worker advances one level at a time, verifies size and SHA-256, then releases the prior copy. Arrival starts a fresh idle clock. A user read resets that clock and leaves the file in place. Existing single-destination policies use `grace_days` (default 14). The file keeps its path, ID, ETag, size and time in ncclone, and reads stream from its active tier. Overwriting it writes to the source again.

Tier and mirror copies use the same relative tree: `<destination prefix>/<source label>/<source path>`. Older tier copies used flat `slm-tier-<generation>-<filename>` keys. Stop the server before applying this migration. The command defaults to a dry run and verifies the stored hash before changing each key:

```text
ncclone -config FILE slm migrate-tier-layout
ncclone -config FILE slm migrate-tier-layout -apply
```

The apply pass is safe to rerun after interruption. It updates copy and job keys with each successful object move. Older versions move under `.versions` while the newest generation keeps the source path.

- **The tier object can be the only copy.** With 1 minimum verified copy, a backup of the source disk no longer contains the file. Set the minimum to 2 or more, and mirror the same files to another storage, to require a second copy first.
- The source path is empty on disk after the move. Tools that read the disk directly do not see the file.
- The idle time starts when the worker first sees the approval, because earlier reads may not have been recorded. Copies and files added on disk start when they are first seen.
- Editing a policy stops new moves until a job of the new revision is run. Pausing or deleting it stops them too. A pause also stops tier copies that are already queued, and a copy that is being uploaded is discarded when it ends; the file stays where it is. The next tier pass ends the queued jobs, which are not counted as failures on the Performance tab. After a resume, files that are still idle are queued again. A job cannot be run while its policy is paused. Moved files stay readable. Before removing a destination with tier data, preview and drain it to an adjacent tier or, for the first destination, back to source. A whole-storage tier policy can migrate its source into the first tier while preserving the logical storage ID and future writes. Filtered source policies cannot migrate.
- Files stay usable during a drain or a source migration, and changes that users make meanwhile are kept. A drain to the source holds the storage lock while it puts one file in place. A source migration copies, then verifies everything again without the lock. Its last pass holds the lock, lists the storage and copies only what changed, so writes to that storage wait until it ends.
- A drain or migration that fails is blocked and shows the reason in Admin. Retry continues where it stopped, also after an edit of the policy that keeps the route. After an edit of the route, start a new one. A new source migration copies everything again, and what the earlier one copied stays on its target under `.ncc/source-migrations/` until you delete it.
- A quarantined tier object blocks the drain once everything else is moved. Repair the object and wait for the next check (within 24 hours by default), or delete its file for good and wait for the keep days, then retry.
- Table `slm_tiered` lists the moved files. `files.tiered` wraps every storage backend and shows them as if they were in place. A file on disk at the same path wins.
- Copies in the same storage, versions and trash items share one tier object. The worker deletes it when nothing uses it and "Keep deleted files" days have passed.
- Reads check the object's size, not its hash. The replica check reads each tier copy back once per `slm.recheck_after`: by default every 24 hours on a local storage and every 365 days elsewhere. A quarantined copy is read again after 24 hours at the latest, also with long times or `never`. A damaged one is quarantined and no longer served; after its object is repaired by hand, a later check puts it back in use.
- A downgrade to a version without `slm_tiered` treats moved files as deleted. Do not run an older binary on a database that has moved files.

## Retire (not available)

Retire is not implemented and cannot be chosen; existing policies with this action do nothing and can be deleted.

If it is built, it moves files of the main storages to the user's trash once they are older than X days, counted from the later of last modification and upload. It has no destination and never selects files on mirror or tier storages. Files whose bytes were tiered away count as files of the main storage. Mirror and tier copies follow their normal deletion rules, so the mirror's keep days run at the same time as the trash days. A due retire goes before tiering, and pinned paths are never retired.

Before it is built: sync clients also delete their local copy, a restored file must not be retired again at once, and age and pins must be checked again right before each deletion.

## Administration

CLI policy controls:

```text
ncclone -config FILE slm policy save -action ACTION [-glob GLOB] [-size-gte BYTES] [-priority N] [-grace-days N]
ncclone -config FILE slm policy plan -policy ID
ncclone -config FILE slm policy approve -plan ID
ncclone -config FILE slm migrate-tier-layout [-apply]
```

Administrator browser controls are under `Admin → Storage lifecycle`. The JSON API is:

```text
GET  /api/admin/slm/policies
POST /api/admin/slm/policies
POST /api/admin/slm/plans
POST /api/admin/slm/plans/{id}/approve
```

The dashboard and API require an administrator session. Mutating browser/API requests require same-origin checks.

## Cache limits

Verified replica reads use a process-local 64 MiB LRU cache. Entries larger than the limit are not cached. Such a copy is checked in full on every request from a local disk at normal speed. On other storage, or a local disk that read slower than 50 MB/s, a passed check is trusted for 10 minutes while size and date stay; damage in that time that leaves both unchanged is served. Eviction is size-bounded. Generation IDs prevent a newer file from reusing older cached bytes. Promotion writes a cached generation back to its source path only when explicitly requested by code.

## Verification

Latest merged-branch verification:

```text
go test -count=1 ./...    # 238 SQLite tests
go vet ./...
```

CI also passed `go test -race -count=1 ./...` for PRs #57–#61. PostgreSQL full-suite and live provider evidence are recorded below; client compatibility remains incomplete:

```text
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 ./...
NCCLONE_TEST_S3="..." go test -count=1 ./internal/slm -run 'Live'
```

### Crash-recovery verification

Run the deterministic restart coverage with:

```sh
go test -count=1 ./internal/slm -run 'TestQueue(StateSurvivesProcessRestart|DeduplicatesClaimsAndRejectsStaleCompletion)|TestCleanupAbandonedSkipsActiveJobs'
```

This closes and reopens SQLite across claim, upload and part checkpoints, lease expiry, fencing, stale completion and terminal completion. Recovery tests also prove repeated manifest restore is idempotent, failed restore rolls back all metadata, and an orphaned destination object is safely replaced before metadata publication. It does not simulate a power loss during an actual process kill.

The outage/corruption case `TestWorkerRefusesCorruptSourceAndRetriesAfterRepair` proves a SHA-256 mismatch is not published, the job remains retryable, and repaired source bytes can complete later. Replica reads quarantine corrupt verified bytes and continue to a healthy replica; coverage is in `TestOpenFallsBackToNewestVerifiedReplicaWithoutStaleReads`. `TestWorkerLiveS3OutagesRemainRetryable` covers invalid credentials and an unreachable endpoint; both leave the job pending with no published copy. `TestWorkerRepairsQuarantinedReplica` proves the worker automatically enqueues and completes a durable repair job.

Disk exhaustion is not simulated on the shared host. It can affect Docker, PostgreSQL, temporary test roots and unrelated processes. The isolated Docker tmpfs run passed; keep using a disposable VM or isolated runner with a dedicated small filesystem, and record the exact mount, quota, cleanup and restoration procedure. Do not use the workspace root or a shared Docker volume.

VM evidence: on `192.168.98.163`, the compiled SLM test binary ran inside bubblewrap with a read-only binary and a dedicated 16 MiB `/mnt` tmpfs. `TestWorkerDiskExhaustionLeavesJobRetryable` passed. The VM's user-local Go toolchain and test binary are disposable; no system packages or mounts were changed.

Repeat the VM run after copying the compiled test binary to `/home/vboxuser/ncclone-slm.test`:

```sh
bwrap --ro-bind /home/vboxuser/ncclone-slm.test /test \
  --ro-bind /usr /usr --ro-bind /lib /lib --ro-bind /lib64 /lib64 --ro-bind /etc /etc \
  --proc /proc --dev /dev --size 16777216 --tmpfs /mnt \
  --size 268435456 --tmpfs /tmp \
  --setenv NCCLONE_TEST_DISK_DIR /mnt /test \
  -test.run TestWorkerDiskExhaustionLeavesJobRetryable -test.v
```

The VM-gated test is `TestWorkerDiskExhaustionLeavesJobRetryable`:

```sh
NCCLONE_TEST_DISK_DIR=/mnt/ncclone-test go test -count=1 ./internal/slm -run 'TestWorkerDiskExhaustion|TestTierMovesSurviveFaults/.*/target_full'
```

Prepare `/mnt/ncclone-test` as a disposable filesystem with a small quota. The test fills only a temporary child directory, expects `ENOSPC`, then verifies the SLM job remains pending and no copy is published. The equivalent safe container run uses `--tmpfs /mnt/ncclone-test:rw,size=16m` and a read-only repository mount. Remove the VM or reset the filesystem after the run.

Run the full SQLite matrix:

```sh
go test -count=1 ./...
```

Run PostgreSQL in a disposable local container:

```sh
docker run -d --rm --name ncc-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ncc -p 55432:5432 postgres:17-alpine
NCCLONE_TEST_PG='postgres://postgres:test@localhost:55432/ncc?sslmode=disable' go test -count=1 ./...
docker stop ncc-pg
```

Run guarded live S3 coverage with the JSON provider configuration stored outside the repository:

```sh
NCCLONE_TEST_S3="$(sed -n '1,200p' /home/mbartsch/.config/ncclone/slm-test-s3.json)" go test -count=1 ./internal/slm -run 'Live'
```

The live command covers multipart transfer and reverse migration. Never commit or print the provider JSON.

## Concurrent operations and client compatibility

The focused race suite covers files, VFS, DAV and the client command package:

```sh
go test -race -count=1 ./internal/files ./internal/vfs ./internal/dav ./cmd/ncclone
NCCLONE_TEST_PG='postgres://postgres:test@localhost:55436/ncc?sslmode=disable' go test -race -count=1 ./internal/files ./internal/vfs ./internal/dav ./cmd/ncclone
```

Both focused runs pass 120 tests. The full SQLite race suite also passes 240 tests. Coverage includes opposing cross-storage moves, parallel copies, path locks, ranges, ETags, permissions, links, versions, trash and the HTTP client flow. The installed Nextcloud desktop-client test is opt-in:

```sh
NCCLONE_NEXTCLOUDCMD=/path/to/nextcloudcmd go test -count=1 ./cmd/ncclone -run TestDesktopSync
```

It was not run here because `NCCLONE_NEXTCLOUDCMD` is unset. Browser-level compatibility remains outside this gate.

Do not commit S3 credentials. The disposable test credential file used in this session is outside the repository at `/home/mbartsch/.config/ncclone/slm-test-s3.json` with restrictive permissions.

## Next work

Project 10 release gates are complete: crash recovery, outages/corruption, concurrent/client compatibility, policy/deletion safety, database loss/reversal, and scale. This does not mean all production evidence is complete; power-loss injection and broader provider checks remain open. Review whether the fixed 64 MiB cache limit should become configuration before production rollout.

### VM mirror stress run with 100,000 existing files

Purpose: measure plan creation, approval/enqueue, mirror throughput, and normal file-service responsiveness against the existing VM dataset. This run supplements the indexed-listing benchmark below; it does not replace it.

Use the test VM `192.168.98.163` and the existing 100,000-file source under `home/claude/stress100k`. Keep that source unchanged during the baseline mirror run. Use fresh, dedicated destination prefixes for every run. Do not point a destination at the source or reuse a prefix with unrelated data.

1. Confirm the VM is available, the running build and commit are recorded, and no matching mirror policy or active jobs exist. Record source file count and total bytes, free disk, CPU and memory, PostgreSQL connection count, and five minutes of idle request and database latency.
2. Create a preview scoped to exactly the 100,000 files. Check its count and bytes before approval. Use one destination first. Record preview time, approval response, time until all jobs are enqueued, and completed copies and bytes per minute until the queue drains.
3. Keep the service under a small read/list workload during copying. Record request latency, HTTP errors, database errors, worker backlog, CPU, memory, and disk once per minute. Do not run broad rescan or unrelated bulk jobs concurrently.
4. After the first destination verifies, add a second destination with its own prefix and measure its backfill. Add a third only if the first two finish cleanly and VM resources remain healthy. This avoids starting with 300,000 copy jobs at once.
5. In a separate disposable subtree, run a bounded concurrent workload of listings, downloads, uploads, overwrites, renames, and deletes. Keep these changes out of the original 100,000 files. Confirm the mirror settles to the final source state and versions/deleted copies follow policy.
6. Inject one controlled failure by deleting or corrupting a destination copy in that disposable subtree. Confirm detection, retry, and verified repair. Never alter source bytes for fault injection.
7. Stop if requests return unexpected 5xx errors, database errors persist, free disk or memory approaches the VM limit, or the queue stops progressing. Save logs, metrics, and job counts before removing the test policy and destination data.

Pass criteria: preview count and bytes match the source; approval succeeds without an error response; queue progresses until drained; final replicas verify; ordinary reads and writes succeed during the run; the controlled destination fault is repaired. Record elapsed time and peak resource use. This is a repeatable workload check, not a production latency SLO.

Prior VM evidence: a 2026-12-17 run against this dataset stalled during a three-destination backfill and approval returned HTTP 500 despite committing. Later code batched inserts and improved job ordering, but this exact 100,000-file VM workload has not been rerun. Treat the old result as historical, not current performance evidence.

Scale benchmark command:

```sh
NCCLONE_BENCH_FILES=1000000 go test -run '^$' -bench BenchmarkCachedChildrenScale -benchtime=1x -benchmem ./internal/files
NCCLONE_BENCH_FILES=1000 NCCLONE_BENCH_PG='postgres://...' go test -run '^$' -bench BenchmarkCachedChildrenScale -benchtime=1x -benchmem ./internal/files
NCCLONE_BENCH_FILES=1000 NCCLONE_BENCH_PARALLEL=1 go test -run '^$' -bench BenchmarkCachedChildrenScale -benchtime=1x -benchmem ./internal/files
# Disposable VM: place benchmark database and data directly on the mounted filesystem.
NCCLONE_BENCH_FILES=1000000 NCCLONE_BENCH_ROOT=/run/media/vboxuser/Samples go test -run '^$' -bench '^BenchmarkCachedChildrenScale$' -benchtime=1x ./internal/files
```

Run million-entry measurements on a disposable VM. Recorded VM limits: 4 CPUs, 3.3 GiB RAM, no swap, and 25 GiB disk. This benchmark measures indexed folder listing only.

The 10 TB requirement was removed from Project 10 scope. VM `192.168.98.163` exposes `/run/media/vboxuser/Samples` as a 1.1 TB ext4 filesystem with 1.1 TB free. Use that mountpoint directly for any retained scale run; no image file is required or claimed.

## Phase 9: observability, alerts and cost controls

The worker exports bounded OpenTelemetry metrics:

- `ncclone.slm.jobs`, labeled only by `action` and `result`.
- `ncclone.slm.bytes`, labeled only by `action`. It counts bytes as they are sent, including those sent again after an error.

Configure alerts outside ncclone. Alert on failed jobs for 15 minutes, five or more failures in 10 minutes, and transfer volume without completed jobs for longer than your largest file needs. Use `ncclone.slm.bytes` for S3 request and egress budget tracking. Export failure, alert delivery, budget, and quota-exhaustion notifications through the configured collector and monitoring system; ncclone does not send provider-specific notifications.

## Phase 10: deferred capabilities and prioritization

No deferred capability is enabled by this phase. Priority order for future design is: (1) encryption and key management, (2) immutability and recovery, (3) credential separation and independent workers, and (4) filesystem integration, audit retention and compression. Each item requires a separate threat model, migration plan, operational cost estimate and approval. Deduplication remains out of scope. Durable job records, verification, approval-bound retirement and unencrypted placement remain the supported contract.
