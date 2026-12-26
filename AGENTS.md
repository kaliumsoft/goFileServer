# Agent instructions — ncclone

## Style
- `/ponytail ultra` (smallest complete change) and `/ultracave` (terse replies) stay on all session. Persisted text (code, comments, docs, commits) is plain prose.

## Shell
- Prefix every shell command with `rtk`, including subagent commands. Never run a bare command. Use `rtk bypass <cmd>` only when output is empty, garbled or contradicts the exit code.
- If `rtk go test` reports no tests despite a matching test file, use `rtk bypass go test` and record the direct Go output.
- Write files with LF line endings. Python on Windows: `open(p, 'w', newline='\n')`.
- VM test copies must exclude `.codex` and other agent state; copy only required source, test, and configuration files.
- Build the standalone VM binary locally from `./cmd/ncclone` with `main.version`, `main.commit` and UTC `main.buildDate` set and copy it with `scp` to `~/ncclone-vm/`. Until 1.1.0 is tagged, use `1.1.0-dev-g<commit>` as the version: `git describe` finds only the tag 0.0.13 on this line. Do not add a tag for this, because the Release workflow takes the latest one.
- Show version, commit and build time only to signed-in administrators.
- In File info, only administrators see storage names. Other authorized readers see mirror counts, tier number and timing.
- Ask for confirmation before deleting a user account.
- Quote zsh globs: `rtk grep -rln --include='*_test.go' internal/`. Unquoted, zsh fails before the command runs.
- Do not pipe into `head` when you need the exit code (SIGPIPE, exit 141). Redirect to a scratchpad file and read that.
- Git: no `add`, `rm`, `reset`, `commit` or `push` unless asked. After any git command, check `rtk git status`.
- Never chain `sleep` into a foreground command (the harness blocks it). Wait with `run_in_background` or an `until` loop; `read -t` on `/dev/zero` never ends in zsh.

## Project
- Container images are published only by the Release workflow, never by CI on a master push.
- Session start: read `docs/HANDOVER.md`, then `docs/DESIGN.md`; read other docs only when relevant to the task.
- Codebase questions: if `graphify-out/` exists, `/graphify query ...` first; `/graphify . --update` after large changes.
- Tests: `go test ./...`; Postgres needs `NCCLONE_TEST_PG`. Long opt-in stress tests need an explicit `-timeout` above their expected runtime.
- `dbtest.Open` does not migrate: Postgres tests call `Migrate(ctx)` before writing rows.
- Data copies (migrations between databases): dry run and per-table verification before commit; rename or delete the source only after commit.
- Traces: Tempo at `tempo.srv.bartsch.red:3200` (no auth; check `/ready` first). Metrics arrive by OTLP push to Prometheus, so there is no `up{job="ncclone"}` series.
- `start.ps1` runs on the Windows host. The assistant cannot restart the server.
- CI runs no Docker test: run `scripts/test-docker.sh` before tagging a release.
- One shared `vfs.Service` (path locks in `vfs/locks.go` only work as a singleton). User-facing file operations go through `vfs`, never `files`.
- Admin tier policy source storage uses a populated selector, never a manually typed storage ID.
- Tier policy create and edit forms label each destination’s delay “Days before move to this destination”.
- Tier and mirror copies preserve source-relative paths under source-label folders; legacy flat tier keys use `slm migrate-tier-layout`.
- Update `docs/HANDOVER.md` after every finished item, decision and gap, before moving on. When a count or status changes, update every place that repeats it.

## Compatibility

- Nextcloud and ownCloud client/server compatibility is a must. Native features are additions: they never change what `/remote.php/`, `/ocs/` and `/status.php` answer to those clients.
- goFileServer's own endpoints live under `/api/`, without `.php`. The `.php` addresses exist only for Nextcloud/ownCloud clients.
- Never answer 5xx for a problem with one file. Clients take it as an outage of the whole server.

## Agents and tokens
- The main agent leads and owns planning, hard decisions, integration, and review. For work spanning several files, use read-only `Explore` to map relevant files and constraints. Wait for the owner's “implement it” before assigning the agreed plan to `executor`; name exact files and tests, limit its scope, and repeat the `rtk` rule.
- Vague brief or a change shorter than the brief: do it inline. Agents start cold.
- Keep wiring, design and review of agent output in the main session. Review every agent diff and run `go test ./...` before accepting it.

## Verification
- After Go edits: `rtk gofmt -l internal cmd` and `rtk go vet ./...`.
- After scripted multi-part edits: grep each new string. A typo once skipped a replacement silently.
- Use `apply_patch` for template replacements containing `$`; Perl expands `$` in replacement text.
- Renamed or removed helper: grep every caller, including `_test.go` files.
- Before claiming done: `go test -count=1 ./...` on SQLite and with `NCCLONE_TEST_PG`. Stop any disposable Postgres container you started. Report both counts.
- A test that asserts old behavior: if the change was intended, update the test and say so. Never weaken a test silently.
- UI: write "not checked in a browser" unless you opened the page.

## Changes and reviews
- Security policy or user-visible behavior (lockouts, admin expiry, link URLs, refused configs): state the trade-off first and wait for a yes. Never add the heads-up after the work.
- Review requests (`/ponytail-review`, `/code-review`, "review"): report only, change no code unless asked. Each finding needs a concrete input or situation that fails.
- PR merge and release only when asked. If branch policy blocks the merge, ask; never use `--admin`. Release: `gh workflow run release.yml --ref master`, then watch the run.
- "Do the enchilada" means: commit, push a branch, open a PR, wait for green CI, squash-merge, then deploy to the VM (steps in `docs/HANDOVER.md`). Saying it is the request for all of these; it does not include a release.
- Code-scanning alerts: give each a verdict. Dismiss only false positives or accepted risks, with a reason, after the user picks.

## Session limits
- The assistant cannot run `/compact`. When the context guard blocks, tell the user to type `/compact` or start a new session. Say whether work is pending.

## Keeping this file
- When a mistake, correction or agreed way of working comes up, add or update one rule here in the same turn, without being asked. Merge with an existing rule rather than repeating it, and keep each rule to one line where possible.
