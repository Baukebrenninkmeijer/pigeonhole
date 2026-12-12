# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

pigeonhole is a plugin, not a library: a mail slot per git worktree so parallel coding agents can align. See README.md for what it does and AGENTS.md for how an agent is meant to use it. Everything below is what you cannot infer from reading one file.

## Commands

```sh
go test ./...                               # everything; uses a throwaway HOME
go test ./cmd/pigeonhole -run Guard         # one end-to-end area
go vet ./... && gofmt -l .
bin/pigeonhole doctor                       # inspect a live install
PIGEONHOLE_DASHBOARD_OUT=/tmp/d.html go test ./internal/cli -run DashboardSynthetic   # render the dashboard on synthetic data
```

Layout: `cmd/pigeonhole` (main plus the end-to-end tests that build and run the real binary), `internal/identity` (mailbox name and repo key from git, without exec), `internal/store` (SQLite schema, every query, legacy import, the report behind stats and the dashboard), `internal/cli` (commands, hooks, guard, doctor, stats, dashboard template). `bin/pigeonhole` is the POSIX sh launcher, `install.sh` the one-line installer.

CI runs gofmt, vet and `go test -race` on ubuntu and macOS, plus the launcher/installer syntax, manifest, closed-schema and SKILL.md checks. A `v*` tag first checks that the tag equals `cli.Version` and both `plugin.json` versions (it fails otherwise), then builds `pigeonhole-{darwin,linux}-{amd64,arm64}` and `SHA256SUMS` and attaches them to the release. It never overwrites an asset (no `--clobber`): fix a bad release by deleting it and tagging again.

## Shipping a change

**Bump `version` in both `plugin.json` and `.claude-plugin/plugin.json` or the change never reaches anyone.** `claude plugin update` compares version strings, not content. With an unchanged version it prints "already at the latest version" and copies nothing, so a pushed fix silently keeps running the old code.

The launcher runs a binary only when `pigeonhole version` prints the `plugin.json` version, so a release needs a binary of that version to exist: tag it (`git tag v<version>`) and let the release workflow publish the four binaries, or `install.sh` has nothing to fetch. Where a binary is built here with Go it is `bin/.build/pigeonhole-<version>`, named for the version, so a version bump (not a code change on its own) is what switches it: after changing Go code in a working copy without bumping, `rm -rf bin/.build` or you keep running the old build. Editing `hooks/hooks.json` is worse: Claude Code caches which hooks exist per installed plugin, so a newly added event — or a new entry under an existing one — stays dead until a real `claude plugin update`. Testing a new hook event against the installed plugin therefore proves nothing; wire it through `claude -p --settings <file>` instead, which reads hook config fresh.

```sh
go test ./...
# bump version in plugin.json AND .claude-plugin/plugin.json
git commit && git push
git tag v<version> && git push --tags   # publishes the binaries install.sh downloads
claude plugin marketplace update pigeonhole
claude plugin update pigeonhole@pigeonhole
```

The install is a snapshot under `~/.claude/plugins/cache/pigeonhole/pigeonhole/<version>/`. To confirm it took: `diff -rq <installPath> . --exclude=.git --exclude=.github`.

The session-start hook repoints `~/.pigeonhole/bin/pigeonhole` at whichever copy invoked it. Running the hook from this working tree during development leaves the symlink aimed at your uncommitted code, which then goes live for every agent on the machine. Any real session start corrects it.

## Invariants

Each of these looks like something to simplify and is load-bearing. Most were bugs in the shell version first.

**Every read-modify-write is one `BEGIN IMMEDIATE` transaction.** The DSN sets `_txlock=immediate`, WAL and `busy_timeout(5000)`. A deferred transaction that reads then writes can fail with SQLITE_BUSY under concurrency instead of waiting; the shell version lost appends exactly there (sweep's rewrite-and-rename) and raced on its marker files.

**Messages are ordered by their autoincrement id, never by time.** Two sends in the same second must keep their order; filenames with second resolution did not.

**Notices are high-water marks over message ids, advanced by a conditional UPDATE.** `agents.notified_id` (prompt and post-tool) and `agents.stop_id` (stop) hold the newest id announced. `ClaimNotice` runs `UPDATE ... SET col = ? WHERE name = ? AND col < ?` and only the process whose update changed a row speaks, so two hooks firing at once cannot both announce. Ids only grow, so a mark cannot skip an arrival, and archiving the newest message never re-announces the rest. Session start advances `notified_id` too, so mail it already reported is not repeated on the first prompt. The marks are per mailbox, not per session: whichever session's hook fires first announces.

**The stop hook blocks once per arrival and never under `stop_hook_active`.** Either guard alone can trap an agent.

**Hooks always exit 0 and print only JSON or nothing.** `cli.Hook` recovers panics, drains stdin, and skips silently when outside a git repo, when the database does not exist yet (only session-start creates it), when `agent_id` is set (a subagent), or when the database stays locked: hooks open it with `store.HookOptions`, a 300 ms busy timeout, and a busy error is a quiet skip (the next hook catches up; an unannounced arrival stays unannounced). Commands a person runs wait up to 5 s. Output goes through a `json.Encoder` with HTML escaping off so `<name>` stays readable. A hook that errors or prints to stderr shows up in the user's transcript.

**Hooks print agent names, integers and sanitized status lines. Never message bodies.** Mail is untrusted input; it enters context through `read`, framed as coming from a peer.

**Identity comes from the worktree, not `$PWD`, and is computed without forking git.** `identity.Discover` walks up for `.git`, follows a `gitdir:` file and `commondir`, and resolves symlinks; it falls back to `git rev-parse` when `GIT_DIR`, `GIT_WORK_TREE` or `GIT_COMMON_DIR` is set or the walk finds nothing. Name is `<basename of the common dir's parent>-<basename of the top>`, sanitized byte by byte as `tr` did, so names match the shell version and migrated mailboxes keep their mail. A test compares it with `git rev-parse` on real repos and worktrees.

**The repo key is `<POSIX cksum of the common dir>-<repo>`.** Collision warnings and claims are scoped by it, so two clones with the same basename never warn each other. `identity.Cksum` must match `cksum(1)`; a test checks it against the system binary.

**Liveness is `agents.joined_at`, moved only by `join` and session start.** Delivering mail must never touch it, or a mailed-to workspace never retires.

**Two horizons, not one.** `BoardAge` (2 days) decides who is on the roster; `StaleAge` (31 days) decides who gets retired. Collapsing them filled the twelve-line hook roster with workspaces abandoned weeks ago.

**`board` is ranked, and the hook must not re-sort it.** Same repo first, then status before bare name, then most recent join. A bare sibling worktree outranks a statused stranger.

**`archive` only touches `to_agent = me`; `read` and `thread` only what you sent or received; `search` only your own mail.** Without that, archive takes a peer's unread message out of their inbox.

**`status` is sanitized on write, byte-identical to the shell version.** It ends up inside hook JSON; sanitizing at the boundary lets every reader trust the column.

**The hot path is the post-tool hook with no new mail.** It runs after every tool call in every session, through the launcher (`hooks.json` calls `bin/pigeonhole` and nothing else, so a version change always re-resolves the binary). The launcher's remembered path forks nothing: parameter expansion, the `read` builtin and `test -nt`; a test runs it with an empty PATH to keep it that way. It costs a second shell start (roughly 5 ms on macOS, where `/bin/sh` is a bash stub), which is the price of never running a stale binary. Do not add a fork before the `exec`. The hook opens the existing database, reads one agent row and one max(id), writes at most a throttled session refresh, and writes one best-effort `hook_stats` upsert after its output (bounded by the 300 ms hook timeout; the hook-health metric is wanted, so keep it). Do not add work there that is not cheap; record anything else at the point it happens.

**Migration runs inside the schema transaction and never touches the old files.** Only a database at `user_version` 0 gets the legacy import: the first `Open` creates the schema and imports `~/.pigeonhole/mail/` and `events.log` in the same `BEGIN IMMEDIATE`, so concurrent first runs import exactly once, and `rm pigeonhole.db` plus reinstalling 0.6 is a full rollback. Later schema versions are stepwise (`upgrades[n]` takes n to n+1) and never re-import. The first creation is also serialised across processes by an `flock` on `~/.pigeonhole/.init.lock` (taken only when the file is missing or `user_version` reads 0 from its header), and `open` retries `SQLITE_BUSY` with jitter for about 2 s: without both, twenty-odd processes on a fresh HOME can fail on the first statement after the WAL pragma.

**A 0.x session that outlives the upgrade keeps writing into `mail/`.** `Sweep` (session-start and `sweep`) first runs `importLegacyLate`: message files whose mtime is at or after `migrated_at` (or `created_at` when nothing was migrated), and younger than `ArchiveAge`, are imported through the same unique `(to_agent, legacy_name)` index, a newer `.status` replaces an older status, a file the old plugin moved to `read/` archives the row it already imported, and sessions, edits, events and announced-marks are left alone. The `ArchiveAge` cut is what stops a swept archived message from coming back unread.

**Deletion is scoped hard.** Sweep deletes only archived mail past `ArchiveAge`, events past 90 days, and expired bookkeeping (touched, warned, claims, hook stats). Unread mail is never deleted at any age; stale mailboxes are retired, not removed.

**Only the stdlib and modernc.org/sqlite.** Pure Go keeps `CGO_ENABLED=0` cross-compiles working from one runner. modernc always ships FTS5 (`TestFTS5AlwaysPresent` checks), so search has no fallback and a schema that cannot create the FTS table is an error. Ideas may come from mcp_agent_mail_rust; its code may not, because its license has a rider.

## Dual packaging

One tree serves two specs. Do not generate one from the other.

- `plugin.json` at the root is [Agent Plugins 1.0.0](https://agent-plugins.org/) and its schema is **closed** — any top-level field outside `$schema, name, version, description, author, homepage, repository, license, keywords, extensions` is non-conformant, and CI fails on it. Client-specific data belongs under `extensions`.
- `.claude-plugin/plugin.json` and `.claude-plugin/marketplace.json` are Claude Code's.
- `skills/pigeonhole/SKILL.md` is at the path **both** specs discover. It exists once. Never copy it.
- Hooks are explicitly a client extension in the portable spec, so `hooks/hooks.json` serves Claude Code only. Other clients get no auto-join, which is why `AGENTS.md` tells an agent to run `join` itself. A change to session-start behaviour usually needs a matching line in AGENTS.md.

## Constraints

`bin/pigeonhole` (the launcher) is POSIX `sh` and runs under dash and bash-as-sh: no bashisms, no arrays, no `[[` (`test -nt` is the one non-POSIX test, which dash, bash and busybox all have). It resolves a binary in this order: an installed one (`~/.local/bin/pigeonhole`, else the first `pigeonhole` on PATH) whose `version` equals `plugin.json`'s, then a `go build` into `bin/.build/pigeonhole-<version>`, then nothing. It never downloads: a hook must not block or fetch code. `install.sh` is how a binary gets onto a machine without Go. Called as a hook the launcher exits 0 in every case; it builds in the background (a lock directory keeps hooks from starting one each), and only when there is neither a matching binary nor a usable Go does session-start print a `systemMessage` saying pigeonhole is inactive and which `install.sh` command to run. A failed build writes `bin/.build/failed` and is not retried for an hour, or until `go.mod` or a `.go` file is newer than the marker. `guard check` never builds either: no binary means exit 0.

The pre-commit guard fails open: `guard check` exits 3 for "claimed" and recovers panics; the generated script exits 1 only on 3 and 0 otherwise, so a crash, a missing binary or a failed build never blocks a commit.

Keep it one binary and one SQLite file. A change needing a server, a daemon or another dependency is the wrong change for this tool.

This repo is public. Examples use placeholder names (`api-dubai`, `web-castries`, `billing-accra-v2`, `PROJ-812`) — do not paste real workspace, repo, or ticket names into docs or tests.
