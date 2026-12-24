# Tier storage: spec

## Summary

After an administrator approves a tier policy once, a background pass moves matching files that nobody has read or changed for N days to the tier storage. The copy is verified before the source file is deleted. Paths, IDs, ETags, sizes, shares and versions stay the same, and reads stream from the tier.

## Decisions from the interview

- **Approve once, then automatic.** This replaces the documented rule that source deletion is never automatic.
- **Cold means no read and no write for N days**, using the existing `grace_days` field (default 14).
- **Reads are served from the tier and the file stays there.** Only overwriting a file puts bytes back on the source.
- **The source file is removed from disk.** There is no placeholder.

## Assumptions

- Reads before approval may not have been recorded, so the idle clock starts no earlier than the approval. Nothing moves in the first N days after it.
- A preview lists every file in scope, not only cold ones. You approve the scope.
- Editing a tier policy stops new moves until the new revision is approved. Pausing or deleting it also stops new moves. Files already moved stay readable.
- The destination must be marked "for mirror and tier jobs only", as mirrors require.
- Quota still counts the full size of a moved file.
- Copies inside one storage, saved versions and trash items share the tier object. The object is deleted only when nothing refers to it and the policy's "keep deleted files" days have passed (-1 at once, 0 never).
- Reads from the tier are not hashed on each open, because that would download the file twice. The hourly replica check covers tier copies instead.
- Empty files and pinned paths are never moved.

## Risk to accept

With the default minimum of 1 copy, **the tier object is the only copy of the file**. Host backups of the source disk no longer contain it. Set "Minimum verified copies" to 2 or more, with a mirror policy on the same files, to require another copy first.

## Ordered tiers

AC-22 and AC-23 are implemented. A policy has a source and up to ten ordered destinations, fastest to slowest. Existing single-destination policies remain valid. Each destination specifies the idle days required on the preceding level. Arrival starts a fresh clock. A read resets that clock and leaves the file in place. With waits of 10 and 30 days, a continuously idle file can reach S3 on day 40 at the earliest. Drains and source replacement (AC-24 to AC-27) remain unimplemented.

- Removing the slowest destination drains its files to the previous tier before the destination is removed.
- Removing a middle destination asks whether to move its files to the faster or slower neighboring tier. The choice completes and verifies before removal.
- Replacing the source requires an explicit whole-storage policy. The administrator can migrate all source files and future writes to the next tier or cancel. There is no permanent deletion option.
- Drains preserve versions, trash, shared references and retained objects, including their original expiration dates or indefinite retention. Verify the destination before releasing the old copy. Unaffected tiers keep their files.

## Out of scope

Fast-disk read-through caching for slow-disk or S3 files, recall to the source on request, bring back on read, automatic repair of a damaged tier copy, tiering by free disk space, and the `retire` action, which can no longer be chosen; old policies with it have no effect. Keep fast-disk caching and bring-back-on-read pending.

## Acceptance criteria

Moving:
- AC-1: When a file in scope has been idle for more than N days, the system shall copy it to the tier, verify size and SHA-256, and then delete the source file.
- AC-2: While a file has been idle for less than N days, the system shall leave it on the source.
- AC-3: When a file has been idle for exactly N days, the system shall treat it as cold.
- AC-4: While fewer than N days have passed since approval, the system shall move nothing.
- AC-5: If the copy fails verification or the destination is unavailable, then the system shall keep the source file and retry later.
- AC-6: If the file is read, changed, renamed or deleted between copy and removal, then the system shall not delete source bytes on the basis of that copy.
- AC-7: While fewer than the minimum verified copies would remain, the system shall keep the source file.
- AC-8: While the policy is paused, deleted, or edited without approval, the system shall start no new moves.
- AC-9: While a path is pinned, the system shall not move it.

Using a moved file:
- AC-10: When a moved file is opened, the system shall return the original bytes, including byte ranges.
- AC-11: When a file is moved, its file ID, ETag, size and modification time shall not change, also after a rescan and a restart.
- AC-12: If the tier is unavailable and no verified mirror copy exists, then the system shall return an error that is not "not found", and shall keep the file listed.
- AC-13: When a moved file is overwritten, the system shall store the new bytes on the source and keep the old content as a version that can be restored.
- AC-14: When a moved file, or a folder containing one, is renamed, copied, trashed, restored or moved to another storage, its content shall stay readable at the new place.
- AC-15: If the server stops at any step of a move, removal or folder rename, then after restart every file shall be readable and no file lost.
- AC-16: When nothing refers to a tier object any more and the keep days have passed, the system shall delete it. While anything refers to it, the system shall not.
- AC-17: When a storage contains only moved files, the system shall still open it after a restart.
- AC-18: If an administrator changes the "mirror and tier jobs only" mark on a storage that holds or refers to moved files, then the system shall refuse the change.
- AC-19: When a file appears on disk at the path of a moved file, the system shall show the file on disk.

Administration:
- AC-20: The policy list shall show an approved tier policy as Continuous, with the number and bytes of moved files.
- AC-21: If a tier copy is damaged, then the hourly check shall quarantine it, and the system shall not serve it.

Ordered tiers:
- AC-22: One tier policy shall accept 2 to 10 ordered destinations with separate idle thresholds and remain compatible with single-destination policies.
- AC-23: A file shall advance one level at a time after the full idle interval on its current level. Verify the next copy before removing the current copy. Arrival, reads and writes reset the idle clock.

Pending implementation:
- AC-24: Removing the slowest destination shall drain its files to the previous tier before completing.
- AC-25: Removing a middle destination shall ask whether to drain its files to the faster or slower neighbor, then verify the drain before completing.
- AC-26: Only a policy covering one entire storage may replace its source. Offer migration of all source files and future writes to the next tier or cancellation. Preserve logical storage identity. Never offer permanent deletion.
- AC-27: A drain shall preserve shared references, versions, trash and retained objects with unchanged expiration dates, including indefinite retention. An interrupted drain shall resume without disconnecting the departing tier prematurely.

