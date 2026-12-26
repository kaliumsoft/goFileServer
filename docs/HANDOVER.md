# Handover — ncclone

Read this first. Then read `docs/DESIGN.md` (architecture) and `README.md` (how to run).
Last updated: 2026-12-24. The long change log through 2026-12-19 is in git: `git show 136e455:docs/HANDOVER.md`.

## Resume here · 2026-12-23, 18:00 UTC

Branch `devel/v1.1.0` has a large round committed on 2026-12-23 after `2544909`, including migrations 045 (job start time) and 046 (profile theme) for SQLite and PostgreSQL. `docs/CLAUDE-HANDOFF.md` is an older, unrelated untracked file.

1. **Verified.** SQLite: 774 passed, 31 skipped. PostgreSQL 17: 621 passed, 25 skipped. Both are full uncached runs in all 15 packages. Later changes of three CSS rules and of `admin.js` (the policy form shows "Restore missing files from mirror" for mirror policies only) were followed by the `web` and `cmd/ncclone` tests on SQLite and the browser check only. gofmt, vet, JS and diff checks are clean.
2. **Previously deployed to the VM** as `2544909+tier-form` (standalone binary, still named `ncclone-b696d64`). Migration 046 ran there. Rollback: `ncclone-b696d64.prev-tier-form`, `.prev-pending-tasks` or `.prev-file-info`, with database dumps `ncc-before-pending-tasks.dump` and `ncc-before-file-info.dump` in `~/ncclone-vm/`.
3. **Browser checks** ran on a local server with local Chromium, not on the VM: all earlier admin and Account checks, File info as administrator and as a share recipient, the missing-disk warning on the home page, the share dialog and the Pending tasks tab at 320 to 1280 px.
4. **Next:** the owner tests on the VM. The next feature is only planned: [mirror a tiered source](../spec/tier-storage/mirror-tiered-source.md). One question in it is open.
5. PostgreSQL runs need `-timeout 40m`: `internal/slm` can pass Go's limit of 10 minutes on a busy machine.

## Current state

- 2026-12-26, not deployed (1.0 has the same change): three defects of the mirror worker are fixed. On a slow line a batch of 64 copies outlived the 10 minute lease, so the same files were uploaded again and again and nothing was recorded. A job on an object store is now committed as soon as it is uploaded and verified; local jobs keep the shared batch. The lease of every claimed job, tier jobs and their read-back included, is renewed until the job ends, and a job that another owner took is cancelled without removing that owner's object. Mirror copies to object stores now run in parallel, `slm.parallel` (1 to 32, default 4) at once, each holding one 16 MiB part in memory; two copies of one source file or to one object name never run together, and tier, delete and local jobs run alone. The final server-side copy still runs one at a time (`moveMu` in `publish`). In a versioned bucket some S3 services answer HEAD of a deleted object with 405; with the delete-marker header this now counts as not found. There is no database change. Tests: `internal/slm/parallel_test.go`, `TestS3DeleteMarker405`, `TestSLMParallel`.
- 2026-12-26, not deployed (1.0 has the mirror part): a mirror job no longer downloads every object to verify it. The source is hashed with MD5 beside SHA-256, and the object's ETag (plain MD5, or the multipart form) proves the copy; else the object is read back, because with KMS or customer keys an ETag proves nothing. On an object store the object at the final name is now checked after the server-side copy; a wrong one is removed and the job retries. `slm_copies.method` is `etag-md5` when nothing was read back, else `sha256-readback`. **Tier jobs still read each copy back in full once**, as do tier drains and source migrations; a tier job also reads the final object back when its ETag no longer matches. `S3.Copy` now copies up to 5 GiB in one request, which keeps the ETag provable; larger objects are copied in parts and read back once. A matching ETag does not prove that the stored bytes stay intact; the re-check does. On a bucket whose ETags prove nothing, the server-side copy is checked by size only. `slm.recheck_after` now takes whole days (`30d`), durations, or `never`, as one value or per storage kind (`{s3: 365d, local: 30d}`); an unknown kind stops startup. Unset, local storages are read back every 24 hours and others every 365 days. **This covers tier copies too**: a verified tier copy on S3 is read once a year, not once a day. A quarantined tier copy is still read again after 24 hours at the latest, also with long times or `never`. There is no database change. Tests: `internal/slm/etag_test.go`, `TestRecheckFollowsStorageKind`, `TestRecheckCoversTierCopies`, `TestSLMRecheckAfter`, `TestS3CopyRequests`.
- 2026-12-26, not deployed (1.0 has the same change): mirror and tier jobs, tier drains and source migrations are processed only with `slm.worker: true`, which is off by default. While it is off, Admin > Storage lifecycle shows a warning with the setting to add before a restart. Test: `TestSLMAdminWorkerOffWarning`.
- 2026-12-26, not deployed: the Edit policy form keeps the storage of a policy when it is no longer a source storage. Before, saving the form dropped it. Test: `TestSLMAdminSourceStorageList`.
- 2026-12-26, not deployed: a mirror copy looks at an unrecorded file at its target path. With the same size and SHA-256 it is recorded as the verified copy and nothing is written; from then on it belongs to the mirror like any copy. With other content it moves to `.versions/<path>.existing-<job id>` before the new copy takes its place, and nothing deletes it. A rename or move that the mirror follows does the same, as `.existing-r<copy id>`. On S3 a job waits with an error when such an object also has objects below its name. Tier, drain and source migration jobs do not change, and there is no database change. Not covered: the next job does not check a `.versions/<path>.<generation>` name before it moves an old version there. 1.0 has the same change. Tests: `internal/slm/reuse_test.go`.
- 2026-12-26, not deployed: On the admin Performance tab, copy jobs that ended with "source superseded" are now a warning with a count. They are no longer in the failed count or under Latest errors. Job states and stored data do not change. Test: `TestPerformanceTabSupersededJobsAreAWarning`.
- 2026-12-26: a change to documentation only (`docs/` and root Markdown files) no longer runs the tests in CI. The required `test` check still reports success. `scripts/docs-only.sh` decides; releases and manual runs always test.
- 2026-12-26, not deployed: `ncclone -version` (or `--version`) prints the version, commit, build time (UTC), Go version and platform, without reading a configuration.
- 2026-12-26, not deployed: in Admin > Mounts, a mount marked for mirror and tier jobs only shows no "Visible to" or name fields, and the mounts list shows `SLM_Internal` as its "Visible to". The saved scope is kept for when it is unmarked; a marked mount saved with an empty user or group name gets "Everyone". Test: `TestSLMOnlyMountHidesScope`.
- 2026-12-26, not deployed: Admin > Mounts has an "S3 credentials" form on each S3 mount. The server sends only a masked form of the stored keys. New keys must read and list the bucket, and write and delete a test object unless the mount is read-only, before they are saved. While a source migration of the storage runs, the change is refused; a blocked migration gets the new keys. A mount can no longer be both read-only and storage for mirror and tier jobs; existing ones keep working. Tests: `TestUpdateS3Keys`, `TestUpdateS3KeysDuringSourceMigration`, `TestMountKeysForm`.
- 2026-12-26, not deployed (1.0 has the same change): unmounting keeps the storage row, but an S3 storage that nothing needs any more loses its access and secret key and gets the kind `removed`. So does the old storage of a mount whose path was changed, and the hourly prune cleans leftovers of earlier versions. The keys stay while something needs them: a policy, mirror or tier copies, tiered files, an unfinished drain or source migration, an open copy job or multipart upload, or versions of files on another storage. They go on a later prune. The copies of the keys that finished source migrations hold are masked (`******` and the last 4 characters); unfinished migrations keep them whole. A removed storage is not listed on the SLM page, is not scanned, is no mirror or tier source and cannot be chosen for a policy. A copy job still open for one of its files is made from a mirror copy, or else ends as "source superseded", and a mirror copy of such a file is not deleted while its original cannot be checked. Its trash is no longer listed and stays in the bucket, as do its old versions. The schema does not change. Tests: `TestForgetS3Keys`, `TestSLMAdminUnusedStorages`, `TestRemovedStorageIsNoCandidate`, `TestRemovedStorageEndsOpenCopies`, `TestDeletingMirrorKeepsCopiesOfAnUnmountedBucket`.
- 2026-12-25, not deployed: seventeen bugs from an audit are fixed. Each has a regression test, except the three in the web page scripts, which were checked in headless Chromium on 2026-12-26. The schema does not change.
  - Visible change: the user form in Admin no longer ticks "Administrator" or a group that only the sign-in service gives, and says that these are managed there. Before, saving the form stored them as local rights, so they stayed after the sign-in service took them away. The badges in the user list still show them. Rights that were already stored this way stay until an admin unticks them. `ncclone user enable` and `disable` no longer store a temporary admin right as local.
  - Auto-recover no longer overwrites a file saved while it copies (it stages the copy in `.ncc/tmp`), and keeps the date the index has.
  - With fsync on, a local disk also syncs the folder after a rename. If that sync fails, a write or a batched copy reports an error although the file is in place; a rename only logs a warning. A filesystem that cannot sync folders counts as success. A power cut was not tested, and new folders are not synced into their parent.
  - The mirror check takes the longest unchecked copies first. Before, copies past the first 2000 or so of each pass could stay unchecked.
  - A multipart upload that S3 no longer knows starts again, and a cleaned-up upload also drops its part records. A new upload first drops part records that an older version left behind.
  - The stale-staging sweep also removes old plain files, which a stopped upload leaves in `.ncc/tmp`.
  - With several tiers and `minimum_copies`, a mirror on the next tier's storage no longer counts. Before, both copies could end up on one storage, or the file was copied again on every pass without being released.
  - A finished background job no longer reloads the page while the file manager is busy, or while it shows a failed upload. The folder filter is disabled while an operation runs.
  - Emptying the trash goes on past an item that fails, and finishes when the browser is closed.
  - The delete dialog says that items go to the trash, not that it cannot be undone.
  - Items can be selected while files are being copied into the open folder. Before, the "copying" rows stopped the selection script.
  - 2026-12-26: an upload that is saved now succeeds when its mirror copy cannot be queued. The error is logged and the copy is queued again by the background janitor. A restart loses the list of pending copies; the log names the files.
  - 2026-12-26: each password link has its own cookie, so unlocking a second link no longer locks the first.
  - 2026-12-26: a thumbnail build no longer ends when the first visitor who asked for it leaves. It has its own limit of 2 minutes.
  - 2026-12-26: a source migration reads and verifies everything once more before it takes the storage lock. Under the lock it copies only files whose size, date or ETag changed since. A file changed directly on the disk with the same size and date in that window is not copied again.
  - 2026-12-26: a mirror copy that serves a file in place of the main copy is no longer read in full on every request when it is too large for the read cache and checking is expensive, see Decisions. The database connection is also no longer held while a copy is checked.
  - 2026-12-26, cleanup: the unused `TierScheduler` type is removed.
  - 2026-12-26: a 4-hour stress test of 4266bbe (2.07 million requests, no wrong contents) led to four fixes: a refused database connection is no longer answered as a wrong password (503) and new PostgreSQL connections wait up to 5 seconds for a free slot; the trash page shows 200 items per page; a folder listing looks up mounts and shares twice instead of four times; the mirror follower pauses ten times as long as its last run took.
- 2026-12-24, not deployed: users create app passwords on their account page (Account > App passwords). The admin page only lists and revokes them; `ncclone user apppassword` stays. Release 1.0.1 has this change too.
- 2026-12-24. A delete or restore whose rename fails on a local disk no longer leaves a journal row, because nothing has moved (S3 keeps the row, as before). A leftover row whose two paths are both missing is dropped with a warning, but only when `.ncc/trash` exists on the storage and neither the index, the trash nor a tier record knows the file or either path. Else the row stays and the start still logs "lost both paths". Before, such a row was reported at every start for good.
- 2026-12-24. VM runs 64ad252 with schema 049. The running checksum matched the build, the listening log showed the commit, and `/login` and `/status.php` returned HTTP 200. Rollback binary is `ncclone-b696d64.prev-before-64ad252`. That binary is older than the schema check (#126) and may start on schema 049 without an error, so always restore `~/ncclone-vm/ncc-before-049-64ad252.dump` with it.
- 2026-12-24, merged into `devel/v1.1.0` and deployed to the VM as 64ad252: the 20 findings of a code audit are fixed, one pull request each (#122 to #141). The schema goes to version 49. With all 20 merged locally, SQLite passed 929 tests (18 skipped) and PostgreSQL 17 passed 777 (11 skipped) in all 15 packages, both with the S3 tests on a local MinIO. After the last change to #140 (a move to S3 is not read back), the merged version passed 915 tests on SQLite (32 skipped, without the S3 tests) and the CI run on PostgreSQL. The `codeql` workflow is disabled on GitHub, so that last change had no code scan. On a local MinIO, dates and checksums survived renames, trash, restore and moves to S3 and back, and all files survived a simulated stop in the delete part of an S3 rename (move, trash, restore). Not checked: another S3 provider, a real identity provider, and the changed admin pages in a browser.
  - Data safety: a missing S3 bucket no longer looks like an empty storage (#127). A background move notices a same-size edit (#122). A replaced folder goes to the trash (#123). The last good mirror copy is kept (#132). A listing during a move no longer drops versions and shares (#134). An S3 rename that stops halfway loses no file (#139). A move to a local disk reads the copy back before it deletes the original (#140). Files on S3 keep date, ETag and checksums when they move (#141). A rescan does not store the checksum of an older content (#124). A file that a folder replaced is indexed (#128). Version files that no file uses are removed later (#137).
  - Database and sign-in: idle connections are kept (#125). The server refuses a database from a newer version (#126). Requests to an identity provider end after 10 seconds (#129). An invalid group name is skipped (#130). The admin page checks password and groups before it saves a user (#131).
  - Speed and cleanup: an upload no longer runs queries per received share (#135). A chunked upload to a local disk needs no temporary copy (#136). Abandoned S3 uploads are cleaned up (#133). Unused code and the "Retire" action are gone (#138).
- 2026-12-23, branch `feature/unified-search` (on top of `0b890e4`, not merged): the search field of the Nextcloud desktop, Android and iOS apps and of GoFileServer Sync finds files by name (`internal/ocs/search.go`, [Compatibility surface](DESIGN.md#compatibility-surface-nextcloud-desktop-client)). `vfs.Search` reads the index once instead of listing each folder, and the web page `/search` uses it too. That page now covers all files (it stopped after 20,000 items) and lists the newest first. A mount that cannot be opened no longer empties the result. SLM-only volumes are never searched, not even for administrators. With 100,000 files in 1,000 folders a search took 60 ms on SQLite and 45 ms on PostgreSQL; the old one gave up after 1.2 seconds. Limits: files put on a disk directly are found once their folder was opened or rescanned; letters outside ASCII are compared in Go, so such a term reads more rows (0.3 seconds in that test). Accented letters match in both Unicode forms, because Macs store `é` as two characters. Links to a file in the top folder use `/?dir=.`, which gave an error 500 before. Checked with the real desktop apps 4.0.6 and 35.0.7 in a container. The Android and iOS apps were checked against their source code only. SQLite: 784 passed, 32 skipped. PostgreSQL 17: 632 passed, 25 skipped.
- 2026-12-24. VM ran c109896 (now ae1266d on the branch, after a rebase). Performance acknowledgements replace only the refreshed error list, so the scroll position stays put for the next error. All 86 web tests pass. Rollback binary is ncclone-b696d64.prev-before-c109896.
- 2026-12-24. VM runs 3d3af05 with schema 048. The running checksum matched the build, the listening log showed the commit and /login returned HTTP 200. Rollback binary is ncclone-b696d64.prev-before-3d3af05.
- 2026-12-24. Performance lets an administrator acknowledge a job failure for all admins. Schema 048 saves the failure fingerprint separately, preserving job history and counters. New attempts and request errors remain visible. Chromium checked the failure fixture at 375 px. SQLite passed 779 tests (32 skipped) and PostgreSQL passed 627 (25 skipped) across all packages, with three interrupted PostgreSQL packages rerun. VM backup before 048 is ~/ncclone-vm/ncc-before-048-1e2cfdc.dump.
- 2026-12-26. "Latest errors" has an "Acknowledge all" button when it shows more than one error. It posts only the shown fingerprints, so an error with a new attempt stays visible. It also fixes the list staying on screen until the next refresh after the last error was acknowledged. The list leaves out "source superseded" jobs and shows the 10 newest unacknowledged errors, so older ones appear after the newer ones are acknowledged (only the 1000 newest errors are searched). Checked in headless Chromium at 1280 px and 375 px.
- 2026-12-24. Edit policy uses the same secondary button as Drain and retains its native disclosure behavior. Chromium showed the saved policy controls at 375 px. VM build 0abaf09 passed the login check before this change. Full suites before the label and button changes passed 779 SQLite tests (32 skipped) and 627 PostgreSQL tests (25 skipped).
- 2026-12-24. Mobile file actions use two columns and full-width search fields. Narrow admin navigation stacks below 351 px. Buttons have pressed and disabled states. Tier creation and editing now say “Days before move to this destination” for each destination. Chromium checked rendered files, administration and new policy templates. The edit form was checked in source.

- 2026-12-24. Delete is a separate red button at the bottom right of the policy controls. Chromium verified placement at 390 and 1440 pixels. VM build 647b842 resumed drain #1. The back-to-back worker passed 779 SQLite tests (32 skipped) and 627 PostgreSQL tests (25 skipped). After moving Delete, all 86 web tests passed again on each database. Parallel drain copies await approval.

- 2026-12-24. Running and blocked drains count toward Pending tasks. Pending tasks and Storage lifecycle show progress above the forms and refresh running drains every five seconds. Chromium verified a simulated running-to-blocked update and retry visibility. The Drain button in each eligible policy opens route preview and confirmation. Between scheduled reconciliation passes the worker processes drain objects back-to-back, polling once per second when idle. Focused SQLite and PostgreSQL tests passed. Chromium verified the policy controls and Pending tasks refresh on locally rendered pages. VM schema 47 verified on 2e98faf.

- PostgreSQL migration 047 adds missing drain totals on databases created by an early version of 042. The VM reported SQLSTATE 42703 at schema 46. Backup before upgrade is `~/ncclone-vm/ncc-before-047.dump`. The upgrade regression and drain failure recovery tests passed on PostgreSQL 17.

- 2026-12-24, deployed as 9f72588. Every server log line starts with its type: `app`, `access`, `error` or `auth` (`internal/logs`, `cmd/ncclone/logging.go`). Each output can pick types with `logging.console.types` and `logging.file.types`; empty means all. Requests are now `access` lines at INFO, on by default, with the client address, user, full path, status, bytes and duration. They used to be TRACE lines with only an endpoint category. Tokens in public links and client sign-in links are masked in the path; query strings are not logged. `req` links the lines of one request. Code that logs while serving a request must use the `slog.*Context` functions, or the line has no `req`. Separate files per type are not built. SQLite: 778 passed, 31 skipped. PostgreSQL 17: 624 passed, 25 skipped, 1 failed. The failure was `TestTierThroughWebDAV` ("the restored file never moved") while both suites ran at once with load near 12 on 4 cores. It then passed 5 repeats alone and 2 repeats of the whole `cmd/ncclone` package, so timing is the likely cause (each worker pass gets 1.2 seconds). The race detector was clean on `cmd/ncclone`, `auth`, `web`, `dav` and `ocs`. A local server wrote both formats correctly. Not checked: single sign-on lines, log growth under real sync load.
- 2026-12-23. The repository moved to `kaliumsoft/goFileServer`. The Release workflow publishes images to `ghcr.io/kaliumsoft/gofileserver` from now on. Images up to 0.0.13 were published as `ghcr.io/mbartsch/gofileserver`.
- 2026-12-23. `master` (`d775ed0`) has the v1.0.0 line, the access fixes from this branch and a Release workflow that releases the latest or a given tag (PRs #118 and #119, squash-merged). 1.0.0 was released from it on 2026-12-23 with Linux binaries and the public image `ghcr.io/kaliumsoft/gofileserver`. `devel/v1.0.0` equals `master`. Merging `master` here will probably conflict.
- 2026-12-23. Admin → Pending tasks lists home folders whose account is deleted (`internal/files/leftover.go`). Removing one deletes the folder, its trash, versions and index rows. If a storage in use covers the folder, only the records go. Tiered files, unfinished operations and versions used elsewhere block it. The storage row stays with kind `removed`, because mirror history refers to it, and auto-recover, scans and sweeps skip it. Mirror copies stay. Deleted group folders and mounts are not listed.
- 2026-12-23. The share dialog and the Shares page use dropdown lists for users and groups. The password shows only for links. Recipient and permissions show only for users and groups.
- 2026-12-23. File info uses the entry resolved by `h.FS.Stat` for files and shares. It counts distinct verified mirror storages for the current version and shows the active tier and earliest eligibility for the next move. Only signed-in administrators see storage names. Opening Info leaves the idle clock alone. A read resets it. Pinned files, incomplete moves, paused policies, the last tier and insufficient copies show a reason instead of a countdown. Folder details are unchanged. An unmount while the storage is already open is not noticed: the disk check runs when a storage is first opened.
- 2026-12-23. The Files page checks even cached mount roots when opening the home listing. An unavailable mount produces a warning and an entry in Performance while other folders stay available. Only administrators see the disk path and the confirmed accept-empty action. The action creates a one-time marker and does not mount a device.
- 2026-12-23. A tier policy editor now selects the saved source storage and shows each destination’s idle time. The template uses the current policy when iterating over storage choices.
- 2026-12-23. Admin sections share a side navigation on desktop and a grid on smaller screens. Expanded editors put Save on the right and separate destructive controls. Mounts group Rescan with Save and show Browse beside the path. The group folder summary reflects All users. Performance recovery buttons identify the disk from the error because the failed disk may be the source.
- 2026-12-23. Only signed-in administrators see the build footer. Page templates now pass the page data to it. Supply `main.version`, `main.commit` and `main.buildDate` (UTC) as linker flags on standalone builds. A plain Go build reports an unknown build time.
- 2026-12-23. Account → Profile previews and saves Light, Dark or Auto for the signed-in user. Auto follows the device. Migration 046 defaults to the existing dark appearance. Profile submissions without a theme preserve the current setting.
- 2026-12-23. Performance now passes the server's base path into the template for both the page and the polling response. A storage error with an accept-empty action used to interrupt rendering. The regression test exercises both routes under a URL prefix.
- 2026-12-23. Offline `scan --verbose` prints each path before reading it. `--progress` announces each storage and prints the current file number at most once per second as files start. Both write to stdout and can be combined. Default output is unchanged. The VM received the standalone binary and Docker archive for `6598882` and then `b696d64` (includes both flags). SHA-256 checksums matched for both copies. The service was left running unchanged.
- 2026-12-21, branch `devel/v1.1.0` (worktree `goFileServer-v1.1.0`, not deployed): experimental tier storage. Spec and plan are in `spec/tier-storage/`, behaviour in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md#tiering-experimental). Schema 040 adds `slm_tiered`. **An older binary on a database with moved files drops their rows, so back up the database before the first start and do not roll back after files have moved.**
- Tier layout and browser update, 2026-12-22: new tier copies now use the same source-label-relative tree as mirror copies; existing flat `slm-tier-<generation>-<filename>` objects have a dry-run-first `slm migrate-tier-layout` command. Run `-apply` with the server stopped; it refuses a marked-running tier job, verifies destination hashes, moves older generations under `.versions`, and resumes after interruption. The uncached SQLite suite then passed 476 tests across 15 packages; the PostgreSQL suite passed all 15 packages with `-p 1`; vet and gofmt passed. The 100,000-file PostgreSQL tier stress test passed in 7,027.66 seconds; it verified 100,000 released copies on each ordered tier (200,000 total). The clean 30,000-file VM mirror stress test passed with move, trash and create during sync; final resync verified live copies. Cubbit forward movement, both reverse drains, and source migration passed live tests. Browser checks passed on an isolated temporary VM server; blocked progress/retry used seeded state, and the normal VM server was not restarted. WebDAV shared-user checks and drain retry after target outage/restart passed. PostgreSQL 17 synthetic `EXPLAIN (ANALYZE, BUFFERS)` measured 35.3 ms ordered candidate page, 109.1 ms single-destination candidate page including JIT, and 22.2 ms drain row. Fast-disk read-through caching and bring-back-on-read remain pending by user request.
- [Phase 5 execution and tests](../spec/tier-storage/plan.md#phase-5-ordered-storage-tiers): T15–T19 complete. T20 Cubbit movement, source migration, browser drain controls, WebDAV shared reads, targeted drain retry after outage/restart, synthetic PostgreSQL candidate/drain plans, and the 100,000-file PostgreSQL tier run passed. The [tier bugs](#tier-bugs-found-on-2026-12-22-fixed) are fixed. T20 stays open until the S3 tests, with the reverse drain and the S3 source, ran on Cubbit with these fixes.
- Tier failure tests and fixes, 2026-12-23: `internal/slm/tier_faults_test.go` covers the failure list of the plan and `internal/slm/tier_s3_source_test.go` covers an S3 source. The seven bugs they found are [fixed](#tier-bugs-found-on-2026-12-22-fixed). SQLite then: 751 passed, 31 skipped. PostgreSQL 17 then: 598 passed, 25 skipped (fewer stops per move there); the next entry records the subsequent run at b696d64. The S3 tests of `internal/slm`, `internal/files` and `internal/storage` passed on a local MinIO, and the full-disk tests in a container with a 4 MB disk. One SQLite run stopped the worker at each of 3,905 steps of the five kinds of move (by cancelling its context, as a shutdown does; not by killing the process), and every move recovered. The runs also showed that `TestTierSchedulerLiveS3` looked for the wrong copy role; that test is corrected.
- Access rules and limits, 2026-12-23 (not deployed): a security review of this branch led to changes in shares, trash, older versions, WebDAV locks, sign-on limits, error texts, mirror storages and HSTS. The rules are in [Decisions](#decisions), marked 2026-12-23. The schema did not change. Go is now 1.27.5 (`go.mod`, `Dockerfile`); a server gets it only with a new build. `start.ps1` no longer sets an admin name and password. At `b696d64`, SQLite passed 764 tests with 31 skips and PostgreSQL 17 passed 611 with 25 skips. The race detector (before the last change to shares) was clean on `vfs`, `dav`, `web`, `auth`, `users`, `ocs` and `cmd/ncclone`. Not checked: the trash page, the file list and the versions dialog in a browser, the desktop client, a deployed server.
- The branch starts at `e4fab0a`. It also contains the rename recovery fix (`rollbackTransfer`, `verifyRenameHashes` and its tests), copied from the uncommitted work on `devel/v1.0.0` because tiering needs it. Merge `devel/v1.0.0` after that work is committed.
- Tiering from an S3 source is checked on MinIO only, not on Cubbit or another provider, and not during an outage of that source. PostgreSQL candidate/drain plans have synthetic 100,000-row measurements, not real-disk timing. After an interrupted folder rename, recovery hashes every file in the folder, so it downloads the moved ones. Editing the path of a mount creates a new storage, so its moved files no longer show there.

- `feature/server-logging` branches from `devel/v1.0.0`. Server logs default to INFO text on stderr. Configure format and level independently under `logging.console` and `logging.file`. A file path enables append mode. See [Server logging](../README.md#server-logging). Rotation is external. Merged as PR #116 (`f5ce444`) and deployed to the VM: PID 617526, `listening` line shows `f5ce444`, `/status.php` returns 200. Rollback binary: `ncclone-vm.prev-222034`.
- Logging verification on 2026-12-20 passed gofmt, vet, SQLite (386 passed, 17 skipped) and PostgreSQL 17 (393 passed, 11 skipped). Local HTTP checks covered mixed and single outputs, append, permissions, token privacy and startup errors. Production rotation and load remain unchecked.
- PR #115 (squash-merged as `e5d6a37`, branch commit `e8738c5`) split `internal/files/lifecycle.go` into `versions.go`, `operation.go`, `trash.go`, `recover.go` and `prune.go`, and committed the SLM quarantine, recovery, schema 038/039 and WebDAV upload work. Deployed to the VM at `e8738c5`: new PID 410294, `listening` line shows that commit, `/status.php` returns 200. Rollback binary: `ncclone-vm.prev-<time>` in `/home/vboxuser/ncclone-vm/`.
- Tests at `e8738c5`: `go vet ./...` and `gofmt` clean; `go test -count=1 ./...` passes on SQLite (382) and on PostgreSQL 17 (389).
- Deployed SLM auto-recovery to the VM as `9043ac9+recovery-page` (rollback binary `ncclone-vm.prev-172115`). PostgreSQL 17 on the VM checked 100,001 candidates in 201 pages in 2.17 seconds in a read-only SQL loop. The old first page alone took 2.12 seconds. Both queries selected the same IDs. The measurement excludes filesystem checks and network round trips. Login returned HTTP 200. PostgreSQL averaged 3.3% of one core over six seconds after startup. Peak CPU during recovery remains unmeasured.

- Branch `devel/v1.0.0`, last merge #86. Latest release: 0.0.12 from `master`; Ansible pins that image. Releases are published only by the Release workflow.
- All work up to #86 is committed, including mirrors, per-user mounts, the versions and info dialogs and the Performance tab. The schema is at migration 037.
- SLM capabilities and Project 10 release gates are documented in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md). Power-loss injection and broader provider evidence remain open. Source retirement and reverse cutover have no production caller, only tests.

## Open work

### Tier bugs found on 2026-12-22 (fixed)
All seven are fixed and have tests. The schema did not change. Not checked: Cubbit, an outage of an S3 source during a move, a killed process, and the admin page in a browser.

1. A drain to the source ignored users. It now copies to a staging folder and then puts each file in place under the storage lock (`files.RestoreTiered`). A file that a user changed, renamed, copied or deleted during the copy keeps that change. Trade-off: writes to that storage wait while one file is put in place, which on S3 is a copy inside the bucket.
2. A failed copy left damaged bytes that no retry replaced. `copyVerified` now removes them, and nothing unverified reaches the path of a file.
3. A drain that stopped while it deleted the old object never finished, and stopped every tier policy. It now deletes that object on the next pass, or becomes "blocked" with the reason. A quarantined object blocks the drain at its end. A blocked drain or migration no longer stops the other policies.
4. A source migration brought back files that were deleted or renamed between its two copies. Each pass now also removes from its private copy what is gone from the source.
5. An edit of the policy stopped a drain or migration for good. Retry now accepts every edit that keeps the route. After an edit of the route, a new start takes the place of the blocked one, and the admin page shows the button for it. Limit: what a replaced migration had copied stays on its old target, under `.ncc/source-migrations/`.
6. Files got a new date and ETag after a drain or migration to S3. The index now records the new storage time and keeps the date and ETag. Limit: a server stop between the S3 rename and its record gives that one file a new date and ETag.
7. A policy that had a drain or migration can be purged again, except while one is running.

Found in the same review, still open and without a test in the repository:
- Purging a policy turns "keep for good" into 30 days for its unused tier objects (`tier.go:339`).
- Tier data of one policy blocks edits of another policy with the same destination (`destinations.go:217`).
- A drain moves one object per one-minute pass. A blocked drain still accepts new files (`isDraining`).
- A source migration lists the whole source and destination while it holds the storage lock. It copies only what changed since the pass before the lock (2026-12-26).
- With two whole-storage tier policies, the progress poll of a source migration updates the error and buttons of the first policy only (`admin.js:133`).
- With fsync on, `storage.Local` flushes a file and then its folder after the rename, but SQLite runs with `synchronous(NORMAL)`. After a power failure within seconds of a move, its record can be missing while the other copy is already deleted. Uploads have the same gap. Found by reading, not tested.
- `tier_layout.go:59` and `:86` do not check `rows.Err()`.

### Audit of 2026-12-18 (A1 to A12 fixed)
Details, fixes and consequences are in `docs/audit.md`, which stays uncommitted until the security findings are fixed (the repository is public). `docs/audit.md` now lists only the open item 14 (folder listing queries). Completed items were removed from it. A8 was checked in code this round: the rescan re-stats each missing row under the lock (`files.go` ~line 780).

- WebDAV lock table (`internal/vfs/davlocks.go`) scans every lock on each write. Fine for the expected load (tens of users). Not indexed; decision pending.

Reproduced with throwaway tests:
- A1. Fixed: `files.checkDisk` refuses a local storage that looks unmounted, see Decisions.
- A2. Fixed: `files.Recover` keeps a newer file at the source or destination of an interrupted move or copy, see Decisions.
- A3. Fixed: deletes and restores finish after a client disconnects, and `files.Recover` repairs the interrupted ones, see Decisions.
- A4. Fixed: a chunk PUT reserves its own length of the staging cap. Quota is checked only by the closing MOVE, against the real target, so an upload over quota is refused after its chunks were sent.

From reading the code:
- A5. Fixed: S3 `Stat` and `List` report the backend's `LastModified`, the only time a listing on AWS returns. The client's time stays in `mtime`.
- A6. Fixed: mirror objects move outside database transactions, see Decisions.
- A7. Fixed: a move inside one storage that replaces nothing is a rename (`renameInStorage` in `internal/files/lifecycle.go`). A move that overwrites, or crosses a disk mounted inside the storage, still copies.
- A8. Fixed: a rescan checks the disk again under the storage lock before it removes a row.
- A9. Fixed: a failed mirror job no longer ends the drain; its destination is skipped for the rest of that drain.
- A10. Fixed: a reused username gets a new home folder `home/<name>-xxxxxxxx`, see Decisions.
- A11. Fixed: `HashLegacyLinkTokens` runs at every start, converting clear link tokens; idempotent.
- A12. Fixed: `internal/ocs` has tests for the envelope, routes, date parsing and status mapping.
- P1. Fixed: parallel uploads and copies can no longer pass the quota together (`holdWrite`, `quotaMu`); test `TestParallelUploadsCannotPassQuota`.
- P2. Fixed: a group folder quota read error refuses the write instead of allowing it unlimited.
- P3. Fixed: folder rescan is one pass over the listing (was O(n²) per folder).
- P4. Fixed: upload staging totals are walked at most once a minute or after an upload ends. A retried chunk is counted again until the next walk (at most a minute); this only refuses early.
- P5. Fixed: the account password page takes the per-address sign-in lock.
- P6. Fixed: the login throttle, link-guess throttle and Login Flow start limit refuse when their counters cannot be read (a store outage now blocks these, as Basic sign-in already did). Trade-off accepted by the owner.

### Older backlog (carried forward; needs revalidation)
- 6. Fixed: `vfs.children` builds ordinary child nodes from the already listed entries, avoiding one DB lookup per file. Mount/share roots still use full path resolution; listings with added roots still sort.
- 8. Fixed: guesses at one link are serialised, so parallel requests cannot all pass the count.
- 9. OCS `sharees` gives partial user matches without a rate limit; the web form lists all names since 2026-12-23, so a limit here would hide nothing.
- 10. Fixed (2026-12-25): `EmptyTrash` goes on past a failing item and no longer runs on the request context.
- 11. Fixed (2026-12-26): `files.Put` succeeds when the `slm.mirror_storages` copy cannot be queued, logs the error and queues it again in the background; a restart loses the pending list.
- 12. An SLM copy batch (64 jobs) can outlast its 10-minute lease.
- 13. Fixed (2026-12-26): each password link has its own `ncc_link` cookie path.
- 14. Fixed (2026-12-26): a thumbnail build has its own context with a limit of 2 minutes.
- 15. Fixed on `feature/server-logging`. Routine mirror jobs log at DEBUG. When filtered, they skip the source-path query. Retries with an error log at WARN.
- 16. `Browse` loads all children of a folder before paging.
- Log a warning before the zip abort. Mirror replicas too large for the read cache are read in full on every request only on a local disk at normal speed (since 2026-12-26, see Decisions).

### Decide or verify before internet exposure
- Security review, `govulncheck` (Go 1.27.5: no known vulnerability) and a secrets scan ran on the uncommitted tree on 2026-12-23. Repeat them before a release.
- S3 keys (`storages.config`) and OIDC client secrets (`oidc_providers`) are stored unencrypted.
- When the counter store is down, account-password login returns 503, but current-password checks, public-link throttling and login-flow starts run without limits. Decide whether to block those too.
- Behind a proxy with a plain `http://` base URL, `trusted_proxies` is not enforced and all clients share one throttle address.
- 300 failures per 15 minutes lock an account from every address, so anyone can lock a victim out. 2FA or a captcha would lift that.

### Not verified
- Browser: most UI added since 2026-12-17 (versions and info dialogs, pager, mount forms, mirror trash settings, Performance tab, policy JSON popup, rescan status), the admin SSO tab in the light theme, keyboard use of admin, narrow screens.
- S3: per-user prefixes and mirror trash on a real bucket. `TestS3Live` passed against iDrive e2 and Cubbit; mirror trash live coverage passed against Cubbit.
- OIDC against a real provider; no provider-initiated logout. Redis with TLS or a cluster.
- Desktop client with large chunked uploads, versions and trash restore, shares, S3 and mount folders, and many renames. `TestDesktopSync` passed with client 4.0.6.
- Power-loss fault injection. The cause of cancelled sign-ins on the VM on 2026-12-18 (failed checks now log cause and time).
- Repeat the 100,000-file VM mirror run after the enqueue and worker changes. The 2026-12-17 three-destination run stalled; see the staged procedure in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md#vm-mirror-stress-run-with-100000-existing-files).

## Decisions

- Mirror check (2026-12-19): one hourly pass reads back each verified replica at most once per `slm.recheck_after` (default 24h on local storages, 365 days elsewhere), up to 2000 per pass, the longest unchecked first (`slm.check_interval`, default 1h). A replica written by a job counts as checked at its write. Files opened through vfs are checked on open (`openVerifiedReplica`); source files are not re-hashed on open.
- Repairs of quarantined copies run once per check pass, not in the worker loop. Admin tab "Quarantine" lists bad copies with reason and good copies left; actions: requeue repairs, discard copy (state `discarded`, bytes kept). Restoring a source from a mirror is not built: it overwrites the main disk and needs a separate yes.
- Browser sessions are checked in the `sessions` table only (14-day age check); the `kv` session entry is gone.
- 2026-12-26, owner: a mirror copy that cannot be queued after a saved upload does not fail the upload. It is logged and retried, because an error made the client upload again and add a version.
- 2026-12-26, owner: a mirror copy too large for the read cache that passed a full check is trusted for 10 minutes (not extended by use) while its size and date stay, if it is not on a local disk or the check read slower than 50 MB/s. A local disk at normal speed is checked on every request. Risk: damage within that time that leaves size and date unchanged is served. The list is in memory (`internal/files/replicatrust.go`). The measured time includes hashing, so a slow or busy machine can count a healthy local disk as slow.
- Still open, needs owner yes: config `slm.grace_days` does nothing; the policy field "Idle days before tiering" is used by tier policies only.

- Share recipients (2026-12-23, owner): every signed-in user can list all active usernames, display names and groups in the share form. This replaces the exact-name search and its limit of 30 per minute.
- Mirror and tier on one mount (2026-12-23, owner): refuse it for the same source. The rule is about mounts, because two mounts can share a disk. Not built yet.
- Shares (2026-12-23): a share stands only while its item is in the sharer's own home. When the item moves into a group folder, a mount or another user's home, the share and its links stop, and they work again when the item is back. One user can have 500 shares with users and groups (`maxShares`), because every request of a recipient resolves all shares they received; links do not count.
- Trash (2026-12-23): what a share recipient deletes is also in the trash of the folder's owner. The recipient can restore their own deletions while they may still delete there, but only the owner can delete them for good; "Empty trash" of the recipient leaves them. They stay with the owner when the recipient's account is deleted. When a recipient moves an item out of the share, they get a copy and the original goes to the owner's trash with its older versions. Only the owner can delete older versions of a shared file. A recipient cannot replace a folder in a share, or a file with a folder: that would erase the old item. Replacing a file with a file keeps the old one as a version.
- Older versions (2026-12-23) need edit rights to list or open, because they can hold what the owner removed before sharing the file. Read-only members of mounts and group folders therefore have no version history. The file list shows "Versions" greyed out with the reason.
- HSTS (2026-12-23): with an https `base_url` every response carries `Strict-Transport-Security: max-age=31536000`, without subdomains. Browsers that saw it refuse plain http for that host name, on every port, for a year.
- WebDAV `LOCK` (2026-12-23) needs update, create or delete rights on the item, also to refresh a lock.
- One address can start 200 single sign-ons in 15 minutes (`maxOIDCStarts`, 2026-12-23). Like the other limits, it refuses when its counter cannot be read.
- Trash and version pages (2026-12-23) show users only known reasons. Storage errors go to the log.
- A storage with mirror copies stays hidden from users (2026-12-23). "Break and keep mirrored files" on the mirror policy releases it. If quarantined or discarded copies remain after another kind of break, delete the mount and add the folder again.

- No lock in `files.Put`: `vfs` serializes writes to one path, and a transaction held during an upload exhausted the PostgreSQL connections.
- ETags stay random.
- `{username}` mounts share one storage; a reused username sees the old files. They cannot be SLM-only or sit directly under the filesystem root.
- Editing a mirror policy does not stop the job that was run: it keeps its old settings until the newer job is run (`slm/live.go`). Removed destinations stop at once.
- Mirror copies follow the source file ID. Copies of deleted files go to `<prefix>/.trash` for `trash_days` (default 30, -1 removes at once, 0 keeps). Nothing is trashed while a source root is empty or unreadable.
- New mirror jobs write `<prefix>/<mount | home/<user> | groups/<name>>/<path>`, staged in `.staging`, with replaced versions in `.versions`. Older flat copies keep their names. A hash layout was not chosen.
- Plan digests cover the policy settings. Only one mirror policy may own a file at one destination.
- Deleting a mirror policy needs a break first, or "delete with mirrors", or "keep files". Deleted policies stay listed until Purge.
- A local storage without `.ncc`, or with nothing in its root and in the subfolders of `.ncc`, is refused while the index or verified mirror copies name files on it. Only that storage fails, and each request checks it again. The admin accepts an emptied disk with `.ncc/accept-empty`, which is deleted on opening. The check runs only when a storage is opened. A bare mount point that already received files in an earlier boot is not detected.
- After a crash, `Recover` deletes the source of a saved move only if the index has no row at that path, and either names and sizes still match or everything left there is also at the destination with the same SHA-256. A source that was listed before the restart therefore stays as a visible duplicate. A destination that changed since a failed undo is kept, and the item that the transfer had set aside returns as `name (recovered <operation id>).ext`. Local sources are renamed into `.ncc/tmp` before they are deleted. On S3, where a rename copies and then deletes, a copy is deleted only when the other one is known to be complete (`settleHalfRename`, `settleTiered`, `sourceWhole`). If neither is, both stay and the operation is logged at every start.
- A delete or restore that cannot be recorded in the database is moved back on disk at once (`files.finishOrUndo`).
- `Recover` puts a deleted item whose index rows were dropped into the trash of the user who deleted it, with new IDs and dated at the repair. A newer file at the old path is kept. An interrupted restore gets its original rows back if names and sizes match and the newly listed rows have no shares or versions. Otherwise the new rows stay, and a file also keeps its old versions; a folder does not.
- `Recover` continues after a failed operation. One that lost both paths keeps its row and is logged at every start, because a wrong bucket looks the same.
- Mirror objects move under one process-wide lock (`slm.moveMu`), each recorded in its own short transaction. On S3 the order is copy, record, delete, so the database always names an object that exists; a crash before the delete leaves the old object on the mirror and nothing removes it. A failing destination does not stop the others.
- A new home folder for a reused username gets a random suffix. The owner must still agree to this user-visible change before it ships: the old `home/<name>` folder is not reachable by anyone new.
- Auto-recover restores files lost from the source, never files deleted or renamed in ncclone.
- The account-wide login ceiling and showing a link URL only once reverse earlier choices, on purpose.
- OIDC admin rights lapse 24 hours after the last OIDC login. Local admins are not affected.
- An https `base_url` with empty `trusted_proxies` refuses to start.
- With `database.driver: postgres`, startup refuses when `ncclone.db` exists and PostgreSQL has no schema.
- Sizes and quotas use 1024 units; `quota_gb` is GiB.
- CI does not build the Docker image. Run `scripts/test-docker.sh` before a release.

- Moves (2026-12-24): when a move copies files to a local disk, the server reads every copy back and compares its SHA-256 before the original is deleted. This takes longer. The read often comes from memory, so a write error of the disk itself can go unnoticed. A move to S3 is not read back, by decision of the owner: a write that reports no error is trusted, and only names and sizes are compared. The uploads send no checksum.
- Replaced folders (2026-12-24) go to the trash of the user who replaces them and use space until the trash is emptied. In a background job nothing is at the destination while the copy runs.
- Mirror copies (2026-12-24): breaking or deleting a mirror keeps a copy when it is the last good one and the original is missing. The page shows how many are kept. A damaged original is not noticed, and a kept copy has to be restored by hand. Until then the record of the deleted mirror cannot be purged.
- Older binaries (2026-12-24) refuse a database with a newer schema. To go back, restore the database backup too.
- Dropped versions (2026-12-24): version files of a file that disappeared outside the server stay for 30 days, or for `version_days` if that is longer, and are listed in the table `dropped_versions`. With `version_days: 0` they stay for good. Files left behind before schema 49 are not found.
- Sign-in (2026-12-24) goes on without a group whose name is invalid, and logs a warning.

## Known gaps (by design or deferred)

- **Single node:** path locks, WebDAV locks, login attempt locks, quota reservations, jobs and rescan status live in memory. Chunk staging is on local disk.
- **Chunked upload:** assembly writes the file a second time, so peak disk is about twice the file.
- **WebDAV LOCK** on a missing name creates an empty file that stays after the lock expires.
- **Quota:** uploads during a copy can overshoot. Trash and versions are not counted.
- **Group folders and mounts:** deleting one keeps its files on disk. A mount path edit creates a new storage, so shares and trash of the old path stop working. A single-mount rescan runs inside the request; use the CLI for big buckets. No CLI `mount add`. Mount secrets cannot be edited in place.
- **Mirrors:** two names swapped at one path fail the job; `.staging` keeps leftovers of failed jobs; emptied folders stay; on S3 a rename is a copy plus a delete. Mirror health on the admin page can be one reload old.
- **S3 moves:** after a crash or an undo the moved files get a new date and ETag at the next listing, and so do items that were in the trash before #141 when they are restored. A same-size change by another program during the move goes unnoticed.
- **Failed S3 delete or restore:** if S3 stops answering while a folder goes to or comes from the trash, the operation is finished at the next start. A listing before that drops the versions and shares of the files that are already deleted at the old path. No file is lost.
- **S3 jobs:** a mirror or tier job that resumes an upload the bucket has dropped fails at every retry (`copyMultipart` in `internal/slm/worker.go`). From reading the code, not tested.
- **`db migrate-sqlite`** does not check the schema version of its source.
- **Hashes:** files added outside ncclone, copied on the server or stored before migration 033 have no SHA-256 until rewritten or scanned with `ncclone scan`.
- **Shares** created before migration 005 are not capped to their parent's expiry. "Your shares" lists a share that stopped because its item left the sharer's home, without a mark.
- **Activity and notifications:** no events for expiry edits, rescans or outside changes; notifications cover shares only, no email or push.
- **Jobs:** forgotten at restart. **Zip:** 10000 entries and 8 GiB per request. **Thumbnails:** no cache size cap; no WebP, HEIC or SVG. **Favorites:** not exposed over DAV.
- **Telemetry:** no Prometheus pull endpoint, log export or gRPC. CPU and memory are not exported.
- `grep -rn "shortcut:"` lists the other known limits in the code.

## How to verify

```
go build ./... && go vet ./... && go test -count=1 ./...
# PostgreSQL (disposable container, no host mounts):
docker run -d --rm --name ncc-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ncc -p 55432:5432 postgres:17-alpine
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 -timeout 40m ./...
```
- `-race` needs gcc, which the dev box lacks; CI runs it on Linux. `-short` skips the mirror stress tests.
- On a busy machine, `TestPathLocksOnlyBlockRelatedFiles` (200 ms limit) and `TestServerCommands` (20 s limit) can fail under `-race`. Repeat them alone before looking for a bug.
- `cmd/ncclone/e2e_test.go` drives the HTTP stack like the desktop client. Set `NCCLONE_NEXTCLOUDCMD=nextcloudcmd` for `TestDesktopSync`.
- Live S3 tests need `NCCLONE_TEST_S3`. `TestWorkerDiskExhaustionLeavesJobRetryable` and the "target full" cases of `TestTierMovesSurviveFaults` need `NCCLONE_TEST_DISK_DIR` on a small disposable filesystem, never the host.
- `tierStops` in `tier_faults_test.go` sets how many steps of a tier move get a server stop; a run of every step takes about five minutes.

## Environments

- **VM** `vboxuser@192.168.98.163`, port 18080, files in `/home/vboxuser/ncclone-vm/`, config `/home/vboxuser/browser-manual.yaml`, log `/tmp/ncclone-vm.log`. `slm.time_scale: 288` makes one policy day five minutes. The startup log line shows the running version and commit.
- "Deploy to VM" means: build `./cmd/ncclone`, upload the binary, stop the old process, replace it, run `server start` with that config, then check the PID and the `listening` log line.
- The VM database is PostgreSQL 17 in the container `ncc-pg` (volume `ncc-pg-data`, port 5432). The password is in `/home/vboxuser/.ncc-pg-pass` and the config. The old SQLite file is kept as `ncclone.db.migrated-20261217-185039`.
- Dashboard: https://grafana.bartsch.red/d/gofileserver, from the Ansible role `grafana-config`. `service.instance.id` is `endor` or `vbox-ncclone`; set it on any other instance. Traces are sampled at 10%.
- On a VM, copy only source and test files, and close every browser WebDriver session in `finally`.

## Package map
| Package | Owns |
|---|---|
| `config` | YAML config |
| `db` | SQLite/PostgreSQL via `otelsql`; `?` rebound to `$n`; migrations `schema/{sqlite,postgres}/NNN_*.sql`; SQLite to PostgreSQL copy |
| `kv` | TTL store (sessions, login flow, throttling), DB-backed or Redis |
| `storage` | Backends: `Local` (`os.Root`), `S3` (minio-go) |
| `files` | filecache, ETags, folder sizes, reconcile, transfers (`lifecycle.go`), versions (`versions.go`), trash and restore (`trash.go`), `file_operations` journal (`operation.go`), prune (`prune.go`), recover (`recover.go`), scan |
| `slm` | mirror and tier policies, plans, job queue, worker, replica checks, recovery, manifests |
| `users` | accounts, passwords, app passwords, groups, OIDC provisioning |
| `auth` | Basic, app password and session sign-in, throttling, same-origin check |
| `vfs` | **Authorization layer.** All user-facing file operations go through it: shares, mounts, group folders, locks, reservations, activity, favorites |
| `dav` | WebDAV, chunked upload v2, LOCK/UNLOCK, trashbin, versions |
| `ocs` | status, capabilities, user, shares, sharees, app-password revoke |
| `web` | Browser UI, admin, SLM admin, jobs, thumbnails, OIDC login |
| `telemetry` | OTLP traces and metrics, from the config file or `OTEL_*` |

## Roadmap

- **R1. Import from a remote ownCloud/Nextcloud** (not started): walk the remote WebDAV with PROPFIND depth 1 and write through `vfs.Put` with the remote mtime. Resumable through `migrations` and `migration_items` tables, with a dry run. Read-only on the remote, credentials not stored, quota respected. Not in v1: shares, comments, tags, favorites, calendars, contacts, remote trash and versions. Test end to end against a second instance, including an interrupted run.
- **R2. SLM:** implementation and Project 10 gates are complete; production evidence gaps are listed above and in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md).
- Later: persistent jobs, parallel S3 copies, worker settings, job metrics.

## Conventions
- Mounts marked SLM-only are hidden from non-admins, and search skips them for everyone; SLM mirror policies can target only those.
- Paths are slash-separated and relative, `""` is the root. `.ncc/` is reserved in each storage for tmp, versions and trash.
- Every write gives the item and all its ancestors new ETags (`files.bump`).
- Known limits are marked `// shortcut: <limit>, <when to upgrade>`.
- Download paths use `dav.SafeDownload`. Do not bypass it.
- Use the one shared `vfs.Service`; its path locks work only as a singleton.
- Form POST handlers redirect back to their page; JSON is for API requests.
- Write files with LF line endings.
- Update this file after every finished item, decision and discovered gap.
