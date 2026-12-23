# Tier storage: plan

## Design

- **Overlay backend** (new `internal/files/tier.go`). `files.Service.Backend` wraps every storage that is not SLM-only. The wrapper consults a new table when the disk has no file. Because `Stat`, `List`, `Open`, `Write`, `Rename`, `Copy` and `Remove` all pass through it, the listing, transfer, version, trash and scan code keeps working without per-feature edits.
- **Table `slm_tiered`** (migration 040, both dialects): `storage_id`, `path`, `dir`, `copy_id`, `size`, `mtime`, `released`, primary key `(storage_id, path)`, index `(storage_id, dir)`. PostgreSQL paths use the same collation as `filecache.path`. The migration also adds `slm_access_buckets.last_at` and `slm_policies.tier_since`.
- **Overlay rules.** A file on disk wins over a row. `Copy` of a moved file adds a row that points at the same object, so versions and copies cost no transfer. `Rename` moves the rows under the path. `Write` writes to disk, then drops the row. `List` and `Stat` also derive folders that exist only through rows, and `Write` or `Rename` into one creates it first.
- **Two-step move.** The worker's existing copy job verifies the object, then inserts the row with `released = false` in the same transaction that records the copy. A second step takes the storage lock, checks ETag, size, mtime, idle time and minimum copies again, deletes the disk file and sets `released = true`. A crash in between leaves both copies, and the next pass finishes.
- **Tier pass** (new `internal/slm/tier.go`), run each minute from `Worker.reconcile`: select cold files in pages, queue them with `insertCopies`, release, and sweep unreferenced objects. Tier copies get `role = 'tier'`, which keeps mirror repair away from them.
- **Not used:** placeholder files, a second job queue, new config keys or new dependencies.
- **Pending by user request:** fast-disk read-through caching and bringing files back on read. This tier work does not implement either behavior.

## Critical files

- `internal/files/tier.go` (new), `files.go` (`Backend`, `Put`, `recordAccess`, `Observe`), `missingdisk.go`, `recover.go`, `lifecycle.go`
- `internal/slm/tier.go` (new), `reconcile.go`, `worker.go` (`commit`), `mirror.go` (`EnqueueApprovedPlan`, `insertCopyChunk`), `policy_store.go` (`SavePolicy`, `ApprovePlan`), `check_replicas.go`, `events.go`
- `internal/db/schema/{sqlite,postgres}/040_slm_tiered.sql`
- `internal/vfs/mounts.go`, `internal/web/templates/admin.html`, `internal/web/slmadmin.go`

Reuse: `insertCopies`, `matches`, `loadPins(...).covers`, `slmTimeScale`, `Service.underLock`, `lockTarget`, `quarantine`.

## Branch and way of working

- Tiering is experimental and must not reach the production-ready mirror line. Work happens on a new branch `devel/v1.1.0`, created from the committed head of `devel/v1.0.0` (`e4fab0a`), in a new worktree at `/home/mbartsch/devel/goFileServer-v1.1.0`. All paths in this plan refer to that worktree.
- The uncommitted changes in the current `devel/v1.0.0` tree stay there untouched and are **not** in the new branch. Some of them touch the same files (`internal/files/lifecycle.go`, `internal/vfs/vfs.go`, `docs/HANDOVER.md`), so `devel/v1.0.0` must be merged into `devel/v1.1.0` after they are committed.
- Auto mode: checkpoints report progress and do not wait for an answer. Work stops only if a task still fails after two different attempts, or if the spec turns out to be wrong.
- The admin page and the docs mark tiering as experimental.
- Creating the branch and worktree is part of this request. Commits, pushes and deploys are not.

## Tasks (test first, in order)

- [x] T-1: `git worktree add -b devel/v1.1.0 /home/mbartsch/devel/goFileServer-v1.1.0 devel/v1.0.0`. Verify: `git worktree list`, and `git status` unchanged in the original tree

- [x] T0: Write `spec/tier-storage/spec.md` and `plan.md`. Record the test baseline of the new worktree. Verify: `go test -count=1 ./...`

**Phase 1: overlay, with rows inserted by the tests**
- [x] T1: Migration 040. Verify: migration tests on SQLite and PostgreSQL, and the SQLite to PostgreSQL copy test
- [x] T2: Overlay `Stat`, `List`, `Open` and tier error mapping; fall back to a mirror copy; make the empty-disk check ignore moved files (AC-10, AC-11, AC-12, AC-17, AC-19). Verify: `internal/files/tier_test.go`
- [x] T3: Overlay `Write`, `Rename`, `Copy`, `Remove` (AC-13, AC-14). Replace the three `*storage.Local` checks in `internal/files` with a helper that looks through the overlay. Verify: overwrite, version restore, folder rename, trash and restore, copy, move to another storage
- [x] T4: Recovery moves the rows when a folder rename reached the disk but not the database (AC-15). Verify: tests for interrupted steps on local storage and an S3-like backend.
- CHECKPOINT

**Phase 2: moving files**
- [x] T5: Record `last_at` on reads and on `Put`; switch recording on while an approved tier policy exists (AC-2, AC-3)
- [x] T6: Approval sets `approved_revision` and `tier_since` for tier policies, and `SavePolicy` requires an SLM-only destination. `EnqueueApprovedPlan` queues nothing for tier; the pass does (AC-4, AC-8). Update existing tests that assert the old behaviour and report each one
- [x] T7: Selection of cold files, with pins and minimum copies. Count only verified copies of the current ETag (AC-1, AC-2, AC-3, AC-7, AC-9)
- [x] T8: Record the row at commit, then release under the storage lock (AC-1, AC-5, AC-6, AC-15). The file watcher must not treat the removal as a user change (AC-11)
- CHECKPOINT

**Phase 3: upkeep and administration**
- [x] T9: Sweep of unreferenced tier objects (AC-16)
- [x] T10: Include tier copies in the hourly check, never serve a quarantined one, and keep the Quarantine tab's repair action from requeueing them (AC-21)
- [x] T11: Refuse the storage mark change (AC-18)
- [x] T12: Admin page: Continuous status, moved count and bytes, "Idle days before tiering" label, updated hint for keep days (AC-20)
- CHECKPOINT

**Phase 4: evidence and docs**
- [x] T13: End-to-end test through WebDAV: upload, tier, range GET, PROPFIND ETag, overwrite, restore the version, delete, purge (AC-1, AC-10, AC-11, AC-13, AC-16)
- [x] T14: Update `STORAGE-LIFECYCLE.md` (product contract and safety rules), `DESIGN.md` (bytes are no longer always at their real path), `README.md` and `HANDOVER.md`
- CHECKPOINT

## Phase 5. Ordered storage tiers

The owner confirmed the four decisions below on 2026-12-21. Implementation and tests are pending. See [the acceptance criteria](spec.md#ordered-tiers).

| Decision | Required behavior |
|---|---|
| Idle time | Start a fresh clock on arrival at each level. A read resets the clock there. |
| Source removal | Offer migration to the next tier or cancellation. Migration includes future writes. Never offer permanent file deletion. |
| Source scope | Replace a source only when the policy explicitly covers one entire storage. |
| Retention | Move retained objects too. Preserve their original expiry dates, including indefinite retention. |

### Example policy

One policy governs all three levels. The source is separate from the ordered list of destinations. Each destination's `IdleDays` is the wait on the preceding level before moving **to** that destination.

```go
Policy{
    Action:        "tier",
    SourceScope:   "storage",
    StorageID:     fastDisk,
    MinimumCopies: 1,
    TrashDays:     30,
    Destinations: []Destination{
        {StorageID: slowDisk, Priority: 1, IdleDays: 10},
        {StorageID: cubbitS3, Priority: 2, IdleDays: 30},
    },
}
```

For a file idle since approval, the first move is due on day 10. If it reaches slow disk that day, the next move is due on day 40. A read on day 25 defers that move until day 55. Reads leave the file in place. Overwriting writes a new version to the current source. Fast-disk caching, promotion on read and capacity-based tiering stay deferred.

With `MinimumCopies: 1` the active tier may hold the only copy. Use an independent mirror policy for redundancy. The number of levels does not count as the number of verified copies.

### Execution checkpoints

Write the failing tests for each task first. Run the [verification checks](#verification) at each checkpoint. Keep the boxes open until the corresponding checks pass.

#### Checkpoint 1 — Policy configuration

- [x] T15 (AC-22) — Extend `Policy.Destinations` and `Destination` with ordered tier targets and per-hop idle days. Preserve mirror roles and validation independently.

Add migration 041 for SQLite and PostgreSQL. Reuse `slm_policy_destinations` for order and prefix. Persist idle days, the current placement and its entry time, and enough drain state to resume after restart. Preserve existing tier references, pending releases and approvals. Interpret legacy single-target inputs as one destination using `grace_days` (default 14). Do not move bytes during migration.

Support one to ten distinct SLM-only destinations. Validate positive unique priorities, positive idle days, prefixes and minimum copies. Include order, targets, prefixes and thresholds in the preview and approval digest. Edits require fresh approval. Prevent ordinary saves, mount changes and cleanup actions from bypassing a required drain.

Expose the same ordered list through the admin editor, JSON API and CLI. Show the source separately. Allow adding and reordering destinations. Label each wait with the origin and destination. Show counts and bytes per level.

**Tests.** Round-trip 1, 2, 3 and 10 destinations through both databases and the configuration interfaces. Reject 11, duplicate or ineligible targets, invalid ordering and invalid thresholds. Check schema 040 upgrades, SQLite-to-PostgreSQL copying, legacy approvals, stale previews and mirror regressions.

#### Checkpoint 2 — Automatic movement

- [x] T16 (AC-23) — Advance an eligible file one level per transition using the existing SLM worker, durable queue and tier overlay.

1. Page through eligible files by current placement. Measure idle time from the latest of approval, arrival, last read and last write. Use the existing time scale. Skip pinned and empty files, final levels and draining destinations.
2. Queue an idempotent transfer for the current generation and next destination. Read from the active copy. Keep it available while the worker copies and verifies size and SHA-256 by reading back the target.
3. Under the storage lock, recheck the job lease, policy revision, source identity, placement, access, pins and required verified copies. A stale job cannot switch placement or remove the current bytes.
4. Commit the new reference and arrival time together. Use the existing recoverable release step for source bytes. Reclaim superseded objects only after checking shared references and retention. A restart must resume outstanding work without repeating a completed switch.

**Tests.** Walk chains of 2, 3 and 10 destinations. Test just before, exactly at and after each threshold, delayed arrival, reads, overwrites, renames, pins, minimum copies, pause and reapproval. Verify no skipped levels, no clock reset from worker verification reads and no promotion on user reads. Check IDs, paths, ETags, times, shares, versions and quota after rescan and restart.

#### Checkpoint 3 — Destination drains

- [x] T17 (AC-24) — Drain the slowest destination to its predecessor. If that predecessor is the source, restore files to their logical paths without overwriting newer bytes.
- [x] T18 (AC-25) — For a middle destination require an explicit choice of faster or slower neighbor. Leave files on other levels in place.

Preview the chosen route, affected file count and bytes. On confirmation, persist the policy revision, departing storage, selected neighbor, progress and errors. Stop new placements on the departing level and settle or invalidate in-flight jobs. Use the verified transfer sequence from T16 without waiting for idle time. Keep reads available. Show remaining bytes, blocked items and retry controls in the admin page.

Apply AC-27 to every drain. Include live files, versions, trash, shared references and retained objects. Copy shared content once where possible and update every affected reference. Carry forward original retention deadlines. Never expose retained objects as live files. Do not disconnect a destination while any required reference, unresolved transfer or retained object still depends on it. Finalize the order only after a fresh scan confirms the drain is complete. If no destination remains, stop automatic movement.

**Tests.** Drain the last destination from chains of 1, 2, 3 and 10 destinations. Exercise both middle directions and reject missing or stale choices. Check shared objects, finite and indefinite retention, unrelated levels, attempted bypasses, interrupted drains and retries.

#### Checkpoint 4 — Source replacement

- [x] T19 (AC-26) — Offer **Migrate to next tier** and **Cancel** for an explicitly selected whole storage. Refuse filtered, multi-storage or partial scopes.

Keep the logical storage ID and namespace. Verify all source-resident files and internal data on the replacement, including empty files, versions and trash. Preserve references to files already on other tiers. Reconcile concurrent changes before switching. Serialize the final check and write routing change through the shared VFS and storage locks. Invalidate cached backends and refresh watchers so subsequent writes and overwrites reach the replacement, including after restart. Keep the original source authoritative until verification and cutover succeed.

**Tests.** Check cancellation before migration, refused partial scopes, concurrent writes, destination collisions, interrupted cutover and recovery. Confirm old links, IDs, shares, versions, trash and later-tier files still work. Write and overwrite after disconnecting the original source, then restart and read back.

#### Checkpoint 5 — Live lifecycle and scale

Next, plan only: [mirror a tiered source](mirror-tiered-source.md).

- [ ] T20 — Add a guarded Cubbit test with one ordered policy, fast local source, slow local tier and S3. Keep the separate mirror-plus-tier scenario as regression coverage.

1. Use synthetic files with recorded hashes and a unique, nonempty child prefix under the configured test storage. Register cleanup before writing. Fix `TestFastSlowS3Live` too. S3 rejects `Remove("")`. Remove only the test child prefix, check errors and verify it is empty even after a failed test.
2. Advance simulated time through days 10, 25, 40 and 55. Read a subset on day 25. Check physical placement and logical reads for both groups without resetting the clocks of the untouched group.
3. Check WebDAV listings, range downloads, ETags and shared access. Drain Cubbit back to slow disk, then slow disk back to fast storage. Disconnect each drained backend and compare every file with its original SHA-256.
4. Exercise the admin editor, drain choices, progress, blocked state and retry in a browser. Run 100,000 synthetic files across multiple levels. Record peak memory, page sizes, restart progress and PostgreSQL `EXPLAIN ANALYZE` for the actual candidate and drain queries.

### Failure tests across checkpoints 2–5

Inject interruption during copy, verification, placement switch and cleanup. Exercise full, read-only and unavailable destinations, truncated or corrupt copies, concurrent read/write/rename/delete, policy edits, duplicate workers and expired leases. Restart with persisted state and retry. Assert the last good copy survives, the expected content stays readable and stale jobs cannot delete newer bytes.

Phase 5 is complete only after forward movement, both reverse drains, source replacement and restart recovery pass. Record evidence and remaining gaps in this plan and the handover. Update the product documentation to match the verified behavior.

**2026-12-21 checkpoint evidence.** T17/T18 passed SQLite and PostgreSQL tests for last and middle drains, stale confirmation, shared references, finite and indefinite retention, retry and UI progress. T19 passed SQLite and PostgreSQL tests for cancellation, stale confirmation, ready-state restart, source outage/retry, partial-scope rejection, versions, trash, concurrent writes and stable-ID future writes. Cubbit VM live tests passed `TestS3Live`, `TestFastSlowS3Live`, `TestTierSourceMigrationS3Live` and the forward ordered flow. Reverse-drain extension is in the updated live test and awaits a VM run. Full SQLite passed 471 tests; full PostgreSQL 17 passed all 15 packages with `-p 1`. Migration 044 adds the candidate lookup index; SQLite EXPLAIN uses the generation and job composite indexes. The first 100,000-file VM attempt timed out after 30 minutes while calling `files.Put` per item. A second run moved 6,387 files, then was stopped at 7 files/second. A parallel worker run with fsync disabled only for disposable synthetic data is in progress. Browser inspection and PostgreSQL `EXPLAIN ANALYZE` for candidate/drain queries remain open.

**2026-12-22 tier layout and browser update.** New tier objects now preserve mirror source-label-relative paths. `slm migrate-tier-layout` previews legacy flat objects by default; `-apply` moves and hash-checks them, repoints database rows, and stores older generations under `.versions`. SQLite and PostgreSQL tests cover new paths, dry-run, migration retry and version preservation. The optimized 100,000-file run reached 47,215 first-tier copies in 38 minutes and was stopped before its 90-minute timeout because it could not complete both passes. A clean 30,000-file VM mirror run passed with create, trash and rename during sync; final resync verified all live copies. Cubbit `TestOrderedTierS3Live` passed on the VM, draining S3 to slow storage and then back to the fast source. Browser checks on an isolated VM server covered destination add, tier idle-day controls, drain choices and preview, plus a seeded blocked state and retry. They exposed the missing initial destination idle-days field and the unset `TierDrain.PolicyID`/drain-ID lookup bug; fixes are covered by tests.

**2026-12-22 validation extension.** `TestTierThroughWebDAV` passed with a shared user; owner and recipient PROPFIND metadata stayed stable after tiering, and both read the tiered bytes. `TestTierDrainRetriesAfterDestinationFailureAndWorkerRestart` passed: unavailable target blocked the drain, retry after repair resumed with a fresh worker and preserved content. PostgreSQL 17 `EXPLAIN (ANALYZE, BUFFERS)` used a disposable synthetic schema with 100,000 files, matching SLM indexes and generation/copy/job rows. The ordered candidate page returned 1,000 rows in 35.3 ms (warm buffers); the drain selector returned one row in 22.2 ms. The single-destination candidate page returned 1,000 eligible rows in 109.1 ms including 48.7 ms JIT compilation (26.7 ms executor time); it used indexed access-bucket, generation and job lookups. The PostgreSQL 100,000-file workload reached 100,000 copies on each tier with observed peak RSS of 45 MiB. Its final test output was lost when the command session reset; a logged rerun is in progress. Candidate page size is 1,000; worker copy batch is 64. SQLite full suite passed 476 tests across 15 packages; PostgreSQL full suite passed all 15 packages with `-p 1`; vet and gofmt passed.

**2026-12-22 failure tests.** The list above now has tests for all five moves: source to first tier, first to second tier, drain to the source, drain to the next tier, and source migration. They cover full, read-only and unavailable storages on both sides, truncated and changed objects, a failed switch, a worker stop at any step, user actions during the move, policy edits, a lost lease and an upload between copy and record. An S3 source passed forward movement, restart, rename, copy, trash, version restore and migration to a local disk on MinIO. Seven bugs were found and are fixed; the [handover](../../docs/HANDOVER.md#tier-bugs-found-on-2026-12-22-fixed) lists them with their limits and the test counts. T20 and phase 5 stay open until the S3 tests ran on Cubbit with these fixes. Not covered: an outage of an S3 source during a move, and an S3 source on a real provider.

## Risks

1. **Data loss from deleting the wrong bytes.** The release step repeats every check under the storage lock and removes only a disk file whose size and mtime match the verified copy.
2. **Missed backend path.** Anything that bypasses `files.Service.Backend` would see the file as gone. T3 includes a grep for direct backend use.
3. **Shared objects.** Versions and copies point at one object, so only the sweep deletes tier objects, never a feature's own delete.
4. **Query cost.** Listing a folder adds indexed queries. Migration 044 adds `(generation_id, action, state)` for pending-job checks. On the VM SQLite fixture, the candidate plan changed from scanning `slm_jobs_claim(state)` per file to indexed lookups through `slm_generations_source` and `slm_jobs_generation_action_state`. Synthetic PostgreSQL 17 plans measured 35.3 ms for an ordered 1,000-row candidate page and 22.2 ms for one drain row; the single-destination candidate page measured 109.1 ms including JIT, 26.7 ms executor time. These warm-buffer plans do not measure storage I/O. Both 100,000-file tier copy counts were observed, but the stress-test exit status needs certification.
5. **Downgrade.** An older binary does not know the table, would treat moved files as deleted and drop their rows. The handover must say so before any deploy.

## Verification

- After each task: `rtk gofmt -l internal cmd`, `rtk go vet ./...`, `rtk go test -count=1 ./...`
- At each checkpoint, also run the uncached full suite with `NCCLONE_TEST_PG` against disposable PostgreSQL 17. Stop the container afterwards. Report passed, failed and skipped counts separately for SQLite and PostgreSQL. Update the spec, task checklist and handover with the results.
- S3 live coverage uses `NCCLONE_TEST_S3`. On 2026-12-21, Cubbit passed on the VM with a random isolated prefix: `TestS3Live` (backend operations and verified cleanup), and `internal/slm -run Live` (including fast local source, slow local mirror, ordered S3 tier flow, and mirror flows). IDrive `TestS3Live` failed before writing: the configured access key was rejected. The 5 GiB test stayed disabled. On 2026-12-22, tiering from an S3 source passed on MinIO, with unchanged dates and ETags after a drain or migration to S3.
- Browser: the admin page is reported as "not checked in a browser" unless it was opened.
- 2026-12-21: the SQLite suite passed (452 tests). The full suite passed on disposable PostgreSQL 17 with package execution serialized and `max_connections=300`. Cubbit live S3 checks passed with isolated prefixes.
- No commit, push or VM deploy unless you ask.
