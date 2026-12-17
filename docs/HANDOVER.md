# Handover — ncclone

Read this first. Then read `docs/DESIGN.md` (architecture) and `README.md` (how to run).
Last updated: 2026-12-16.

## Current state

- Scan index fix (migration 031): `slm_generations.source_path` is `COLLATE "C"` like `filecache.path`, and `slm_generations_source` is `(source_storage_id, source_path, id)`. On the VM a 1000-file scan page fell from 6-7 s to 10 ms and the auto-recover query from 29 s to 143 ms (measured with hand-made equivalents of the migration). Tests: `TestPostgresPathCollationsMatch`; SQLite 307, PostgreSQL 314 passed. The scan page still took about 1 s under load.
- Repo audit (2026-12-17) findings 1-4 fixed (PR into `devel/v1.0.0`; binary copied to the VM as `ncclone-vm/ncclone-vm.new`, not yet swapped in or restarted): (1) OCS share PUT requires `expireDate` and refuses `permissions`, `password`, `publicUpload` with 400; (2) `/zip` aborts the connection on a limit or copy error instead of closing a valid archive; (3) mirror fallback streams replicas larger than the 64 MiB read cache; (4) it serves only the saved version matching the indexed ETag (generations without an ETag: size and mtime). SQLite 310, PostgreSQL 317 passed. Not checked in a browser or with a real client.
- Review of PR #80 (2026-12-17): `/zip` no longer leaves out a file or folder it fails to stat, list or open; it aborts. Items the user may not see are still skipped. Added a test that refuses a saved version with another ETag (checked by removing the rule: the test fails). Tests: SQLite 310, PostgreSQL 317 passed. PR into `devel/v1.0.0`; binary copied to the VM as `ncclone-vm/ncclone-vm.new`, not yet swapped in or restarted. ETags stay random (not Nextcloud's metadata hash), decided by the owner. Open from that review: log a warning before the zip abort; large mirror replicas are read in full on every request.
- Audit backlog, open (from reading the code, not reproduced):
  - 5. `slm/jobs.go` `Claim` scans all pending jobs twice per job (23 ms + 21 ms at 62k pending on the VM). Run the obsolete-job update once per loop, then claim in batches or add an index matching the sort.
  - 6. `vfs.children` re-reads every child (`statWithRoots` to `Files.Get`): one query per file. Build nodes from the loaded entries.
  - 7. `files.Recover` returns at the first failed operation, blocking the rest. Collect errors and continue.
  - 8. Link password limit (`web/shares.go` `linkUnlock`): parallel requests all pass the count. Lock per link like `auth.attemptLock`.
  - 9. OCS `sharees` gives partial user matches with no rate limit; web search is exact-name, 30/min. Needs the owner's yes: the client stops suggesting names while typing.
  - 10. `EmptyTrash` stops at the first failing item and runs on the request context. Continue, report the count, use `context.WithoutCancel`.
  - 11. `files.Put` returns the `slm.mirror_storages` scheduling error after the file is stored. Log it and report success.
  - 12. SLM copy batch (64) can outlast the 10-minute lease, so the same worker claims a staged job again. Close the batch after about a minute.
  - 13. One `ncc_link` cookie for all links: unlocking a second link locks the first. Add the share id to the name.
  - 14. Thumbnail singleflight uses the first request's context; its cancel gives the others 404.
  - 15. Two INFO lines and one `source_path` query per SLM job. Log normal steps at debug.
- Review findings 1-6 fixed (2026-12-17, merged as PR #79 (`da81477`) and deployed to the VM): Purge ignores failed copy jobs and refuses while verified replicas remain; keep-files cancels queued copies and accepts only mirror policies; migration 032 stores `slm_plans.policy_json` and the Digest loads `GET /api/admin/slm/plans/{id}/policy` (runs created before have no snapshot and say so); dialog wording; the delete poller reloads when done unless a `details` section is open. Tests: `internal/slm/delete_findings_test.go`; SQLite 310, PostgreSQL 317 passed. Not checked in a browser.
- PR #78 (keep/purge, YAML telemetry, scan index) squash-merged into `devel/v1.0.0` as `7bf7004`; the VM runs that build.
- VM now runs on PostgreSQL 17 (2026-12-17 18:50). Container `ncc-pg` (`postgres:17-alpine`, `--restart unless-stopped`, volume `ncc-pg-data`, port 5432). `vboxuser` is in the `docker` group. DB password is in `/home/vboxuser/.ncc-pg-pass` (mode 600) and in the VM config only. Migration: `db migrate-sqlite` dry run, then commit; all tables verified; SQLite renamed to `ncclone.db.migrated-20261217-185039`. Old config kept as `browser-manual.yaml.sqlite-20261217`. Server listens on 18:50 with telemetry from YAML.
- VM deploy (2026-12-17 18:43): new binary from the working tree and `browser-manual.yaml` with `slm.time_scale: 288` and a `telemetry:` block (OTEL from YAML only, no env vars). Old files kept as `ncclone-vm.bak-20261217` and `browser-manual.yaml.bak-20261217`. Server listened at 18:43:47; retention prune already logged `database is locked`.
- VM PostgreSQL in Docker (resolved, see above; previously blocked). `vboxuser` cannot use `/var/run/docker.sock` (permission denied; not in the `docker` group, sudo not checked). At about 18:50 the VM stopped answering (`No route to host`, no ping, port 18080 closed). Needs the VM powered on, and docker group access or the sudo password for setup.

- OTEL route labels: `telemetry.WithRoute(mux)` (wraps the mux in `newServer`) adds `http.route` to every request's metrics: the mux pattern without method (for example `/admin/slm/policies/{id}`), or `unmatched`. Before, only DAV paths had a route, so admin pages had no series. Test: `TestWithRouteLabelsMatchedAndUnmatched`. Not deployed to the VM.
- Login throttle (checked 2026-12-17): counters live in the `kv` table (same SQLite DB). Per-user, per-IP and per-account keys block at 30, 300 and 300 failures and expire 15 min after the first failure in the window (fixed window, not sliding); a good login clears only the per-user key. No live throttle rows on the VM at the time. Not a deadlock by code reading: writes wait on `busy_timeout(10000)` with `_txlock=immediate`, so a long write holder shows as ~10 s waits (matches OTEL `begin_tx` p95 bucket 10 s). Open issues: `login throttle store err="context canceled"` drops a failure count when the client disconnects (throttle undercounts); a `database is locked` during the same window makes the login refuse with "unavailable" (fail closed), not "throttled".
- OTEL SQLite lock waits (job `ncclone`, last 6 h): `sql.conn.begin_tx` p95 10 s, `sql.tx.commit` p95 0.5 s, queries 0.07 s; PostgreSQL all ops ≤40 ms. The admin page is not labeled in OTEL, so its own latency is not measured yet (fixed by the route label above, once deployed).
- Config-file telemetry: `telemetry:` section (`endpoint`, `traces_endpoint`, `metrics_endpoint`, `service_name`, `resource_attributes`, `headers`, `traces_sampler`, `traces_sampler_arg`) overrides the matching `OTEL_*` env var; unset keys keep the env. `slm.time_scale` replaces `NCCLONE_SLM_TIME_SCALE` (env still works as fallback). Credentials and `NCCLONE_CONFIG` stay env-only. Tests: `internal/telemetry/options_test.go`, `internal/config/telemetry_config_test.go`. Not deployed; VM config not changed yet.
- Test counts (working tree, with config-file telemetry and time scale): SQLite 307 passed, PostgreSQL 313 passed (15 packages each); `go vet` and gofmt clean.
- Policy JSON: `GET /api/admin/slm/policies/{id}` returns one policy as JSON (disabled and deleted included, admin only, 404 if missing). The Policy jobs table's Digest opens it in a popup dialog, pretty-printed (`admin.js`, `#policy-json-dialog`); ctrl/shift/middle click or no JS opens the URL in a new tab, so two policies can be compared. Tests: `TestSLMAdminPolicyJSON`; web and slm SQLite pass (139). Not deployed; not checked in a browser.
- VM SQLite scan error (2026-12-17 15:47): the mirror scan logged `database is locked (SQLITE_BUSY)`. Cause not confirmed.
- VM 100k-file mirror run (2026-12-17): 100,000 random files under `home/claude/stress100k` (1,500 dirs, 400 shared file names), created with no policy; policy 1 (storage 8 → tier-a/b/c, min 2) and plan 1 approved. Plan approval returned HTTP 500 `context canceled` but committed. Copies stalled: 1 done in 60 s, 17,983 pending and still enqueuing, login throttle store logs `context canceled`. Corruption (10%) and deletion (3%) not run. Blocker: throughput; the 300k copies do not finish in test time on this build. Manifest `/home/vboxuser/stress100k.manifest`, fault script `/home/vboxuser/faults100k.py` (not run).
- Test-suite counts on `devel/v1.0.0` working tree: SQLite 299 passed, PostgreSQL 305 passed (`go vet` and `gofmt` clean).
- VM mirror test run (2026-12-17, build with sampler fix, 1 s tick). Passed: replica deleted (re-copied in ~3 s); same-size corruption quarantined by checksum and re-copied; `chmod 000` source failure retried and recovered after `chmod 755`; plain delete and break refused at min 2 with 3 destinations (409); delete with mirrors (`delete_mirrors=1`): 24 replica delete jobs done, 0 copies, 0 destinations, policy Deleted in the admin page, Purge removed the record, tier-a/b/c empty of replica files. Not run or not passed: break-and-keep on the VM (refused by the then-deployed build: "policy has previews", fixed locally, see next bullet, needs deploy); WebDAV read after source delete (policy source is storage 1 `home/admin`, not reachable as user `claude`; test source file `tier-test/file3.bin` was deleted and not restored, its content is gone from the replicas too); plain break (needs min 1 and one destination, not run). Break progress was not sampled during the delete (too fast on the VM); not checked in a browser during progress.
- Keep-files refused any policy with an approved plan ("policy has previews; remove them first"), which the UI cannot clear. `deletePolicyTx` now deletes the policy's plans in the keep branch, as the delete-with-mirrors path does. `TestBreakAndKeepDetachesMirrorAtAnyMinimum` now runs a mirror first and asserts plans and replica rows are 0. Not deployed.
- SLM copies batch fsync: the worker stages up to 64 copies with deferred fsync (`copyBatch`, `drain`/`fill`/`commitBatch` in `internal/slm/worker.go`), flushes once, then records each job verified and done. A job is never marked done before its batch flush; a crash before commit leaves it running for lease reclaim. The batch limit is `storage.BatchMax` (50 MiB, was 1 MiB `SmallFile`); file copies in `internal/files` use the same limit. Shortcut: a batch holds its jobs for the whole staging time, so long batches can outlive the 10 min lease (fencing still blocks stale commits); unmeasured on the VM.
- Replica checks (VM test findings): stat pass now 1000 replicas/min (`checkPageSize`), so a full pass over ~14k replicas takes about 15 min (was ~3.7 h). One replica per minute is read in full and sha256-checked (`sampleReplica`); mismatch or wrong size quarantines it. Mirror-served reads log `served from mirror replica` (info) and bad replicas log `mirror replica failed verification, quarantined` (warn). Not deployed; the VM still runs `cbb88e4`.
- Plan obsolescence: migration 030 adds `slm_plans.obsolete_at`. `CreatePlan` marks older plans of the policy obsolete and fails their pending copy jobs (`superseded by plan N`). `ApprovePlan` refuses obsolete plans. The admin page shows an `Obsolete` badge and hides `Run job`. Not deployed.
- Run job feedback: the button shows `Starting…` and disables on click; a refusal shows its reason in the row (`admin.js`, in-place fetch).
- Destination removal: removing a saved destination asks whether to keep or delete its retained copies. Delete posts `cleanup_storage_id`/`cleanup_prefix`; `slmPolicySaveAPI` refuses pairs still configured, then runs `CleanupDestination` after save. Min-copies validation stays server-side (`SavePolicy`), no front-end check. Not deployed.
- Policy edit forms post in place: a refused save keeps the fields and shows the reason inline; `beforeunload` warns while edits are unsaved. Not deployed.
- Policy page speed: migration 029 adds `slm_copies (generation_id, storage_id, object_key, state)` (both dialects). Retained-replica count uses a join over distinct policy jobs. On a copy of the VM DB, the health query went from 1.66 s to 14 ms and the count from 3.36 s to 8 ms. Deployed to VM 2026-12-17 (build 3dcef74 + uncommitted changes): server restarted with OTEL env, migration 029 index present in `ncclone.db`.
- Protected mirrors: `slm.requireUnprotected` still guards plain break (`BreakMirror`, needs minimum copies 1 and one destination). Delete with mirrors (`QueueMirrorDeletion`) and break-and-keep (`DeleteMirrorKeepFiles`) do not need that: they set minimum copies to 1 and remove the destinations (`detachMirror`). Delete then queues one delete job per replica; the policy stays listed as Deleted until Purge. keep leaves the bytes on disk and deletes the replica rows from `slm_copies` (so nothing in the DB points at them); the policy is Deleted until Purge. Keep refuses while copy jobs run. Plain delete refuses while destinations remain. Tests: `TestProtectedMirrorCannotBeBrokenOrDeleted`, `TestBreakAndKeepDetachesMirrorAtAnyMinimum`, `TestBreakAndKeepFilesLeavesReplicas` (bytes stay, rows gone). Not checked in a browser.
- Delete needs break first: `DeletePolicy` refuses a mirror policy that still has destinations (`break the mirror first`). `BreakMirror` removes the destination rows after queuing replica deletes, so a broken policy can be deleted. The UI delete prompt offers only "Break and delete mirrored files"; the keep option is gone. Tests updated: `TestProtectedMirrorCannotBeBrokenOrDeleted`, `TestDeleteMissingPolicyReportsNotFound`, `TestCleanupKeepsMirrorReplicasAfterPolicyDelete`. Not checked in a browser.
- Deleted policies are kept as records. Status shows Deleting while jobs run ("Deleting policy: N of M copies deleted" in the same cell), then Deleted. `PurgePolicy` (Purge button, confirm) removes the record and job history; refused while any job of the policy is not done. Delete sets `deleting` and `enabled=FALSE`; no migration. Tests: `TestDeleteWithMirrorsStaysListedUntilReplicasGone`, `TestProtectedMirrorCannotBeBrokenOrDeleted`, `TestBreakAndKeepDetachesMirrorAtAnyMinimum`. Not deployed; not checked in a browser.
- Break progress in the UI: `ListAllPolicies` fills `Policy.Breaking` from the break/delete jobs of a policy (`populateBreakProgress`): "Breaking mirror: N of M copies deleted · P pending · R running · F failed". The Status cell shows it and `admin.js` polls `/api/admin/slm/policies` every 5 s while any copy is pending or running (text only). Test: `TestBreakProgressShownForPolicy`. Not deployed; not checked in a browser.
- Min-copies spinner: the save form no longer sets a min/max range from destinations (min = max collapsed the arrows). Server validates. Not checked in a browser.
- Save and Run job used `form.action`, which the policy `<select name="action">` shadows. Now `form.getAttribute("action")`. Not checked in a browser.
- Mirror health: `next retry` shows `due now` for pending jobs that are overdue or have `next_run=0`, `none` with no pending jobs, and `running` while a job runs. It was `never` for pending jobs without a failure.

- Migration 028 adds ordered mirror destinations with independent prefixes, roles and retries. Existing mirrors keep approval and move to one required destination. File protection counts distinct verified targets for the current ETag. Priority edits and backfills reuse the generation. Removed copies stay until confirmed cleanup. A bounded metadata scan checks 64 replicas per minute. Firefox verified adding, ordering and saving two named targets.

- The SLM admin page reminds administrators to check storage failure domains manually. Both destination selectors reference the note.

- The SLM admin page shows the mount name and destination prefix in each policy. For multiple mount names the first alphabetically is shown. Unnamed targets fall back to the bucket or local root, then the storage ID. Policy status and auto-recovery appear together. Job counts sit alongside the run controls. Firefox verified a local mount with a prefix, the edit form, job preview and narrow layout.

- Browser uploads prompt once per batch on the first existing file. Skip existing checks remaining paths with HEAD and keeps conditional PUT protection. Overwrite replaces matching files across the batch. Cancel stops further uploads and keeps completed files. Firefox verified all three choices against a local server.

- Continuous mirrors now process committed file and subtree changes through the existing approved copy queue. Local sources use recursive fsnotify watches with a 400 ms debounce. Source selection refreshes every five seconds. Event processing leaves the periodic scan cursor alone.
- Continuous mirror checks passed on both databases, including restart scanning, the 1,000-row boundary, revision approval, prefix isolation and late copy deletion. Five focused race tests passed. Browser, live S3 and large-scale performance remain unchecked for this change.
- Release 0.0.12 published from squash commit 24ca966 (#16). Docker smoke test passed. Ansible pins ghcr.io/mbartsch/gofileserver:0.0.12. Deployment pending.
- Unreadable folders no longer fail a listing. `files.walk` skips a subfolder that cannot be listed (permission denied): it is cached empty and queued (`Service.skipped`). The janitor calls `RetrySkipped` every 15 minutes, which reconciles queued folders and drops them once readable. Only reconcile and first-Get walks skip; lifecycle verification still fails strictly (`walk` with nil `skipped`). Test `skip_test.go`.
- WebDAV accepts rclone byte ranges alongside numbered chunks. Finalization checks each inclusive range against the staged bytes from offset zero and rejects mixed formats.
- Dependabot alert #1 (GHSA-fpmh-frq8-7rj8) is addressed by upgrading the indirect dependency `github.com/klauspost/compress` from v1.19.2 to v1.20.2, which fixes a zstd decoder panic.
- Tracing for slow requests: `vfs.lock.wait` span (only when a request queues for path locks), `vfs.put.body` and `dav.upload.chunk.body` spans (bytes read from the client), and `http.request.depth` / `http.request.body.declared_size` attributes on every request span. Tempo data from the last 7 days showed PUT/MKCOL/PROPFIND tails (up to 48 s) outside the `dav files` handler; these spans show whether the time is lock wait or the client upload. Not yet checked against live traces.
- SQLite to PostgreSQL migration: `ncclone -config FILE db migrate-sqlite -from PATH [-dry-run]` (`cmd/ncclone/dbcmd.go`, `internal/db/migrate.go`). One PostgreSQL transaction: copy every table, then check row count and an order-independent content digest per table against the source. Commit only when all match; `-dry-run` rolls back. The SQLite file (and -wal/-shm) is renamed to `.migrated-<timestamp>` only after commit. Refuses a target that already has rows. Stop the server first. Tested on PostgreSQL with a real SQLite source (dry run, commit, re-run refused). Not yet run against the live server data.
- `activity: false` (top-level config, default true) stops recording Activity page events; existing rows stay. `vfs.Service.NoActivity` is set at startup.
- `fsync: false` (top-level config, default true) skips fsync of stored files: faster PUTs, but a file acknowledged before a crash can be lost. `storage.SetFsync` is set at startup. Batching PUT fsyncs was not done: each file needs its own fsync, and a shared batch does not shorten a single PUT. Uncommitted.
- First-start guard (`cmd/ncclone/startguard.go`): with `database.driver: postgres`, if `DataDir/ncclone.db` exists and PostgreSQL has no schema, startup and `user` commands refuse before writing anything. Uncommitted.
- Startup log (`listening`) carries `version` and `commit`. Docker and Release set them with `-X main.version` / `-X main.commit` build args; a plain `go build` falls back to the VCS revision (`cmd/ncclone/version.go`). Uncommitted.
- SLM phase 1 implementation: `files.Service.Open` is the common content-reader seam, and DAV, ZIP, shared-link downloads, thumbnails and version reads use it. Migration 011 adds generations, refs, copies and access buckets for SQLite and PostgreSQL. `slm.observe: true` records successful current-file reads; it moves no bytes. Managed placement and policy execution remain pending.
- SLM phase 2 implementation is merged on `devel/v1.0.0`: migrations 012–015 add durable jobs, source metadata, manifest events and multipart checkpoints. The opt-in worker verifies full destination size and SHA-256 read-back before publishing replicas. `ncclone slm manifest export` writes atomic checksummed snapshots; `ncclone slm recover` validates or restores SLM metadata into an empty SQLite database. Lease recovery, stale fencing and terminal multipart cleanup are tested. Reads still use the primary and source deletion remains disabled. Real S3-provider evidence is still pending.
- SLM phase 3 is merged on `devel/v1.0.0`: PRs #31, #32 and #34 enqueue configured mirrors, recover durable backlogs and fail over reads only to verified copies of the newest generation. A missing verified copy fails closed rather than serving stale data. Source deletion remains disabled.
- SLM phases 4 and 5 are complete on `devel/v1.0.0`: PRs #36, #40, #50, #52, #53 and #54 add persisted policy evaluation, nested selectors, CLI previews and approvals, durable pins, and minimum verified-copy constraints. PRs #37, #43, #51 and #55 add guarded tiering, transparent verified-replica reads, policy-selected tier jobs, approval-bound retirement, and a test proving physical cutover preserves file identity and reads through the replica. Automatic destructive retirement remains disabled; explicit approved retirement is required. Phase 6 reverse gates are complete in PRs #38, #41, #45, #46, #47 and #48, including guarded live S3 coverage when `NCCLONE_TEST_S3` is configured.
- SLM phase 8 is complete on `devel/v1.0.0`: PRs #57 and #58 add an administrator dashboard and guarded JSON API for policy save, preview and approval, reusing the persisted evaluator. CLI controls remain in PR #52. Dashboard and API require an administrator session; destructive actions remain approval-bound. Full verification: 236 SQLite tests and `go vet ./...`.
- SLM phase 7 is complete on `devel/v1.0.0`: PR #60 adds a bounded 64 MiB generation-scoped LRU for verified replica reads, seekable partial reads, and explicit cached-generation promotion back to the source path. Tests prove eviction and generation isolation. The cache is process-local and its limit is currently fixed.
- SLM phase 9 adds bounded `ncclone.slm.jobs` and `ncclone.slm.bytes` OpenTelemetry metrics. Alerting, provider budgets, and exhaustion notifications remain collector/monitoring responsibilities; no paths, users, storage IDs, or object keys become metric labels.
- SLM phase 10 documents deferred capabilities and prioritization. Encryption, key management, immutability, filesystem integration, independent workers, point-in-time recovery, credential separation, audit retention, compression, and deduplication remain outside the supported contract pending separate design and approval.
- Crash-recovery coverage reopens SQLite and PostgreSQL across claim, multipart checkpoint, lease reclaim, stale completion, and terminal completion transitions. `TestQueueStateSurvivesProcessRestart`, `TestManifestRestoreAfterOriginalPostgresDatabaseLoss`, and `TestMixedTierReverseCutoverDetachesOldSources` pass against PostgreSQL. `TestWorkerLiveS3AfterDatabaseRestart` closes and reopens the SQLite database before completing a live S3 copy; it passes in 0.75 s.
- Outage/corruption coverage now rejects a source SHA-256 mismatch without publishing a copy, preserves retryability, and succeeds after source repair. Replica reads quarantine corrupt verified bytes and fail over to a healthy replica. Credential denial, network interruption, and storage exhaustion are covered. Workers automatically enqueue a durable repair job for quarantined replicas.
- Live S3 outage coverage now tests invalid credentials and an unreachable endpoint; both preserve pending jobs and publish no copy. The current guarded live run passed against PostgreSQL: multipart upload (3.26 s), outage cases, and reverse materialization (1.22 s). Disk-exhaustion testing is VM-only: use an isolated disposable filesystem, never the shared host or workspace root.
- Added VM-gated `TestWorkerDiskExhaustionLeavesJobRetryable`; run with `NCCLONE_TEST_DISK_DIR=/mnt/ncclone-test go test -count=1 ./internal/slm -run TestWorkerDiskExhaustionLeavesJobRetryable` on a disposable small filesystem. It expects `ENOSPC`, pending job state, and no published copy.
- Disk exhaustion test passed in isolated Docker tmpfs (`--tmpfs /mnt/ncclone-test:rw,size=16m`, repository mounted read-only) and in disposable VM `192.168.98.163` using bubblewrap with a dedicated 16 MiB `/mnt` tmpfs and read-only test binary. Quarantine and automatic repair tests now pass.
- Concurrent/client gate evidence: the focused race suite passes 120 tests on SQLite and PostgreSQL across files, VFS, DAV and client command packages. The full SQLite and PostgreSQL suites pass 246 tests each. Built-in HTTP client flow passes. `NCCLONE_NEXTCLOUDCMD=nextcloudcmd go test -count=1 ./cmd/ncclone -run TestDesktopSync` passes with Nextcloud client 4.0.6 on VM `192.168.98.163`. Firefox WebDriver walkthrough passes login and authenticated administrator-page navigation.
- Policy/deletion gate implementation: configurable policy grace days now guard approved retirement. Recent access uses the configured 14-day grace; missing access history uses a conservative 31-day grace. Exact-boundary and integration tests pass on SQLite and PostgreSQL. CLI and administrator API accept `grace_days`. `TestTierSchedulerLiveS3` passes verified provider-backed tier scheduling. Firefox WebDriver reaches `/admin?tab=slm` and detects the policy form and grace-days control. Policy forms now redirect after save, require exactly one glob or path prefix, support inline edits, and allow removal of pending previews; approved previews remain protected.
- Database-loss/reversal gate: checksummed, idempotent and atomic manifest restore passes full SQLite and PostgreSQL suites. Disposable SQLite and PostgreSQL databases are removed and recreated before manifest restore. `TestExecuteReversePlanLiveS3` passes. Mixed-tier cutover now verifies two sources, target reads, and old-source detachment. Scale and detachment evidence is recorded; the 10 TB requirement was removed from Project 10 scope.
- Scale gate: added `BenchmarkCachedChildrenScale`, configurable with `NCCLONE_BENCH_FILES`, `NCCLONE_BENCH_PG`, `NCCLONE_BENCH_PARALLEL` and `NCCLONE_BENCH_ROOT`. A 1,000-file SQLite smoke run reports 2.80 ms/listing; PostgreSQL reports 5.01 ms/listing; parallel SQLite reports 2.93 ms/listing and parallel PostgreSQL 4.81 ms/listing. A 1,000,000-entry disposable-VM run reports 1.61 s/listing, 394 MiB allocations and 5,000,093 allocations. A repeat 1,000,000-entry run using `/run/media/vboxuser/Samples` reports 1.23 s/listing; its generated subdirectory was removed and the mount returned to 1.1 TB free. VM limits were 4 CPUs, 3.3 GiB RAM, no swap, and 25 GiB disk with 16 GiB free. Live S3 multipart coverage passes a 16 MiB object in 2.85 s; live S3 reverse materialization passes in 0.69 s. Queue restart, corrupt-source retry and quarantined-replica repair pass both databases. Project 10 no longer requires a 10 TB run.
- CI no longer builds or tests the Docker image (`docker` job removed from `ci.yml`, by request). `scripts/test-docker.sh` is still run by hand. Release builds the image without a test step, so run `scripts/test-docker.sh` before tagging.
- The web file browser uses filecache without reconciliation when a path lock is busy. External changes may appear on a later refresh. WebDAV still waits for the lock.
- WebDAV and file browser errors log at debug level when both the request and the operation report cancellation.
- App password revocation in Account and Admin and session sign-out in Account use quiet buttons so the red labels remain readable.
- Shares and Account use admin-style section tabs. Outgoing shares expand for link access and permission changes. The new share form opens for prefilled paths, errors and empty lists.
- Security audit run-1 (`/home/mbartsch/security-audit-skill/goFileServer/run-1/FINAL-REPORT.md`): all high, medium and low findings are fixed on branch `audit-run-1-fixes` (PR #3), not yet merged. Regression tests are in `audit_fixes_test.go` files (auth, users, vfs, storage, cmd/ncclone) and the existing web/dav tests were updated where behaviour changed.
- Migration `010_identity_admin_expiry` (both dialects) adds `identities.admin_until`.
- Cross-storage moves lock both storages in id order before the commit (`files/lifecycle.go` `commitTransfer`); this fixed a Postgres deadlock seen in CI.
- Verification at handover: `go test -count=1 ./...` passes 289 tests on SQLite and 295 on PostgreSQL; `go vet ./...` passes. Crash-recovery tests cover claim, multipart checkpoints, lease reclaim, stale fencing, terminal completion, idempotent manifest restore, atomic rollback of failed restore and replacement of orphaned destination bytes. Replica corruption is quarantined, healthy-replica fallback works, and workers automatically enqueue repair jobs. Live S3 tests `TestWorkerMultipartLive` and `TestExecuteReversePlanLiveS3` pass. CI passes `go test -race -count=1 ./...` on Linux for the merged Phase 7/8 PRs. Power-loss fault injection remains a release gate. One disposable PostgreSQL attempt hit container storage exhaustion; rerun against the existing PostgreSQL service passed.
- Review fixes applied (last review of the working tree): `CheckWritable` and writes skip the path lookup when no WebDAV lock exists (`LockTable.Empty`, `keyIfLocked`); `Delete` and `Move` return lookup errors instead of ignoring them; chunk staging totals are cached and walked at most once a second, PUTs add their own chunks (`stagedUsage`, `noteStaged`, test `staged_usage_test.go`); login attempt locks widened to 1024 buckets, with a shortcut note that bcrypt runs under the lock.
- Admin Storage Lifecycle UI polish: grouped policy creation, explicit approval/safety messaging, readable status badges, action hierarchy, and mobile-safe policy table scrolling. Browser visual verification remains pending.
- SLM policies now persist source scope (`any`, `home`, or `storage`) and one destination storage ID; previews filter `home` against user home storages and the Admin form displays both scopes. Approved plans use the persisted destination.
- SLM execution is now wired for approved mirror/tier previews: approval enqueues durable copy jobs using the policy destination, and the worker verifies them. Admin shows queued/running/done/failed counts and up to five job errors. Structured logs include job, source path, destination storage/object, action, state, attempt, and error.
- Mirror policy selectors: empty prefix and empty glob mean all files; prefix alone selects a subtree; glob alone selects filenames; both selectors are rejected. A mirror skips enqueueing when a verified destination copy, or a pending or running job of the same policy, already holds the same source path with the same size and mtime. A changed source gets a new replica; the old replica stays.
- Verification at handover: `go test -count=1 ./...` passes 246 tests on SQLite and PostgreSQL; `go vet ./...` passes. Crash-recovery tests cover claim, multipart checkpoints, lease reclaim, stale fencing, terminal completion, idempotent manifest restore, atomic rollback of failed restore and replacement of orphaned destination bytes. Replica corruption is quarantined, healthy-replica fallback works, and workers automatically enqueue repair jobs. Live S3 tests `TestWorkerMultipartLive` and `TestExecuteReversePlanLiveS3` pass. CI passes `go test -race -count=1 ./...` on Linux for the merged Phase 7/8 PRs. Power-loss fault injection remains a release gate. One disposable PostgreSQL attempt hit container storage exhaustion; rerun against the existing PostgreSQL service passed.
- Review fixes applied (last review of the working tree): `CheckWritable` and writes skip the path lookup when no WebDAV lock exists (`LockTable.Empty`, `keyIfLocked`); `Delete` and `Move` return lookup errors instead of ignoring them; chunk staging totals are cached and walked at most once a second, PUTs add their own chunks (`stagedUsage`, `noteStaged`, test `staged_usage_test.go`); login attempt locks widened to 1024 buckets, with a shortcut note that bcrypt runs under the lock.
- Admin Storage Lifecycle UI polish: grouped policy creation, explicit approval/safety messaging, readable status badges, action hierarchy, and mobile-safe policy table scrolling. Browser visual verification remains pending.
- SLM policies now persist source scope (`any`, `home`, or `storage`) and one destination storage ID; previews filter `home` against user home storages and the Admin form displays both scopes. Policy execution wiring still needs to consume the persisted destination.
- SLM execution is now wired for approved mirror/tier previews: approval enqueues durable copy jobs using the policy destination, and the worker verifies them. Admin shows queued/running/done/failed counts and up to five job errors. Structured logs include job, source path, destination storage/object, action, state, attempt, and error.
- Mirror policy selectors: empty prefix and empty glob mean all files; prefix alone selects a subtree; glob alone selects filenames; both selectors are rejected. A mirror skips enqueueing when a verified destination copy already exists for the same source path.
- Disposable VM `192.168.98.163` runs `/home/vboxuser/ncclone-vm/ncclone-vm` with `/home/vboxuser/browser-manual.yaml`, `slm.worker: true`, and `NCCLONE_SLM_TIME_SCALE=288` (one policy day equals five real minutes). Server log: `/tmp/ncclone-vm.log`.
- Explicit mirror-break cleanup is implemented at `POST /api/admin/slm/policies/{id}/break` with `confirm=break`. Policy deletion keeps mirror data by default; `delete_mirrors=1&confirm=delete_mirrors` opts into cleanup, refuses pending/running jobs, removes policy-owned replica bytes and metadata, preserves sources, and logs each deletion.
- Admin policy deletion now asks whether to break the mirror and, separately, whether to delete existing mirrored files. Declining the second prompt keeps replicas.
- Destructive mirror deletion now uses durable `slm_jobs` delete actions: one job per verified replica, retry on failure, source preservation, and policy removal after all delete jobs finish. The Admin request disables the policy and returns while the worker handles deletion. Per-policy delete counts and errors remain exposed through existing plan job fields.
- In this project, "deploy to VM" means build `./cmd/ncclone`, upload the binary to `vboxuser@192.168.98.163`, stop the old process, replace the binary, and restart `server start` with `/home/vboxuser/browser-manual.yaml`. Verify PID and listening log afterward.
- CLI SLM plan approval now enqueues approved mirror/tier jobs, matching the administrator API. Previously CLI approval could leave an approved plan with zero jobs.
- Policy deletion detaches durable job ownership before deleting the policy, so foreign keys no longer block safe deletion; mirrored bytes remain.
- Policy saves reject exact duplicate source scope, destination, prefix, glob, size, exclusions, selector, and action combinations.
- SLM admin labels: "Create job" saves a plan (was "Create preview"), "Simulate job" (`POST /api/admin/slm/policies/{id}/simulate`) shows the match count and bytes and saves nothing, "Run job" approves and queues (was "Approve"), "Remove job" removes a plan (was "Remove preview"). Hovering a policy row shows `Policy.Summary()`. API paths are unchanged.
- Mount edit form has an "SLM use only" checkbox. `vfs.UpdateMount` takes `slmOnly` and stores it on the storage row, including after a path change (which creates a new storage row). Test `TestUpdateMountSLMFlag`.
- One mirror owner per file and destination: a mirror preview or approval is refused when another mirror policy has a verified replica or a pending/running copy of the same source path at that destination (`mirrorOwner` in `internal/slm/mirror.go`, checked in `BuildPinnedPlan`). Overlapping selectors to the same destination are caught per file, not at save. `Evaluate` refuses two mirror policies with the same destination on one object. Tests: `internal/slm/mirror_policy_test.go`.
- SLM review fixes (branch `fix/slm-mirror-review`): `ncclone slm cleanup` (`slm.CleanupOrphans`) no longer deletes replica bytes; it prunes finished jobs with no policy and unreferenced generations, and it reports "pruned N finished orphan jobs". Kept mirror backups survive it. The worker drains ready jobs back to back (`drain`) instead of one job per second. Break is queued: `BreakMirror` disables the policy, refuses while copy jobs are pending or running, and queues one `break` job per verified replica; the worker removes the bytes and keeps the policy. Policy delete still uses `delete` jobs and removes the policy at the end. Approval refuses a disabled mirror policy. `EnqueueApprovedPlan` checks every decision before its first insert, so an owner conflict queues nothing. Migration 025 adds the index `slm_generations (source_storage_id, source_path)` on both dialects.
- Migration 026 enables continuous mirror scans after fresh approval. With slm.worker enabled, scans run at startup and every minute in 1,000-entry filecache pages. Saving a policy increments its revision and requires reapproval. Old replicas remain. External bucket edits and missed filesystem notifications still need a folder refresh or mount rescan. Tiering and retirement remain manual.
- Auto-recover (opt-in per mirror policy, `auto_recover`, migration 027): on the first and every tenth reconcile pass, a missing source file (`Stat` returns not-exist) is restored from its newest verified replica when the replica's size and SHA-256 match the generation. A missing or mismatched replica is quarantined. Recovery tries older verified generations from the same policy, source path, destination and prefix, newest first. Restored content may predate the last edit. Transient read errors defer recovery. WebDAV and browser listings keep an indexed file during local source loss if the approved, enabled auto-recovery revision has a verified replica matching its ETag and size. Reads can use another replica of the same version. Missing parent directories are outside this protection. Tests cover a source removed from the cached listing and fallback after corrupting the newer of two copies. The write goes through `files.Service.RestoreMissing`, which refuses an existing path and saves no version. Each restore inserts `slm_recovery_events` and logs `slm auto-recover restored missing file`. Restored mtime is the restore time, because generations keep no source mtime. An unavailable source storage stops the pass. Shortcut: the replica is read twice (verify, then write), and a path created between `Stat` and write is not covered by the vfs path lock. Tests: `internal/slm/recover_test.go`. Not checked in a browser; the admin checkbox is untested.
- Policy delete fix: deleting a policy that no longer exists returned the raw `sql: no rows in result set` inside "remove this policy's previews first". `slm.DeletePolicy` now returns `slm.ErrPolicyNotFound` (HTTP 404, "policy not found", also for a policy already being deleted); a policy with previews still returns 409 with "policy has previews; remove them first". Test: `internal/slm/policy_delete_test.go`.
- Migration 023 destination prefixes now participate in ownership, duplicate checks and object keys. Group membership no longer bypasses SLM-only visibility. Claims are atomic, stale mirror jobs are superseded, and deletion waits for active jobs. Admin displays scan status, job counts, error counts and retained bytes.

## How to verify
```
go build ./... && go vet ./... && go test -count=1 ./...
# PostgreSQL (disposable container, no host mounts):
docker run -d --rm --name ncc-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ncc -p 55432:5432 postgres:17-alpine
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 ./...
# Policy: set exactly one selector.
ncclone -config FILE slm policy save -action tier -glob '*.jpg'
ncclone -config FILE slm policy save -action tier -prefix photos/2026
ncclone -config FILE slm policy plan -policy ID
ncclone -config FILE slm policy approve -plan ID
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
- Secrets stored unencrypted: S3 keys in `storages.config`, OIDC client secrets in `oidc_providers`.
- **24. Counter outages.** Basic account-password login returns 503 when counter reads fail. Current-password checks, public-link throttling and login flow starts can still proceed without limits. Decide whether to block those paths during outages at the cost of availability.
- Behind a proxy with a plain `http://` base URL, `trusted_proxies` is still not enforced: every client shares the proxy's address for login and public-link throttling. Only an https base URL is refused at startup.
- Distributed password guessing is limited by an account-wide ceiling (300 failures per 15 min per username). That ceiling lets anyone lock a victim out for 15 min. Add 2FA or captcha to lift it.
- Audit residuals (fixed in code, but needing a decision or a live check): see "Audit run-1 residuals" below.

### Follow-up from the [archived audit](archive/pending-sec.md)

The 2026-12-13 code review identified two remaining maintenance items plus the counter outage decision above. Item 21 is resolved for configured proxies. `ClientIP` walks the forwarded chain from right to left. Item 20 is done: the remaining direct JSON responses in `internal/web/web.go` were the login-flow start and poll handlers, not the file listing, and both now reuse `writeJSON` (so both send `Cache-Control: no-store`).

- **8. Thumbnails.** Give shared builds a bounded context independent of the first request. If that caller disconnects, other callers waiting for the same thumbnail can receive a 404.
- **16. Large folders.** The browser renders one page, but `Browse` loads all children before `listing` filters, sorts and pages them. Preserve folder-wide filtering and sorting when limiting reads.

### Not verified
- `-race` not run for the audit batch.
- S3 verified once against iDrive e2 only (`TestS3Live`). Not against MinIO.
- OIDC not tested against a real IdP (Authentik). No RP-initiated logout.
- Redis: TLS and cluster untested.
- Desktop client not tested with: large files and chunked upload, versions and trash restore, shares, S3/mount folders, rename/move storms.
- Browser not checked: paged folder listing (page navigation, `sessionStorage` selection, select-all, delete-all dialog); light theme on admin SSO tab; keyboard walkthrough of admin; narrow screens for some pages. Account page redesign not viewed in a browser (checked by tests and template reading only).
- Telemetry tested with unit tests only, not a live collector.
- Audit batch in the browser: grant page layout, the "Link created" message on the shares page, and the account page after a password change.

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

### Audit run-1 residuals
- **Startup refusal:** https `base_url` with empty `trusted_proxies` fails `newServer`. Existing https deployments must add their proxy address before upgrading.
- **Account-wide ceiling:** `maxFailuresPerAccount` (300 per 15 min) reverses the old "no account-wide lock on purpose" decision. It is a trade-off, so review the number.
- **Attempt lock:** `attemptLocks` (striped by client address) serialise password checks within one process. Multi-node deployments still race.
- **Admin from IdP:** an OIDC admin grant lasts 24 h after the identity's last OIDC login (`oidcAdminTTL`). Existing OIDC admins lose admin at the upgrade until they log in with OIDC again. Local admins are not affected.
- **Share links:** tokens are stored as SHA-256 hashes. The URL is shown once, in the reply to create. The share list and OCS list show no URL for links. Clear-token rows from before the change are hashed at startup (`HashLegacyLinkTokens`), so their URLs still work but the owner cannot list them again.
- **Link owner check:** `LinkPublic` now checks the owner can still reach the item (`ownerReaches`). Before this, the parent-share chain (`validSharesCTE`) covered most cases. The check is defense in depth, and its unit test covers the function only, not a full link lifecycle.
- **Login grant page:** shows the client name (marked unverified) and the address that started the flow. It has no extra confirmation step.
- **PROPFIND:** the multistatus streams in 64 KiB chunks. `files.Children` still loads every entry of the folder into memory.
- **Thumbnails:** source reads are capped by 4 read slots (`readSlots`), separate from the 2 decode slots.
- **Chunked upload:** staged bytes are reserved per PUT before the body is read (`reserveStaged`), and in-flight reservations count toward the cap. The disk snapshot may double-count a partial chunk, so the cap is slightly conservative.
- **Password change:** `ChangePassword` deletes all app passwords in one transaction. The current browser session stays signed in, and other sessions are revoked.
- **S3:** `Remove("")` and `Rename` onto itself or into its own subtree return `fs.ErrInvalid`.
- **Reserved name:** `.ncc` matches case-insensitively, ignoring trailing dots and spaces (`reserved` in `vfs/vfs.go`).

### Audit run-1 low findings (18–37)
- **WebDAV locks moved to `vfs`** (`vfs/davlocks.go`, `Service.DAVLocks`). Keys are `<storage id>:<physical path>`, so a lock holds through every view of the file. Every vfs write (Put, Mkdir, Delete, Move, Copy) checks them; web-UI writes hold no lock tokens, so they are refused while a lock is held. Delete and Move drop or re-key locks. MKCOL checks locks too.
- **Lock cap:** 100 active locks per user (`MaxLocksPerUser`). LOCK on a missing name still creates an empty file, which stays after the lock expires.
- **Staging caps:** 1000 upload folders and 10000 staged files per user (`maxUploadDirs`, `maxStagedFiles`). A PUT still walks the staging tree, but the walk is bounded.
- **Rollback:** a transfer that fails before the commit rename no longer removes its destination (`rollbackOp(ctx, o, false)`). Only the commit-error path and crash recovery remove it.
- **Login Flow v2:** the poll result keeps the flow's original expiry. A grant after the browser's session was revoked deletes its app password.
- **Admin reset:** `users.ResetPassword` sets the password and signs the account out in one transaction.
- **Session races:** `StartSession` re-reads the account after its row is written and drops the session if the password or disabled state changed (`CredentialsEqual`).
- **Recipient search:** exact username only, 30 searches per user per minute (`allowRecipientSearch`).
- **Link passwords:** a link is refused after 30 wrong passwords in 15 min, from any address (`linkPasswordBlocked`). A link can be locked out for 15 min by guessing.
- **Zip:** 10000 entries and 8 GiB per request. The walk stops on a write error or a cap, so the download is cut short.
- **OIDC claims:** control characters stripped; display name capped at 100 and email at 254 runes (`claimText`). An email without `@` is dropped.
- **Shares:** incoming list uses the same validity test as access. Re-shares re-read the parent's permissions under the lock. Reserve needs Create on the destination.
- **Quota:** an over-quota remaining value clamps to 0, never -1 (which means unlimited).
- **Residuals:** plain `http://` behind a proxy still shares one throttle address (see above). LOCK files persist after expiry. Lock state is in memory and single-node.

### Decisions made
- Audit run-1 fixes (above) were made in one batch. Two of them reverse earlier choices: the account-wide ceiling and the link URL in the share list.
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

### R2. [Storage Lifecycle Management](STORAGE-LIFECYCLE.md)

SLM phases 1–8 are implemented on `devel/v1.0.0`. Policy previews and approvals, guarded tiering, reverse migration, administrator controls, and a bounded generation-scoped read cache are merged. Automatic destructive retirement remains disabled; release gates and PostgreSQL/provider verification remain before production rollout.

## Next steps
1. Decide on the security review scope and run it before exposing the server.
2. Verify S3 against MinIO and OIDC against Authentik.
3. Full SQLite and PostgreSQL matrices pass 289 tests on SQLite and 295 on PostgreSQL (rerun on `devel/v1.0.0` at 3dcef74; `go vet` and `gofmt` clean). Rerun before release sign-off.
3. Full SQLite and PostgreSQL matrices currently pass 246 tests each; rerun them before release sign-off.
4. R1 migration from a remote server, then R2 Storage Lifecycle Management.
5. Later: persist jobs, parallel S3 copies, worker and fsync settings, job metrics, Prometheus endpoint.

## Retrospective — Project 10

- Keep disposable VM data on the mountpoint itself. Sparse image files add no useful provider or namespace evidence.
- Copy only source and test files to a VM. A recursive checkout copy also copies `.codex` state and creates noisy, failure-prone transfers.
- For browser WebDriver, delete every session in `finally`. A leaked Firefox session caused misleading geckodriver 400/500 responses.
- Treat policy save, preview, approval and execution as separate states. Preview evaluates matches and changes no data; approval authorizes a plan.
- Form POST handlers must redirect back to their page. JSON remains for API requests.

## Conventions
- Mounts may be marked SLM-only. Non-admin VFS views hide them; SLM policies can target only marked storages, while admins retain debug access.
- Paths are slash-separated and relative, `""` is root. `.ncc/` is reserved per storage for tmp, versions and trash.
- Every write gives the item and all ancestors new ETags. `files.bump` does this.
- Known limits are marked `// shortcut: <limit>, <when to upgrade>`.
- Download paths use `dav.SafeDownload` (`nosniff`, `CSP: sandbox`, attachment disposition). Do not bypass for new download paths.
- Use one shared `vfs.Service` (per-file path locks in `vfs/locks.go` only work as a singleton).
- Write files with LF line endings.
- Update this file after every finished item, decision and discovered gap.
