# Pending findings: ncclone audit

> Archived 2026-12-13. The findings and verdict below reflect the original audit. See [current follow-up items](../HANDOVER.md#open-items).

Audit date: 2026-12-11. Read-only audit. No code was changed. Tests: `go vet` clean, `go test ./...` passes (137 tests). Race detector not run (no C compiler). Nothing run against PostgreSQL, real S3 or a desktop client.

Resolution update (2026-12-12): all seven **Must fix** findings below are repaired. The original findings remain as an audit record. Regression tests cover redirect validation, DAV lock enforcement, account/login throttling, HTML headers, job panic recovery, shutdown ordering and session-revocation failures. Full suites pass on SQLite (161 tests) and isolated PostgreSQL (162 tests), plus `go vet ./...`, formatting and diff checks. See `docs/HANDOVER.md` for details and validation limits.

Should-fix resolution (2026-12-12): items 9–15, 17–19, 22–23, 25–32 and 34 are fixed or covered by tests. Open by decision: 16 (paged listing breaks client-side filter and sort), 21 part 2 (walk X-Forwarded-For past trusted proxies), 24 fail-closed (a Redis outage would lock out all logins). See `docs/HANDOVER.md`.

## What this repo does

ncclone is a self-hosted file server, like Nextcloud. Users log in on a web page or with a desktop sync app, then browse, upload, share and trash files. Files live in a local folder or an S3 bucket. Account and share data live in SQLite or PostgreSQL.

Load assumed: one server, tens of users, a few desktop clients syncing, occasional large copies. Not thousands of simultaneous users.

## Must fix (resolved 2026-12-12)

1. **Login can send users to any website** (`internal/web/web.go:110`)
   - What this is: After login, the server sends the user to the page they asked for (`next`). It should only allow pages on this server.
   - Problem: A `//` comment at the end of line 110 hides the checks that block outside links. `POST /login next=https://evil.example/` gets through and sends the user to that site after login.
   - Fix: Move the comment to its own line. Add `https://evil.example/` to the test list in `web_test.go` around line 171.
   - If we skip it: Attackers can send a real login link that ends on a fake login page, which steals passwords.

2. **Upload can overwrite a locked file** (`internal/dav/dav.go:88-99`, `internal/dav/uploads.go:114`)
   - What this is: A lock stops other clients from changing a file while one client edits it.
   - Problem: Chunked uploads and trash or version restores are routed before the lock check. Another client can finish an upload over a locked `a.docx`, with no 423 error.
   - Fix: Call `h.writable(...)` at the top of `assemble` and in the two restore paths, using the target path.
   - If we skip it: Two people editing the same Word file can silently lose one person's work.

3. **Current-password check has no guess limit** (`internal/web/account.go:88`)
   - What this is: Changing a password asks for the current one first.
   - Problem: That check skips the login failure counter. Someone with a stolen logged-in session can guess the password without limit.
   - Fix: Use the same failure counter as login.
   - If we skip it: A stolen session can be used to crack the account password.

4. **Pages lose their security headers** (`internal/web/web.go:83-91` and about 8 other call sites)
   - What this is: Headers tell the browser how to treat a page: no framing from other sites, and only the server's own scripts.
   - Problem: Many handlers call `WriteHeader` before `render()` sets the headers, so the headers are ignored. The account, admin, share and error pages go out without the Content-Security-Policy and anti-framing headers.
   - Fix: Make `render` take a status code and write it after setting the headers. Remove the early `WriteHeader` calls.
   - If we skip it: The admin page can be placed in a hidden frame on another site (click-jacking).

5. **A background job panic stops the whole server** (`internal/web/jobs.go:110-180`)
   - What this is: Copy and move jobs run in background goroutines.
   - Problem: Those goroutines have no panic recovery. One panic in `fs.Copy` or `fs.Move` ends the process for every user.
   - Fix: Add a `defer recover()` that marks the job failed.
   - If we skip it: One odd file takes the server down for everyone.

6. **Shutdown cuts off running requests** (`cmd/ncclone/main.go:84-92`)
   - What this is: On Ctrl-C or a stop signal, the server should finish current requests before exiting.
   - Problem: The server stops listening at once, so `run` returns and closes the database while uploads or prunes still run. The 30-second drain and the cleanup goroutine are not waited for.
   - Fix: Close a `done` channel after `Shutdown` returns, and wait on it before `run` returns. Wait for the janitor too.
   - If we skip it: A restart during a big upload can cut a request off mid-write.

7. **Password change can report a failure that did not happen** (`internal/web/account.go:102`)
   - What this is: After a password change, other browser sessions should be signed out.
   - Problem: The error from `RevokeOtherSessions` is dropped, and the page still says "Other browsers were signed out." The comment at line 81 is also stale.
   - Fix: Check the error and show it. Fix the comment.
   - If we skip it: Someone who took over an account stays logged in after the owner changes the password.

## Should fix

8. **Thumbnail requests cancel each other** (`internal/web/thumb.go:101-134`)
   - What this is: Thumbnails are built once, and waiting requests share the result.
   - Problem: The build uses the first caller's request context. If that user leaves the page, the build is cancelled for everyone waiting, and they see a broken icon. Nothing is cached, so it repeats.
   - Fix: Use `context.WithoutCancel(r.Context())` plus a timeout inside the shared build.
   - If we skip it: Busy folders show broken thumbnails when users navigate away.

9. **Stale lock after moving or deleting a locked file** (`internal/dav/locks.go:184`)
   - What this is: Locks are keyed by file path.
   - Problem: A client locks `a`, moves it to `b`, then unlocks `b`. That fails with 409 because the lock still says `a`. Nobody can create `a` for up to an hour (423).
   - Fix: On a successful move or delete, rename or drop locks at or under the old path.
   - If we skip it: Users see "locked" errors on names that look free.

10. **Two clients can both get an exclusive lock** (`internal/dav/locks.go:135-161`)
    - What this is: Checking for a lock and adding one happen in two steps.
    - Problem: Two clients locking the same file at the same moment can both pass the check.
    - Fix: Check again under the same mutex, right before the insert.
    - If we skip it: Two editors can both think they own the file.

11. **A crafted `If` header bypasses locks** (`internal/dav/locks.go:39-47`)
    - What this is: The `If` header lists the lock tokens a client holds.
    - Problem: The parser reads every `<...>` value, including ones marked `Not`. A request with `(Not <token>)` gets past the lock.
    - Fix: Skip tokens that follow `Not`.
    - If we skip it: A client can edit a file someone else has locked.

12. **Two jobs can exceed the per-user cap** (`internal/web/jobs.go:89-106`)
    - What this is: Each user can run at most 50 copy or move jobs.
    - Problem: The count check and the add use two separate locks. Twenty parallel `POST /jobs` requests can all pass.
    - Fix: Check and add under one lock.
    - If we skip it: A script can flood the server with jobs.

13. **S3 folder check leaks goroutines** (`internal/storage/s3.go:132-137`)
    - What this is: Checking whether an S3 key is a folder starts a background listing.
    - Problem: The loop returns after the first result and never cancels the listing. With a background context, one goroutine is lost per check.
    - Fix: `ctx, cancel := context.WithCancel(ctx)` with `defer cancel()` before the loop.
    - If we skip it: Memory grows slowly on S3 mounts.

14. **S3 delete can report success after a partial delete** (`internal/storage/s3.go:254-270`)
    - What this is: Deleting a folder deletes all keys under it in a batch.
    - Problem: If the context is cancelled midway, the function may return no error while keys remain. Not confirmed how the S3 client reports this.
    - Fix: After the loop, `if first == nil { first = ctx.Err() }`.
    - If we skip it: A folder delete can look done while files remain.

15. **Temp files from crashes are never removed** (`internal/storage/local.go:86-119`)
    - What this is: Each write goes to a temp file, then is renamed into place.
    - Problem: A crash mid-write leaves the temp file. No cleanup of `.ncc/tmp` was found.
    - Fix: The hourly janitor deletes `.ncc/tmp` entries older than 24 hours.
    - If we skip it: Disk space leaks slowly after crashes.

16. **Big folders load all at once** (`internal/web/web.go:166-230`)
    - What this is: The home page lists every file in the open folder.
    - Problem: A folder with 100k files builds 100k rows in memory and renders them all.
    - Fix: Add `limit` and `offset` to `Children` and page the table.
    - If we skip it: Opening a very large folder is slow and uses a lot of memory.

17. **Search walks have no limit** (`internal/web/search.go:42-62`)
    - What this is: Search walks the folder tree, one database call per folder.
    - Problem: Each request walks up to 20,000 nodes with no concurrency limit. A few users searching at once overload the database.
    - Fix: A semaphore of 2, or a time budget on the context.
    - If we skip it: Search slows the whole server.

18. **Lock links are wrong** (`internal/dav/locks.go:176`)
    - What this is: The lock reply tells the client which URL the lock covers.
    - Problem: It builds the URL without the base path and without escaping. A name like `a b#c` gives a broken link.
    - Fix: Use `h.href(t.prefix, t.path, false)`.
    - If we skip it: Clients with a base path or unusual names see the wrong lock path.

19. **Risky code without tests**
    - The open-redirect bug (item 1) went unnoticed because `web_test.go` never tries a full URL.
    - No test covers an upload onto a locked file (item 2).
    - No test covers the `If: (Not <token>)` case (item 11).

20. **Duplicate code to merge** (several files)
    - `Group.Record` in `storage/parallel.go:30` only calls `record`.
    - `escape()` in `dav/propfind.go:70` and `html.EscapeString` in `dav/locks.go` do the same job.
    - `render()` and `(h *Handler) render()` in `web/web.go` differ only in `BasePath`.
    - `baseName` in `web/lifecycle.go:48` reimplements `path.Base`.
    - `writeJSON` in `web/jobs.go:347` exists, but four handlers encode JSON by hand.
    - `_ = dir` in `web/web.go` around line 187 is unused.
    - Trash and version links in `dav` are built by hand instead of through `Handler.href`.

21. **Login throttle locks out a whole office behind a proxy** (`internal/auth/auth.go:62-77`, `:121`)
    - What this is: Login failures are counted per client IP.
    - Problem: With no `trusted_proxies` set and nginx in front, every user has the proxy's IP. Thirty bad logins for "alice" block everyone's login for 15 minutes.
    - Fix: Log a startup warning when `base_url` is https and `trusted_proxies` is empty. Later, walk the forwarded-address list from the right and skip trusted proxies.
    - If we skip it: One user or attacker can block everyone.

22. **Throttle counter fails silently for long usernames** (`internal/auth/auth.go:116`, `:131`)
    - What this is: The throttle key includes the raw username.
    - Problem: On PostgreSQL, a name over about 2.7 KB is too long for the index, so the counter write fails and the error is ignored. On SQLite, one bad request can write up to 1 MB.
    - Fix: Use a hash of the name in `userKey`. That also removes the unused `r` parameter.
    - If we skip it: The brute-force limit quietly stops working for long names.

23. **Correct password is refused while the throttle is active** (`internal/auth/auth.go:136`)
    - What this is: The throttle runs before the password is checked.
    - Problem: A desktop client with a revoked app password keeps retrying and hits the limit. After the user makes a new app password, the same IP is still blocked for up to 15 minutes.
    - Fix: Check the app-password token first (a 288-bit token cannot be guessed). Clear the counter on success.
    - If we skip it: Users get locked out right after fixing their password.

24. **Throttle switches off silently when the key-value store fails** (`internal/auth/auth.go:82-92`, `:99-106`, `:125-133`)
    - What this is: Redis or the database holds the counters.
    - Problem: A store error counts as zero, and the flow-start limit allows the request. Nothing is logged.
    - Fix: Log the error. Consider failing closed for Basic login.
    - If we skip it: A Redis outage quietly removes all brute-force protection.

25. **IPv6 users can dodge the throttle** (`internal/auth/auth.go:73`)
    - What this is: Counters are kept per full IP address.
    - Problem: Someone with a /64 IPv6 block gets a new address for each try.
    - Fix: Mask IPv6 addresses to /64 in `ClientIP`.
    - If we skip it: Brute force works from one IPv6 block.

26. **Two servers starting at once can break the database** (`internal/db/db.go:150-178`)
    - What this is: On startup, the migration checks the schema version and applies missing steps.
    - Problem: The check has no lock. Two nodes starting together both create the same tables, and the second fails.
    - Fix: Take a `pg_advisory_lock` around the whole migration.
    - If we skip it: Only matters once more than one node runs.

27. **Common lookups scan whole tables** (`internal/db/schema/*/002_mvp.sql`, `005_share_parent.sql`; `internal/vfs/vfs.go:125-140`)
    - What this is: Every file action reads which mounts and shares a user can see.
    - Problem: The `mounts` and `shares` tables have no indexes on the columns used to find them. Every request scans both. Fine for tens of users, slow with many shares.
    - Fix: One migration, for both databases, adding indexes on `shares(recipient_user_id)`, `shares(recipient_group_id)`, `shares(parent_share_id)`, `mounts(user_id)` and `mounts(group_id)`.
    - If we skip it: Sharing-heavy installs get slower with each share.

28. **Every WebDAV request runs a password hash** (`internal/users/users.go:154`)
    - What this is: Desktop sync sends the password (or app password) with each request.
    - Problem: Account-password logins run a full-table name search and a bcrypt check (50-100 ms of CPU) on every request.
    - Fix: Cache a successful check for about 60 seconds, keyed by a hash of user and password. Clear it when the password, user or access changes.
    - If we skip it: Syncing a folder with many files makes the server noticeably slow.

29. **The CLI can change mount data while the server runs** (`cmd/ncclone/usercmd.go:36-50`, `mountcmd.go:13-15`)
    - What this is: `ncclone mount rescan` runs in its own process.
    - Problem: That process has its own copy of the file service, so the server's path locks do not apply. A rescan can update the file cache during an upload or move. The rescan code was not read, so this is less certain.
    - Fix: Say "server stopped only" in the help text, or refuse when the database is in use.
    - If we skip it: The file cache can disagree with the disk.

30. **Old browser sessions stay valid** (`internal/auth/sessions.go:26-38`, `auth.go:219`)
    - What this is: Each browser login creates a session.
    - Problem: Logging in as user B in a browser that still holds A's cookie leaves A's session valid for 14 days. Expired session rows are only removed when that user opens the account page.
    - Fix: End the old session before starting a new one. Delete old session rows in the janitor.
    - If we skip it: Shared computers keep old logins alive.

31. **Duplicate code to merge** (several files)
    - `auth.hash` and `users.hashToken` are identical.
    - `Auth.LinkThrottled` repeats `count`.
    - `usercmd.go:94` has a `u == nil` check that can never be true.
    - `web/admin.go:141` makes one database call per user on the admin page.
    - `web.sizeText` and `humanBytes` are near-duplicates.

32. **Empty password accepted by the CLI** (`cmd/ncclone/usercmd.go`, `internal/users/users.go:76`)
    - What this is: `ncclone user add` reads the password from stdin.
    - Problem: An empty line passes `""` to `Create`, which makes an account with no password.
    - Fix: Refuse an empty password.
    - If we skip it: An admin can create an account anyone can log into by typing the username.

33. **Things checked that are fine**
    - Login flow tokens are 256 bits, used once, and only the poll token can read them.
    - OCS share delete, update and list all filter by owner.
    - The PostgreSQL and SQLite schemas match apart from types and collation (only part of the diff was read).
    - Session and app-password lookups use a unique index.
    - The retention guard makes negative values safe.
    - Job cancel and dismiss check ownership. Admin handlers check `IsAdmin`. Every state-changing POST checks same-origin.
    - The JavaScript uses `textContent` throughout, with no `innerHTML`.

34. **Two more checks from the file-level review** (`internal/dav/dav.go:232-238`, `internal/dav/propfind.go:102`)
    - Modification time: `X-OC-MTime` accepts `NaN` and huge numbers. Reject values above `1<<40` and NaN. Only the user's own header can trigger it.
    - Quota: `quota-available-bytes` is always -3, so desktop clients never show free space. Report `QuotaRoom` when it is 0 or more.

## Not checked

- Test files: not read. Only the 137-pass result is known.
- Race detector: `go test -race` not run.
- Live runs: nothing ran against PostgreSQL, real S3 or a desktop client.
- Speed and dependencies: not measured. The dependency list was not reviewed.
- Items 8, 13, 14, 16, 17: from reading only, not from running.
- Item 29: the rescan code was not read.

## Verdict

Fix 1 and 2 first (login redirect and upload overwriting locks), then 6 and 7 (shutdown and the password message).

Lean: not measured. Items 20 and 31 list the duplicates to merge.
