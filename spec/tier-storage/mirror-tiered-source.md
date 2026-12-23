# Mirror a tiered source: design

Status: plan only, 2026-12-23. No code was changed for this.

## Rule

A mirror policy covers every file of its source. A file that a tier policy moved to a slower tier is still a file of that source: it keeps its path, ID and ETag. So the mirror must copy it, keep it when it changes tier, and count it in previews and progress.

The mirror stays a separate, complete copy: `<mirror prefix>/<source label>/<path>`, the same tree whether a file is on the source or on tier 1, 2 or 3.

## What the code does today

Copying already follows the rule:

- Mirror candidates come from the file index (`candidates` in `internal/slm/mirror.go`). Moved files keep their index row, and no filter leaves them out.
- The worker opens the source through `files.tiered`, which reads a moved file from its tier storage.
- A temporary test moved a file to a tier, then ran a new mirror policy on the source. The mirror got a verified copy, the file stayed on its tier and stayed readable, and the copy was kept by the next `followSources` pass. The test covered one file and two local disks on SQLite. It is not in the repository.

On the test VM, mirror policy 4 (source 11, destination 3) was first run on 2026-12-23. The first 3,000 copy jobs checked were all for files on tiers 5 and 6, and 832 copies were done without errors at 18:20 UTC. Full coverage of the 10,525 tiered files has not been checked.

So the work is mostly to make this visible, to keep it true with tests, and to close the gaps below.

## Gaps

1. **An idle policy looks normal.** A saved mirror policy that was never run protects nothing. Nothing on the page says so clearly.
2. **Tiered files are not shown.** Preview and progress do not say how many files are read from slower tiers. The first run can read a lot from slow disks or S3, which costs time and possibly download fees.
3. **Mirror on the same mount as a tier.** This is accepted today and the copy succeeds, but both copies are then on one mount. The release step does not count such a copy for "Minimum verified copies". The queue step of ordered tiers (`queueOrderedTier`) does, so it can queue a move that is never released.
4. **A file changes tier while its mirror copy is waiting.** The worker looks up the tier when it opens the file, so a move before that is harmless. A move during the read has no test.
5. **The tier copy is damaged and no mirror copy exists yet.** The mirror job fails and retries. The reason must be readable on the page, because this file has no good copy left.
6. **The tier copy is damaged and a mirror copy exists.** Reads fall back to the mirror. The tier copy is not repaired from it. This is listed as out of scope in `spec.md`.

## Plan

- [ ] M1 — Tests for the rule, without changing behaviour. One mirror policy, one source, files on the source and on tiers 1 and 2. Cases: mirror created before and after the move, file changes tier while the job waits and while it is read, overwrite, rename, trash and restore of a tiered file, drain, source migration. Each case ends with one verified mirror copy of the current version. Run on SQLite and PostgreSQL. Files: `internal/slm/tier_mirror_test.go` (new).
- [ ] M2 — Fix what M1 finds.
- [ ] M3 — Show "Not running: run this policy to start copying" for a mirror or tier policy without an approved revision, and list it under Pending tasks.
- [ ] M4 — Preview and progress show the total and the part on slower tiers, for example "12,000 files, 10,525 of them on slower tiers (85 GB to read)". Counted from `slm_tiered`, no storage access.
- [ ] M5 — Refuse a mirror whose destination mount is also a tier of the same source, and a tier whose destination mount is already a mirror of it (see Decisions). Check it when a policy is saved and again when it is run. Existing pairs keep working and show a warning. Make `queueOrderedTier` count copies like the release step.
- [ ] M6 — Live S3 check: source with files on an S3 tier, mirrored to a local disk.
- [ ] M7 — Update `docs/STORAGE-LIFECYCLE.md` and the spec.

## Acceptance criteria

- MT-1: When a mirror policy runs, the system shall copy every matching file of the source, on any tier.
- MT-2: When a file changes tier, the system shall keep its mirror copy and shall not copy it again.
- MT-3: Reading a file for a mirror shall not reset its idle time and shall not move it back.
- MT-4: While a file's tier storage is unavailable, the system shall keep the mirror job, retry it and show the reason. It shall not treat the file as deleted.
- MT-5: While a mirror copy is on the mount that holds or will hold the tier copy, the system shall not count it as a second copy.
- MT-7: If a policy would make one mount both a mirror and a tier of the same source, then the system shall refuse it and name the mount and the other policy.
- MT-8: If two mounts of these policies are on the same filesystem, then the system shall warn and shall not refuse.
- MT-6: The preview shall show the number and size of files that are read from slower tiers.

## Not planned

Mirroring the tier storages themselves as raw objects. It would copy unused objects and lose the folder tree. Repair of a tier copy from its mirror stays a separate decision.

## Decisions

- 2026-12-23, owner: refuse a mirror whose destination is also a tier of the same source. The rule is about **mounts**, not disks, because two mounts can share one underlying disk.

What follows from it:

- Two mounts are the same when they are one storage, or when one folder (or bucket and prefix) is equal to or inside the other. A different destination prefix on the same mount does not make it a different mount.
- Two different mounts are allowed, even on one disk. The page must not call them independent. It keeps the existing "Choose independent storage" note.
- Proposed: for local mounts, compare the filesystem (device number) and warn "These mounts are on the same filesystem, so one disk failure can take both copies". This is only a hint. It cannot see that two partitions, LVM volumes, network shares or buckets share hardware, so no warning does not mean independent.
- Refusing by disk would be wrong: it cannot be detected reliably, and it would block test setups such as the VM, where all mirror and tier mounts are on one disk.

## Question for the owner

Should the first mirror run have a speed limit for reads from slower tiers? Recommendation: no, until M4 shows it is needed.
