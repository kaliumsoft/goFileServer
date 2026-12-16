# Storage Lifecycle Management

Current branch: `devel/v1.0.0`  
Current status: Phases 1–8 implemented. Release gates remain.

## Product contract

SLM moves file bytes between local and S3-compatible storage without changing the user-visible namespace. File IDs, paths, metadata, versions, shares and permissions remain DB-owned. Reads use `files.Service.Open`; source retirement is never automatic.

## Implemented phases

| Phase | Result | Merged PRs |
|---|---|---|
| 1 | Common content reader, generations, refs, copies and observation | #17, #19 |
| 2 | Durable jobs, verified copies, manifests, multipart checkpoints and recovery | #20–#30 |
| 3 | Asynchronous mirrors, backlog recovery and verified-replica failover | #31, #32, #34 |
| 4 | Persisted policy evaluation, selectors, CLI previews, pins and minimum copies | #36, #40, #50, #52, #53, #54 |
| 5 | Guarded tiering, transparent reads, TierScheduler and identity-preserving retirement | #37, #43, #51, #55 |
| 6 | Reverse plans, materialization, cutover, reconciliation and guarded live S3 tests | #38, #41, #45–#48 |
| 7 | Bounded generation-scoped read cache, seekable partial reads and explicit promotion | #60 |
| 8 | Administrator dashboard, guarded JSON API and CLI policy controls | #52, #57, #58 |

## Safety rules

- Destructive actions require a persisted policy plan and explicit approval.
- Pinned paths are excluded from tier and retirement plans.
- Minimum verified-copy constraints block unsafe tier and retirement decisions.
- Reads fail closed when no primary or verified newest-generation replica exists.
- Source deletion is not automatic.
- Cache promotion is explicit. Cache entries are keyed by generation and path.

## Administration

CLI policy controls:

```text
ncclone -config FILE slm policy save -action ACTION [-glob GLOB] [-size-gte BYTES] [-priority N]
ncclone -config FILE slm policy plan -policy ID
ncclone -config FILE slm policy approve -plan ID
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

Verified replica reads use a process-local 64 MiB LRU cache. Entries larger than the limit are not cached. Eviction is size-bounded. Generation IDs prevent a newer file from reusing older cached bytes. Promotion writes a cached generation back to its source path only when explicitly requested by code.

## Verification

Latest merged-branch verification:

```text
go test -count=1 ./...    # 236 SQLite tests
go vet ./...
```

CI also passed `go test -race -count=1 ./...` for PRs #57–#61. PostgreSQL full-suite verification and live provider tests must run before release sign-off:

```text
NCCLONE_TEST_PG="postgres://postgres:test@localhost:55432/ncc?sslmode=disable" go test -count=1 ./...
NCCLONE_TEST_S3="..." go test -count=1 ./internal/slm -run 'Live'
```

Do not commit S3 credentials. The disposable test credential file used in this session is outside the repository at `/home/mbartsch/.config/ncclone/slm-test-s3.json` with restrictive permissions.

## Next work

Run release gates for crash recovery, outages/corruption, concurrent operations, policy/deletion safety, database loss/full reversal, and scale. Re-run PostgreSQL and S3-provider evidence. Review whether the fixed 64 MiB cache limit should become configuration before production rollout.
