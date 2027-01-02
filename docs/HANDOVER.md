# Handover — ncclone

2026-12-23 — Added the [FUSE and Samba proposal](FUSE-SAMBA.md). The [Windows drive options](FUSE-SAMBA.md#remote-windows-drives) compare Samba over QUIC with WinFsp over WebDAV and outline a possible client API. Native mounts remain deferred. Neither remote path nor tier migration through a mount has been tested.

Read this first. Then read `docs/DESIGN.md` (architecture) and `README.md` (how to run).
Last updated: 2026-12-23. The long change log through 2026-12-19 is in git: `git show 136e455:docs/HANDOVER.md`.

- 2027-01-02: a mirror copy that is not at its old name when it should move to `.trash/` no longer stays in "waiting to move to .trash/" for ever. The move was marked done without updating the record, so it was queued again on every pass. The record now takes the `.trash/` name when the object is there, and is dropped with a warning when the object is gone (kept when the whole destination is empty). Why an object can be gone is not known. No database or configuration change. Test: `TestTrashMoveObjectNotAtOldName`.
- 2027-01-02: a mirror policy no longer counts files in the trash as unprotected. A deleted file stays in the file list under the trash until the trash is emptied, while its mirror copy moves to the mirror's `.trash/`, so the policy showed `unprotected`. The status now leaves the trash out and says nothing about whether files there have a copy. No database or configuration change. Test: `TestMirrorHealthLeavesOutTrash`.
- 2026-12-29: the Nextcloud apps can stream: `POST /ocs/v2.php/apps/dav/api/v1/direct` gives a link (`/remote.php/direct/<token>`) that needs no sign-in, reads one file for 8 hours while its maker still can, supports ranges, and is hidden in this server's log (a reverse proxy may log it). Not yet confirmed with the phone. Test: `TestDirectLink`.
- 2026-12-29: the Nextcloud apps get thumbnails: `GET /index.php/core/preview?fileId=&x=&y=` (96, 256 or 512 px) and `nc:has-preview`. png, jpg and gif up to 20 MB. Folders an app already listed may need a new listing. Not yet confirmed with the phone. Test: `TestAppPreview`.
- 2026-12-29: `GET /index.php/204` answers 204 (was 404). The Android app sent no uploads or deletes. Not yet confirmed with the phone. Test: the end-to-end flow.
- 2026-12-29: `HEAD` on a WebDAV folder answers 200 (was 405). The Android app got the 405 right after sign-in, started the sign-in again and waited for ever. Not yet confirmed with the phone. Test: the end-to-end flow.
- 2026-12-29: `/remote.php/dav` without the slash is served instead of redirected (307). The Android app stopped at the redirect when adding the account. Not yet confirmed with the phone. Test: `TestDAVRootWithoutSlashAsksForLogin`.
- 2026-12-29: long file names on the Activity page wrap instead of being cut off. Not checked in a browser.
- 2026-12-29: mirror jobs no longer fail for ever with `405 Method Not Allowed` when the S3 bucket has had versioning and a deleted key is not flagged as a delete marker: `statObject` then asks the listing. Cause not confirmed against the real service. Test: `TestS3DeleteMarker405`.
- 2026-12-21: Recovery of an interrupted same-storage rename checks the destination tree when the source has disappeared before the database commit. It keeps the original IDs and skips source deletion during cleanup so a replacement created during recovery survives. Regression: `TestRecoverFinishesInterruptedInStorageRename`.

## Current state

- Account → Profile links a new OIDC login after password confirmation and verification in the same browser session. Only an admin can [merge a duplicate](../README.md#link-a-login-to-an-existing-account). The destination gets fresh file IDs, and the disabled source holds the recovery copy. No schema migration. Released in 1.0.32, not deployed, not checked in a browser.

- Audit of 2027-01-02, all five fixed: traces no longer carry the path (public and direct link secrets were in `url.path`; older traces in Tempo still hold them); a linked login can be unlinked by its owner or an admin when the account has a password, and deleting a provider unlinks those accounts (SSO-only accounts keep the link); thumbnail builds keep their read slot until they finish; the account merge is a background job with progress, after a quota check; the stale `docs/CLAUDE-HANDOFF.md` is removed. A restart forgets a running merge.

- Second audit of 2027-01-02, released in 1.0.32, not deployed: a waiting `trash-purge` job deleted the mirror copy of a file restored meanwhile (data loss, in production since the job-based purge of #194); it now checks that the source is still gone, and finished trash jobs can be queued again. The worker keeps its claim cache between rounds (`expire` ran every second) and waits longer after a slow round that found nothing. Not checked whether production lost copies this way.

- Admin → Single sign-on now shows a copyable redirect URL for each provider and keeps optional claim mappings under a disclosure. The [Authentik setup guide](../README.md#single-sign-on-with-authentik) covers the authorization code grant, redirect URI, group claims and token exchange errors.

- 2027-01-02, released as 1.0.30 and deployed to production the same day: the advertised Nextcloud version is 35.0.4 (was 30.0.0, and the Nextcloud mobile app asked to upgrade the server). `nextcloud_version` or `KALIUMSTORAGE_NEXTCLOUD_VERSION` overrides it. Not yet tested with a real Nextcloud client: do that before publishing.
- 2027-01-02, released as 1.0.30 and deployed to production the same day: 1.0 has the 1.1 colours (follows the system light or dark setting; no theme picker), the file page toolbar sits under its heading and row actions wrap, and a long original path wraps in Trash, Search and Favorites instead of pushing the actions off screen. Checked in headless Chromium: file list and Trash. Search and Favorites were not rendered.
- 2027-01-02: released as 1.0.29 and deployed to production (#227); the repository is now `kaliumsoft/kaliumstorage`. The rename is not ported to `devel/v1.1.0`. Website screenshots still show the old name.
- 2026-12-31: the internal storage folder `.ncc` is renamed to `.kaliumstorage`. `server start` migrates under the exclusive data-folder lock before recovery, scan or janitor: it checks every storage, copies S3 objects (verified by name and size), renames local folders, rewrites all path columns and `file_operations.details` in one transaction with row counts per table, then deletes the old S3 objects. `meta.internal_folder` records the progress (`cleanup`, `done`), so an interrupted run resumes. `upgrade -dry-run` previews it; other commands are refused until it is done. Removed S3 storages without keys keep their rows. All of it is in `internal/legacy`, `internal/storage/legacy.go` and `cmd/kaliumstorage/legacy.go`, marked `legacy name, removed in 1.1`; the call sites are the marked lines in `main.go`, `usercmd.go` and `slmcmd.go`. Tested with MinIO and PostgreSQL 17; not tested with real AWS, a real object over 5 GiB, or on Windows. Tests: `TestMigrate`, `TestInterruptedMigrationResumes`, `TestRefusals`, `TestManyObjects`, `TestCommandsWaitForTheStorageRename`.
- 2026-12-28, not released, not deployed: follow-up audit fixes. Trash restoration through a share now requires the original path to remain inside a current share with delete rights; an unrelated share on the same storage no longer suffices. Trash and version restores use the existing quota reservations, including the bytes replaced by a version restore; the browser version API reports quota failures as HTTP 507. Integrity scans preserve recorded SHA-256 values through reconciliation, so changed size or modification time cannot hide a mismatch. Ordinary rescans still accept outside edits. No schema or configuration change. Regression tests cover revoked shares, file/folder/version restore quotas and reservations, the HTTP response, and repeated whole-storage and single-file integrity scans. A deleted file that is restored and deleted again now moves its mirror copy to `.trash/` again (test `TestTrashMoveReDelete`).

- 2026-12-28, not released, not deployed: audit fixes. A public link to a folder no longer renders every item: the link page lists 200 per page like the home page, with a pager that keeps the folder path, so a link to a large folder cannot exhaust the server. A failed overwrite no longer leaves a version row that copies the current file (the old bytes are restored and the row this attempt made is removed; the row stays when the restore itself fails). Removed a dead quota branch in `vfs.spoolLimit` and the `maxInt` helper that duplicated the stdlib `max`. Note: the comment in migration `008_sessions_favorites.sql` is out of date — sessions are validated through the `sessions` table, not the kv store; the migration file itself is not edited. Test: `TestLinkFolderIsPaged`. No test for the version cleanup: forcing a failed database transaction needs a fault injection the codebase does not have, and the fix reuses the existing `removeVersion`.
- 2026-12-28, not released, not deployed (1.1 has the same change): deleting a folder from its row on the web page works again. It always failed with "An item with this name already exists, or this item changed", because the listing gave the folder's own ETag and the delete compared it with a hashed one. `statWithRoots` now hashes a folder's ETag only when a mount or share lies below it. Some folder ETags change once after the update, so sync clients may list those folders again. Test: `TestListedFolderETagAllowsDelete`.
- 2026-12-28, not released, not deployed (1.1 has the same change): pausing or removing a mirror while a copy was being put at its final name on an object store could delete other objects. The copy was taken back with `Remove`, which on S3 also deletes everything below the name, for example the old copies of a folder `a/b/` that was replaced by a file `a/b`. It now deletes only its own object (`storage.ObjectRemover`). Tests: `TestPauseDuringPublishRemovesOnlyItsObject`, `TestS3RemoveObjectIsNotRecursive`.
- 2026-12-28, not released, not deployed (1.1 has the same change): mirror copies of files over 156.25 GiB no longer fail at part 10,001. Parts stay 16 MiB up to that size and grow above it (`partSizeFor`); each upload slot holds one part in memory, 105 MiB for a 1 TiB file. An upload begun with parts that are too small is aborted and started again. Not tested with a real file of that size. Tests: `TestPartSizeFitsPartLimit`, `TestMultipartRestartsUploadWithTooSmallParts`.
- 2026-12-27, not released, not deployed (1.1 gets the same change): creating, simulating and approving a storage lifecycle job takes much less memory. All of them loaded the whole file list first, even for a policy on one folder, encoded the list of decisions up to three times, and queuing decoded it all at once. The files are now streamed (`slm.PolicyEntries`, shared by the web page and the command line; SQL narrows by storage and path prefix), only the decisions of matching files are kept, the digest is hashed one decision at a time, and queuing decodes one batch of the stored summary at a time. Digest and summary are byte for byte as before, so existing jobs can still be approved. Files of removed storages are now left out by the web page too, as the command line did; a tier job made by the web page before this change that included such files must be run again (it could not be queued anyway). SQLite, 300,000 files, mirror of all of them, peak resident memory of a test process (58 MB when idle): create 509 MB before, 308 MB after (3.7 s, 2.9 s); approve 463 MB before, 270 MB after (2.7 s, 2.4 s). A policy on a folder of 200 of those files: 311 MB before, 63 MB after (0.6 s, 0.16 s). Queuing 300,000 jobs did not finish on SQLite, before or after (10,000 jobs: 69 s both), so its peak was only watched for the first 60 s. PostgreSQL not measured. No database or configuration change. Tests: `TestPlanDigestAndSummaryAreThoseOfTheWholeList`, `TestPolicyEntriesAgreeWithMatches`, `TestPlanFiltersStorages`, `TestPlanNeedsOneConnection`, `TestEnqueueDamagedSummaryQueuesNothing`, `TestSLMSimulateJobSavesNothing`.
- 2026-12-27, not released (1.1 gets the same change): mirror copies to object stores finish at the same time. The last step of a copy (`publish`: server-side copy to the final name, check, record, delete the staged object, about 0.37 s on real S3) ran under one global lock, so 8 upload slots finished one file after another. `moveMu` is now a read/write lock: a new file at an empty name, and a file that is already there and is only recorded, share it and reserve their name (`reserve`; names below one another conflict because Remove is recursive). Replacing an older version, keeping an unknown file, renames and purges still run alone. S3 `Copy` asks for the size once, not twice. Real S3, 100 files of 0.6 MB, 8 slots: 193 before, 606 files per minute after. No database or configuration change. Tests: `TestParallelPublishesTogether`, `TestParallelAdoptsTogether`, `TestParallelReserve`, `TestParallelPublishOneName`, `TestParallelReplacesAlone`, `TestParallelFollowAndPurgeWaitForPublish`, `TestParallelTakesBackSharedCopy`.
- 2026-12-27, not released (1.1 has the same change): the policy action "Retire" can no longer be chosen. It never did anything. The server also refuses it when a policy is saved by the page, the API or the command line. Old policies with this action stay in the list with the status "No effect" and can be deleted; their edit form has no preselected action. An old policy that was a mirror before it was edited to Retire still shows "Mirroring old settings", because its job keeps mirroring. A later definition is in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md#retire-not-available). No database change. Checked in a browser. Tests: `TestSLMAdminRefusesRetirePolicy`, `TestSLMAdminOldRetirePolicyHasNoEffectAndCanBeDeleted`.
- 2026-12-27, not released, not deployed (1.1 has the same change): with 270,000 waiting jobs on PostgreSQL, the parallel upload slots of the mirror worker ran empty while it claimed jobs. The newest approved revision of each policy is now read once per query, not once per waiting job; the worker orders the queue once per 1,000 jobs (was 100), so a newly queued higher priority job can wait that many jobs; obsolete jobs are retired once a minute during a long drain (was every 5 seconds), so deleting a policy can wait that long. Pause and edit still apply at once. When a destination fails, the cached job ids are dropped, so no more of its jobs are tried in that drain. No database change. Test: `TestParallelFailingDestination`.
- 2026-12-27, not released, not deployed: Admin > Performance has a "Copy speed" graph (last 5 minutes, this process only), and "about X left" also uses the remaining copy bytes. `ncclone.slm.bytes` counts bytes as they are sent, including those sent again after an error, not once per finished file. "Run job" is disabled while the policy is paused (the approve API is unchanged). `ncclone.lock.wait` has bucket boundaries for seconds. No database change.
- 2026-12-27, not deployed: Admin > Storage lifecycle shows policy and job statuses that agree (a paused mirror no longer shows "Running" or "Finished"; "Obsolete" is "Replaced"; the buttons are "Pause policy" and "Resume policy"). "Remove job" now also refuses the job that a paused mirror resumes with. Pausing a tier policy only blocks new jobs; its queued copies continue.
- 2026-12-26: a change to documentation only (`docs/` and root Markdown files) no longer runs the tests in CI. The required `test` check still reports success. `scripts/docs-only.sh` decides; releases and manual runs always test.
- 2026-12-26, not released, not deployed: `ncclone -version` (or `--version`) prints the version, commit, build time (UTC), Go version and platform, without reading a configuration. Administrators see version, commit and build time at the foot of the web pages, as in 1.1. The Dockerfile and the release script set the build time.

### Parallel mirror uploads and lease renewal (not released, not deployed)

Three defects of the mirror worker. On a slow line, a batch of 64 copies outlived the 10 minute lease of its jobs: the same files were uploaded again and again, and nothing was recorded. A copy to an object store is now committed as soon as it is uploaded and verified; local copies keep the shared batch. The lease of every claimed job is renewed until the job ends, and a job whose lease another owner took is cancelled without removing that owner's object. Uploads to object stores run in parallel, `slm.parallel` (1 to 32, default 4) at once; each holds one 16 MiB part in memory. Two copies of one source file, or to one object name, never run together, and all other jobs run alone. In a versioned bucket, some S3 services answer HEAD of a deleted object with 405; with the delete-marker header this now counts as not found. There is no database change. Tests: `internal/slm/parallel_test.go`, `TestS3DeleteMarker405`, `TestSLMParallel`.

The final server-side copy on an object store still runs one at a time (`moveMu` in `publish`).

### Mirror copies are verified by ETag (released in 1.0.9, in production since 2026-12-26)

Mirror and tier jobs no longer download every object to verify it. The source is hashed with MD5 beside SHA-256, and the object's ETag (plain MD5, or the multipart form) proves the copy. If it does not match, the object is read back as before, because with KMS or customer keys an ETag proves nothing. On an object store, the object at the final name is now checked too after the server-side copy; a wrong one is removed and the job retries. The same applies before an existing file is reused. `slm_copies.method` is `etag-md5` when nothing was read back, else `sha256-readback`. Without `slm.recheck_after`, copies outside local storages are now read back every 365 days, not every 24 hours. `slm.recheck_after` now takes whole days (`30d`), durations as before, or `never`, as one value (`recheck_after: 30d`) or per storage kind (`recheck_after: {s3: 365d, local: 30d}`); an unknown kind stops startup. `never` stops only the full read-back. A bare number other than 0 is refused, as before. Restores still read a copy in full. There is no database change. Tests: `internal/slm/etag_test.go`, `TestRecheckFollowsStorageKind`, `TestSLMRecheckAfter`.

A matching ETag does not prove that the stored bytes stay intact; the re-check does that. On a bucket whose ETags prove nothing, the server-side copy is checked by size only. `S3.Copy` now copies up to 5 GiB in one request, which keeps the ETag provable (test: `TestS3CopyRequests`); larger objects are copied in parts and read back once.

### Warning when the mirror worker is off (released in 1.0.9, in production since 2026-12-26)

Mirror and tier jobs are processed only with `slm.worker: true`, which is off by default. While it is off, the storage lifecycle page in Admin says that policies can be saved and approved but nothing is copied, and shows the setting to add before a restart. Test: `TestSLMAdminWorkerOffWarning`.

### Source storage list in mirror policies (released in 1.0.7, in production since 2026-12-26)

The policy forms list the source storages by name and ID, as in 1.1, instead of asking for the ID. The edit form keeps the storage of a policy when it is no longer a source storage. Test: `TestSLMAdminSourceStorageList`.

### Stress test fixes taken from 1.1 (released in 1.0.6, in production since 2026-12-26)

A 4-hour stress test of 1.1 found four problems that 1.0 had too (#158 in 1.1). There is no database change.

- A refused database connection is no longer answered as a wrong password (503, not counted as a failed login). New PostgreSQL connections wait up to 5 seconds for a free slot.
- The trash page shows 200 items per page.
- A folder listing looks up mounts and shares twice instead of four times.
- The mirror follower pauses ten times as long as its last run took, at most a minute. The README says that mirrors are eventually consistent.

### Mirrors reuse and keep files at the target path (in 1.0.8)

A mirror copy of a file that no record names at its target path now looks at what is there. A file with the same size and SHA-256 is recorded as the verified copy and nothing is written; from then on it belongs to the mirror like any copy. A file with other content moves to `.versions/<path>.existing-<job id>` before the new copy takes its place; nothing records it, so nothing deletes it. On S3 a job waits with an error when such an object also has objects below its name. There is no database change. Tests: `internal/slm/reuse_test.go`.

A rename or move that the mirror follows keeps an unrecorded file at the new name the same way, as `.existing-r<copy id>`.

Not covered: the next job does not check a `.versions/<path>.<generation>` name before it moves an old version there.

### Mirror and tier mounts in Admin (in 1.0.8)

In Admin > Mounts, a mount marked for mirror and tier jobs only shows no "Visible to" or name fields, and the mounts list shows `SLM_Internal` as its "Visible to". The saved scope is kept for when it is unmarked; a marked mount saved with an empty user or group name gets "Everyone". Test: `TestSLMOnlyMountHidesScope`.

### Superseded copy jobs are a warning (not released, not deployed)

On the admin Performance tab, copy jobs that ended with "source superseded" are now a warning with a count. They are no longer in the failed count or under Latest errors. Job states and stored data do not change. Test: `TestPerformanceTabSupersededJobsAreAWarning`.

### Forget the keys of a removed S3 mount (in 1.0.8)

Unmounting keeps the storage row, but an S3 storage that nothing needs any more loses its access and secret key and gets the kind `removed`. The same happens to the old storage of a mount whose path was changed, and the hourly prune cleans leftovers of earlier versions. The keys stay while something still needs them, above all a mirror: a policy destination, mirror copies, an open copy job or multipart upload. They go on a later prune. A removed storage is not listed on the admin page, is not scanned, is no mirror source and cannot be chosen for a policy. A copy job still open for one of its files is made from a mirror copy, or else ends as "source superseded". Its trash is no longer listed and stays in the bucket, as do its old versions. There is no database schema change. Tests: `TestForgetS3Keys`, `TestSLMAdminUnusedStorages`, `TestRemovedStorageIsNoCandidate`, `TestRemovedStorageEndsOpenCopies`.

### Edit the credentials of an S3 mount (released in 1.0.7, in production since 2026-12-26)

Admin > Mounts has an "S3 credentials" form on each S3 mount. It shows `******` and the last 4 characters of each stored key (only `******` for keys under 12 characters). An empty field keeps its key. The new keys must read and list the bucket before they are saved, and write and delete a small object under `.ncc/`. A read-only mount skips the write test, unless it is a mirror or tier destination. A mount can no longer be both read-only and a mirror or tier destination: adding or saving one is refused, and existing ones keep working. Only this mount's storage changes: another mount of the same bucket, and the old storage of a mount whose path was changed, keep their keys. Tests: `TestUpdateS3Keys`, `TestMountKeysForm`.

### Data safety fixes taken from 1.1 (for 1.0.5, not released, not deployed)

Fixes from the 1.1 line are now in 1.0. The numbers are the pull requests of 1.1; fixes without a number have none yet. There is no database change.

- A save during a background move is kept (#122).
- A replaced folder goes to the trash (#123).
- A rescan stores a checksum only for a file that did not change meanwhile (#124).
- The server refuses to start on a newer database (#126).
- A missing S3 bucket is not an empty folder (#127).
- A file that was replaced by a folder is indexed, and the reverse (#128).
- A sign-in service has a time limit of 10 seconds (#129).
- An invalid group name does not stop a sign-in (#130).
- The admin user form checks the password and the groups before it saves anything (#131). A database failure between the writes can still leave a part saved.
- Deleting a mirror keeps the last good copy (#132).
- A listing during a move keeps the file history (#134).
- Received shares need a fixed number of queries (#135).
- An S3 rename that stops halfway loses no file (#139).
- A move to a local disk compares the content before it deletes the original (#140). Moves take longer.
- A chunked upload to a local disk is stored without a temporary copy (#136). A chunk that is uploaded again during assembly fails the request and the old file stays. S3 targets keep the temporary copy.
- The cleanup of abandoned S3 uploads goes on when one cannot be aborted (#133). An upload that the bucket has already dropped counts as cleaned up.
- Files that move on S3 keep their dates, ETags and checksums (#141). This covers renames, moves to S3, the trash and restoring from it. After a crash or an undone move, and for items that were already in the trash, the files still get a new date.
- The admin user form and `ncclone user enable|disable` no longer store rights and groups from the sign-in service as local ones. Rights that were stored that way before stay until an administrator removes them.
- Auto-recover does not overwrite a file that was saved during the copy, keeps the date in the index, and looks up the parent folder again under the lock.
- An upload that is saved succeeds when its mirror copy cannot be queued. The error is logged and the copy is queued again by the background janitor. A restart loses the list of pending copies; the log names the files.
- A local disk syncs the folder after a rename. A failed sync after a rename is only logged.
- The mirror check reads the longest unchecked copies first, so that none is starved.
- A multipart upload that S3 no longer knows starts again. Part records are deleted together with the upload record.
- The staging sweep also removes old plain files.
- A finished background job does not reload the page during an upload or another operation. The filter is disabled meanwhile.
- Emptying the trash goes on after an item fails and after the browser is gone.
- The delete dialog says that items go to the trash.
- Items can be selected while files are being copied into the open folder.
- Each password link has its own cookie, so unlocking a second link does not lock the first.
- A thumbnail build goes on when the first visitor leaves. It ends after 2 minutes.
- A mirror copy that serves a file in place of the main copy is no longer read in full on every request when it is too large for the read cache and checking is expensive, see Decisions. The database connection is also no longer held while a copy is checked.

The user form, the delete dialog, the filter, an upload during a background job and two password links were checked in headless Chromium on 2026-12-26, the first three also at phone width.

What an administrator notices:

- After a database upgrade, the older program refuses to start. To go back, you need the backup from before the upgrade (#126).
- Opening a file that really is missing in S3 costs two extra requests (#127).
- A user can sign in without a group whose name is invalid. The log has a warning (#130).
- Moves, copies, the trash and restoring list the new folder on S3 once more (#141).
- The admin user form no longer ticks rights and groups given by the sign-in service.
- Deleting a mirror waits when a copy is the last good one (#132).

- 2026-12-24: A delete or restore whose rename fails on a local disk no longer leaves a journal row, because nothing has moved (S3 keeps the row, as before). A leftover row whose two paths are both missing is dropped with a warning, but only when `.ncc/trash` exists on the storage and neither the index nor the trash knows the file or either path. Else the row stays and the start still logs "lost both paths". Before, such a row was reported at every start for good.

- 2026-12-24: For release 1.0.1, users create app passwords on their account page (Account > App passwords). The admin page only lists and revokes them; `ncclone user apppassword` stays.

- 2026-12-23: The repository moved to `kaliumsoft/goFileServer`. Images from 1.0.0 on are published as `ghcr.io/kaliumsoft/gofileserver`. Images up to 0.0.13 stay under `ghcr.io/mbartsch/gofileserver`.

- 2026-12-23: Release 1.0.0 is prepared on `release/v1.0.0`. It has the access fixes from `devel/v1.1.0` without tier storage, and Go 1.27.5. The Release workflow releases the highest stable tag or the `tag` it is given, and attaches static Linux binaries for amd64 and arm64 (`scripts/build-release.sh`). The arm64 binary is only cross-compiled, never run.

- 2026-12-21: Updated the GitHub About description and verified 13 repository topics for `kaliumsoft/goFileServer`.

- 2026-12-21: Verification passed gofmt, vet, SQLite (393 passed) and PostgreSQL 17 (400 passed, 11 skipped). The initial disposable PostgreSQL instance hit its connection ceiling. The full rerun used 300 connections. Both containers were stopped.

- 2026-12-21: File PROPFIND requests at Depth 1 share eight slots (two before 1.0.4) through the end of response streaming. Waiting requests can cancel. There is no 100,000-child cutoff because a sync client needs the full listing. A single listing still retains all child metadata.

- 2026-12-21: Interrupted renames compare destination bytes with recorded SHA-256 values, including descendants. A mismatch keeps the journal for retry. Files without a digest still use the tree check. Normal renames do not read file contents.
- 2026-12-21: Upload spooling stops after one byte beyond a declared size even with unlimited quota. Unknown lengths still use the available quota.
- 2026-12-21: WebDAV locks survive a restart of the single server. Keep `data_dir/dav-locks.json` private because it holds lock tokens. Startup rejects an unreadable or malformed snapshot. If saving fails after a file move or deletion, the live locks follow the change but the snapshot can remain stale until the next successful save.

- `feature/server-logging` branches from `devel/v1.0.0`. Server logs default to INFO text on stderr. Configure format and level independently under `logging.console` and `logging.file`. A file path enables append mode. See [Server logging](../README.md#server-logging). Rotation is external. Merged as PR #116 (`f5ce444`) and deployed to the VM: PID 617526, `listening` line shows `f5ce444`, `/status.php` returns 200. Rollback binary: `ncclone-vm.prev-222034`.
- Logging verification on 2026-12-20 passed gofmt, vet, SQLite (386 passed, 17 skipped) and PostgreSQL 17 (393 passed, 11 skipped). Local HTTP checks covered mixed and single outputs, append, permissions, token privacy and startup errors. Production rotation and load remain unchecked.
- PR #115 (squash-merged as `e5d6a37`, branch commit `e8738c5`) split `internal/files/lifecycle.go` into `versions.go`, `operation.go`, `trash.go`, `recover.go` and `prune.go`, and committed the SLM quarantine, recovery, schema 038/039 and WebDAV upload work. Deployed to the VM at `e8738c5`: new PID 410294, `listening` line shows that commit, `/status.php` returns 200. Rollback binary: `ncclone-vm.prev-<time>` in `/home/vboxuser/ncclone-vm/`.
- Tests at `e8738c5`: `go vet ./...` and `gofmt` clean; `go test -count=1 ./...` passes on SQLite (382) and on PostgreSQL 17 (389).
- Deployed SLM auto-recovery to the VM as `9043ac9+recovery-page` (rollback binary `ncclone-vm.prev-172115`). PostgreSQL 17 on the VM checked 100,001 candidates in 201 pages in 2.17 seconds in a read-only SQL loop. The old first page alone took 2.12 seconds. Both queries selected the same IDs. The measurement excludes filesystem checks and network round trips. Login returned HTTP 200. PostgreSQL averaged 3.3% of one core over six seconds after startup. Peak CPU during recovery remains unmeasured.

- Branch `devel/v1.0.0`, last merge #86. Latest release: 0.0.12 from `master`; Ansible pins that image. Releases are published only by the Release workflow.
- All work up to #86 is committed, including mirrors, per-user mounts, the versions and info dialogs and the Performance tab. The schema is at migration 037.
- SLM capabilities and Project 10 release gates are documented in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md). Power-loss injection and broader provider evidence remain open. Source retirement and reverse cutover have no production caller, only tests, so "Retirement grace days" has no effect today.

## Open work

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
- A7. Fixed: a move inside one storage uses a rename unless it replaces an item or crosses a filesystem boundary.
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
- P6. Fixed: a counter store outage blocks sign-in, current-password checks, public-link guesses and Login Flow starts. See `TestThrottleFailsClosedWhenStoreDown` and `TestAccountPasswordFailsClosedWhenCountersUnreadable`. Trade-off accepted by the owner.

### Older backlog (carried forward; needs revalidation)
- 6. Fixed: `vfs.children` builds ordinary child nodes from the already listed entries, avoiding one DB lookup per file. Mount/share roots still use full path resolution; listings with added roots still sort.
- 8. Fixed: guesses at one link are serialised, so parallel requests cannot all pass the count.
- 9. Fixed: OCS and web recipient searches require exact usernames and share a limit of 30 per minute per user. A counter outage returns no matches. Group searches still allow partial names and return at most 25 matches.
- 10. Fixed (for 1.0.5): `EmptyTrash` goes on after a failing item and after the request is cancelled.
- 11. Fixed (for 1.0.5): `files.Put` succeeds when the `slm.mirror_storages` copy cannot be queued, logs the error and queues it again in the background; a restart loses the pending list.
- 12. Fixed (2026-12-27, `internal/slm/worker.go`): the lease of every claimed job is renewed until the job ends, so no batch outlives it.
- 13. Fixed (for 1.0.5): the `ncc_link` cookie has the path of its own link, so unlocking a second link keeps the first.
- 14. Fixed (for 1.0.5): a thumbnail build no longer ends when the first request disconnects; it has its own limit of 2 minutes.
- 15. Fixed on `feature/server-logging`. Routine mirror jobs log at DEBUG. When filtered, they skip the source-path query. Retries with an error log at WARN.
- 16. `Browse` loads all children of a folder before paging.
- Log a warning before the zip abort. Mirror replicas too large for the read cache are read in full on every request only on a local disk at normal speed (since 2026-12-26, see Decisions).

### Decide or verify before internet exposure
- Re-run a security review, `govulncheck` and a secrets scan.
- S3 keys (`storages.config`) and OIDC client secrets (`oidc_providers`) remain unencrypted by owner decision on 2026-12-21. Protect database access and backups accordingly.
- 300 failures per 15 minutes lock an account from every address, so anyone can lock a victim out. 2FA or a captcha would lift that.

### Not verified
- Browser: most UI added since 2026-12-17 (versions and info dialogs, pager, mount forms, mirror trash settings, Performance tab, policy JSON popup, rescan status), the admin SSO tab in the light theme, keyboard use of admin, narrow screens.
- S3: per-user prefixes and mirror trash on a real bucket. `TestS3Live` ran against iDrive e2 only.
- OIDC against a real provider; no provider-initiated logout. Redis with TLS or a cluster.
- Desktop client with large chunked uploads, versions and trash restore, shares, S3 and mount folders, and many renames. `TestDesktopSync` passed with client 4.0.6.
- Power-loss fault injection. The cause of cancelled sign-ins on the VM on 2026-12-18 (failed checks now log cause and time).
- Repeat the 100,000-file VM mirror run after the enqueue and worker changes. The 2026-12-17 three-destination run stalled; see the staged procedure in [STORAGE-LIFECYCLE.md](STORAGE-LIFECYCLE.md#vm-mirror-stress-run-with-100000-existing-files).

## Decisions

- Mirror check (2026-12-19): one hourly pass reads back each verified replica at most once per `slm.recheck_after` (default 24h), up to 2000 per pass (`slm.check_interval`, default 1h), the longest unchecked first. Copies that cannot be read stay first in line, so 2000 of them on an unreachable mirror stop the check of the others. A replica written by a job counts as checked at its write. Files opened through vfs are checked on open (`openVerifiedReplica`); source files are not re-hashed on open.
- Repairs of quarantined copies run once per check pass, not in the worker loop. Admin tab "Quarantine" lists bad copies with reason and good copies left; actions: requeue repairs, discard copy (state `discarded`, bytes kept). Restoring a source from a mirror is not built: it overwrites the main disk and needs a separate yes.
- Browser sessions are checked in the `sessions` table only (14-day age check); the `kv` session entry is gone.
- 2026-12-26, owner: a mirror copy that cannot be queued after a saved upload does not fail the upload. It is logged and retried, because an error made the client upload again and add a version.
- 2026-12-26, owner: a mirror copy too large for the read cache that passed a full check is trusted for 10 minutes (not extended by use) while its size and date stay, if it is not on a local disk or the check read slower than 50 MB/s. A local disk at normal speed is checked on every request. Risk: damage within that time that leaves size and date unchanged is served. The list is in memory (`internal/files/replicatrust.go`). The measured time includes hashing, so a slow or busy machine can count a healthy local disk as slow.
- Still open, needs owner yes: config `slm.grace_days` and the "Retirement grace days" field do nothing today (source retirement deleted).

- No lock in `files.Put`: `vfs` serializes writes to one path, and a transaction held during an upload exhausted the PostgreSQL connections.
- ETags stay random.
- `{username}` mounts share one storage; a reused username sees the old files. They cannot be SLM-only or sit directly under the filesystem root.
- Editing a mirror policy does not stop the job that was run: it keeps its old settings until the newer job is run (`slm/live.go`). Removed destinations stop at once.
- Mirror copies follow the source file ID. Copies of deleted files go to `<prefix>/.trash` for `trash_days` (default 30, -1 removes at once, 0 keeps). Nothing is trashed while a source root is empty or unreadable.
- New mirror jobs write `<prefix>/<mount | home/<user> | groups/<name>>/<path>`, staged in `.staging`, with replaced versions in `.versions`. Older flat copies keep their names. A hash layout was not chosen.
- Plan digests cover the policy settings. Only one mirror policy may own a file at one destination.
- Deleting a mirror policy needs a break first, or "delete with mirrors", or "keep files". Deleted policies stay listed until Purge.
- A local storage without `.kaliumstorage`, or with nothing in its root and in the subfolders of `.kaliumstorage`, is refused while the index or verified mirror copies name files on it. Only that storage fails, and each request checks it again. The admin accepts an emptied disk with `.kaliumstorage/accept-empty`, which is deleted on opening. The check runs only when a storage is opened. A bare mount point that already received files in an earlier boot is not detected.
- After a crash, `Recover` deletes the source of a saved move only if the index has no row at that path and either names and sizes still match or everything left there is also at the destination with the same SHA-256. A source that was listed before the restart therefore stays as a visible duplicate. A destination that changed since a failed undo is kept, and the item that the transfer had set aside returns as `name (recovered <operation id>).ext`. Local sources are renamed into `.kaliumstorage/tmp` before they are deleted. On S3, where a rename copies and then deletes, a copy is deleted only when the other one is known to be complete (`settleHalfRename`, `sourceWhole`). If neither is, both stay and the operation is logged at every start.
- A delete or restore that cannot be recorded in the database is moved back on disk at once (`files.finishOrUndo`).
- `Recover` puts a deleted item whose index rows were dropped into the trash of the user who deleted it, with new IDs and dated at the repair. A newer file at the old path is kept. An interrupted restore gets its original rows back if names and sizes match and the newly listed rows have no shares or versions. Otherwise the new rows stay, and a file also keeps its old versions; a folder does not.
- `Recover` continues after a failed operation. One that lost both paths keeps its row and is logged at every start, because a wrong bucket looks the same.
- Mirror objects move under one process-wide lock (`slm.moveMu`), each recorded in its own short transaction. On S3 the order is copy, record, delete, so the database always names an object that exists; a crash before the delete leaves the old object on the mirror and nothing removes it. A failing destination does not stop the others.
- A new home folder for a reused username gets a random suffix. The owner must still agree to this user-visible change before it ships: the old `home/<name>` folder is not reachable by anyone new.
- Auto-recover restores files lost from the source, never files deleted or renamed in ncclone.
- The account-wide login ceiling and showing a link URL only once reverse earlier choices, on purpose.
- OIDC admin rights lapse 24 hours after the last OIDC login. Local admins are not affected.
- An https `base_url` with empty `trusted_proxies` refuses to start. For HTTP and HTTPS, requests with proxy forwarding headers require a trusted peer and a usable `X-Forwarded-For`. A proxy that sends no forwarding headers looks like a direct client.
- With `database.driver: postgres`, startup refuses when `ncclone.db` exists and PostgreSQL has no schema.
- Sizes and quotas use 1024 units; `quota_gb` is GiB.
- CI does not build the Docker image. Run `scripts/test-docker.sh` before a release.

## Known gaps (by design or deferred)

- **Single node:** path locks, login attempt locks, quota reservations, jobs and rescan status live in memory. WebDAV lock snapshots and chunk staging are on local disk.
- **Chunked upload:** the chunks stay staged while the file is stored, so peak disk is about twice the file on a local target. An S3 target also needs the temporary copy, once more the file size.
- **WebDAV LOCK** on a missing name creates an empty file that stays after the lock expires.
- **Quota:** uploads during a copy can overshoot. Trash and versions are not counted.
- **Group folders and mounts:** deleting one keeps its files on disk. A mount path edit creates a new storage, so shares and trash of the old path stop working. A single-mount rescan runs inside the request; use the CLI for big buckets. No CLI `mount add`. Mount secrets cannot be edited in place.
- **Mirrors:** two names swapped at one path fail the job; `.staging` keeps leftovers of failed jobs; emptied folders stay; on S3 a rename is a copy plus a delete. Mirror health on the admin page can be one reload old.
- **Hashes:** files added outside ncclone, copied on the server or stored before migration 033 have no SHA-256 until rewritten or scanned with `ncclone scan` (`-v` lists files, `-P` shows progress).
- **Shares** created before migration 005 are not capped to their parent's expiry.
- **Activity and notifications:** no events for expiry edits, rescans or outside changes; notifications cover shares only, no email or push.
- **Jobs:** forgotten at restart. **Zip:** 10000 entries and 8 GiB per request. **Thumbnails:** no cache size cap; no WebP, HEIC or SVG. **Favorites:** not exposed over DAV.
- **Telemetry:** no Prometheus pull endpoint, log export or gRPC. CPU and memory are not exported.
- `grep -rn "shortcut:"` lists the other known limits in the code.

## How to verify

```
go build ./... && go vet ./... && go test -count=1 ./...
# PostgreSQL (disposable container, no host mounts):
docker run -d --rm --name ncc-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ncc -p 55432:5432 postgres:17-alpine
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 ./...
```
- `-race` needs gcc, which the dev box lacks; CI runs it on Linux. `-short` skips the mirror stress tests.
- `cmd/ncclone/e2e_test.go` drives the HTTP stack like the desktop client. Set `NCCLONE_NEXTCLOUDCMD=nextcloudcmd` for `TestDesktopSync`.
- Live S3 tests need `NCCLONE_TEST_S3`. `TestWorkerDiskExhaustionLeavesJobRetryable` needs `NCCLONE_TEST_DISK_DIR` on a small disposable filesystem, never the host.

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
- A running server holds `data/.ncclone-lock` shared; `scan` and `mount rescan` take it exclusively and refuse to start next to it. It does not cover servers on other hosts that share a database.
- WebDAV (RFC 4918): the `If` header is evaluated (412), locks are exclusive only, and `PROPPATCH` refuses every property. A `PROPFIND` without `Depth` still counts as 1.
- Mounts marked SLM-only are hidden from every user's files, admins included; SLM mirror policies can target only those.
- Paths are slash-separated and relative, `""` is the root. `.kaliumstorage/` is reserved in each storage for tmp, versions and trash.
- Every write gives the item and all its ancestors new ETags (`files.bump`).
- Known limits are marked `// shortcut: <limit>, <when to upgrade>`.
- Download paths use `dav.SafeDownload`. Do not bypass it.
- Use the one shared `vfs.Service`; its path locks work only as a singleton.
- Form POST handlers redirect back to their page; JSON is for API requests.
- Write files with LF line endings.
- Update this file after every finished item, decision and discovered gap.
