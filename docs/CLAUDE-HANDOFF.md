# Claude handoff — tier storage

Updated 2026-12-21. Correct worktree: `/home/mbartsch/devel/goFileServer-v1.1.0`, branch `devel/v1.1.0`, based at `e4fab0a`. The worktree is dirty with the user's experimental tier storage changes. Preserve all existing tracked and untracked changes. Do not copy over complete files from `devel/v1.0.0`.

## Active work

Start with [Phase 5](../spec/tier-storage/plan.md#phase-5-ordered-storage-tiers). T15–T20 are planned and unimplemented. The owner confirmed independent idle clocks, whole-storage source migration including future writes or cancellation, and preservation of retention deadlines including indefinite holds. Source replacement has no file deletion option. Follow the five checkpoints and their tests in order.

Continue experimental tier storage from `spec/tier-storage/`. The user identified this branch and feature as the active task. Read `docs/HANDOVER.md`, `docs/DESIGN.md`, `docs/STORAGE-LIFECYCLE.md` and the spec before editing. The handover warns that an older binary can drop filecache rows after it moves files. Back up the DB and do not roll back after movement.

Tier work is currently uncommitted. It adds schema 040, tier mount/config behavior, tier placement and recovery, admin UI, SLM scheduling and tests. Current modified paths are recorded by `rtk git status --short`. Do not reset, restore, remove, commit, push or deploy without explicit instruction.

## Audit work from the wrong worktree

Previous assistant work was mistakenly applied to `/home/mbartsch/devel/goFileServer` (`devel/v1.0.0`). Some recovery changes also already exist in this tier worktree: `verifyRenameHashes`, source cleanup behavior, and corresponding tests. These are present in current `internal/files/lifecycle.go` and `internal/files/recover_test.go` diffs. Compare carefully before copying any other fixes.

The wrong-worktree changes included recipient search and proxy validation, oversized declared upload rejection, persistent single-node WebDAV locks, and two concurrent Depth 1 listings. Those changes have not been ported here. The owner decisions were to keep DB S3/OIDC secrets unencrypted, persist single-node WebDAV locks, require exact usernames with a shared 30/minute limit, reject untrusted forwarded headers, cap Depth 1 concurrency at two without a 100,000-child refusal, and defer rename hash mismatches while allowing missing legacy hashes through the tree check.

Do not treat prior wrong-worktree test results as verification of this tier branch.

## Large-folder test, kept separate

The separate VM test folder is `/home/vboxuser/sync-boundary-nb08f961` on `192.168.98.163`. It contains a disposable loopback test server and synthetic `item-000000.txt` files. Nextcloud Desktop 4.0.6 downloaded and byte-checked 100,000 files. GoFileServer Sync reached 92,209 before the harness's one-hour deadline stopped the isolated server. It resumed and was still checking files at last observation. This stress test ran with a binary built from the wrong worktree, so it does not verify tier storage. The 100,001 boundary remains untested.

No production dataset, running app VM, S3 bucket or deployed service was used for that synthetic client check. No code was pushed. GitHub About metadata was updated separately.

## Validation and decisions

Latest tier checks on 2026-12-21: `rtk gofmt -l internal cmd` clean, `rtk go vet ./...` passed, SQLite passed (452 tests), and the full suite passed on disposable PostgreSQL 17 with serialized package execution and 300 connections. A PostgreSQL 17 `EXPLAIN` with 100,000 synthetic rows used `(storage_id, dir)` for exact and range lookups; the full tier candidate scan plan remains unchecked. Fixes cover watcher refresh, late source edits during release, stale copies after rename, tier rows during interrupted recovery, and tier generations in auto-recovery. The S3-like recovery test now uses the tier view during copy. Cubbit live tests passed for `TestS3Live`, SLM tier destination/mirror flows, `TestFastSlowS3Live`, and `TestS3MountFlow`, using random isolated prefixes. That three-level layout uses separate mirror and tier policies; a single ordered multi-tier policy remains pending in T15-T20. Tiering from an S3 source, the 5 GiB test, power loss, browser rendering, mounted-disk behavior and large trees remain unverified. Fast-disk read-through caching and bring-back-on-read stay pending. Never expose or print credentials.

User rejected DB credential encryption for now. Preserve that decision. Ask before changing user-visible recovery, identity, proxy or storage behavior. Record decisions and open evidence in `docs/HANDOVER.md`.
