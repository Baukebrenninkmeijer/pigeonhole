# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

pigeonhole is a plugin, not a library: the Claude Code client for the agent hub (mail between agents) plus a local board, collision warnings and claims for parallel git worktrees on one machine. See README.md for what it does and AGENTS.md for how an agent is meant to use it. Everything below is what you cannot infer from reading one file.

## Commands

```sh
go test ./...                               # everything; uses a throwaway HOME
go test ./cmd/pigeonhole -run Guard         # one end-to-end area
go vet ./... && gofmt -l .
bin/pigeonhole doctor                       # inspect a live install
PIGEONHOLE_DASHBOARD_OUT=/tmp/d.html go test ./internal/cli -run DashboardSynthetic   # render the dashboard on synthetic data
```

Layout: `cmd/pigeonhole` (main plus the end-to-end tests that build and run the real binary against `fakehub_test.go`, an in-memory hub that follows the REST contract; `realhub_test.go` runs against a real one when `PIGEONHOLE_E2E_HUB_URL`/`_TOKEN` are set), `internal/identity` (worktree name and repo key from git, without exec), `internal/hub` (hub config in `~/.pigeonhole/hub.env` and the REST client), `internal/store` (SQLite schema, every query, the outbox, legacy board import, the local report), `internal/cli` (commands, mail over the hub, hooks, guard, doctor, stats, dashboard template). `bin/pigeonhole` is the POSIX sh launcher, `install.sh` the one-line installer.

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

**Mail lives only in the hub; nothing about a message is stored locally except an unsent one.** The hub's contract is `GET /hub/api/{inbox,unread,agents,stats,search,thread/<id>}` and `POST /hub/api/{messages,read,status}`, bearer token, `as=<whoami>` on every call (a `claude-code` token may act as any name; the hub refuses `as` from other clients). `archive` is the hub's mark-read; `read` does not mark anything, so "unread" keeps meaning "not acted on" for the stop hook. `thread` and `search` use the hub's endpoints and include sent mail; `read <id>` has no get-by-id, so it looks the id up in its thread. The inbox itself never contains sent mail and caps at 100. Do not add a local message cache; ask the hub for an endpoint. The hub returns 404 `unknown agent` for a name that has never called it, which is why `join` makes one best-effort, one-second `unread` call to register the worktree.

**Every send goes through the outbox, even when the hub is up.** `post` enqueues first, then flushes. The flush holds the `outbox` lease (`leases` table, 60 s, renewed per message) so one process sends, in id order; each row has a `client_id` the hub dedupes per sender, and `MarkSent` records the hub id with `WHERE sent_id IS NULL` in a transaction. Unreachable (network error, timeout, 5xx) and 401/403 leave the row queued and stop the flush; any other 4xx marks that row failed and moves on, so one bad message never blocks the queue. The command that queued a message deletes it again on a 4xx, so the user sees the error and nothing is retried behind their back. Any successful hub call (commands and hooks) flushes.

**Notices are high-water marks over hub message ids, advanced by a conditional UPDATE.** `agents.notified_id` (prompt and post-tool) and `agents.stop_id` (stop) hold the newest id announced, compared with the hub's `newest_id`. `ClaimNotice` runs `UPDATE ... SET col = ? WHERE name = ? AND col < ?` and only the process whose update changed a row speaks. Archiving the newest message lowers `newest_id`, which is not an arrival. Session start raises `notified_id` (`MarkAnnounced`) so mail it reported is not repeated. Schema 2 reset both marks because schema 1 held local message ids.

**Hooks ask the hub with a one-second deadline and a per-worktree throttle.** `agents.checked_at` is claimed with a conditional UPDATE (`ClaimCheck`): post-tool asks at most once per 60 s, and reads one agent row and returns in the common case; prompt and stop always ask. A timeout, a 5xx, a 401 or a network error is silence and exit 0. With no token, session-start shows one `systemMessage` and the other hooks say nothing.

**Identity comes from the worktree, not `$PWD`, and is computed without forking git.** `identity.Discover` walks up for `.git`, follows a `gitdir:` file and `commondir`, and resolves symlinks; it falls back to `git rev-parse` when `GIT_DIR`, `GIT_WORK_TREE` or `GIT_COMMON_DIR` is set or the walk finds nothing. Name is `<basename of the common dir's parent>-<basename of the top>`, sanitized byte by byte as `tr` did, so names match the shell version. The same name, lowercased, is the worktree's identity on the hub. A test compares it with `git rev-parse` on real repos and worktrees.

**The repo key is `<POSIX cksum of the common dir>-<repo>`.** Collision warnings and claims are scoped by it, so two clones with the same basename never warn each other. `identity.Cksum` must match `cksum(1)`; a test checks it against the system binary.

**Liveness is `agents.joined_at`, moved only by `join` and session start.** Sending must never touch it, or a mailed-to workspace never retires.

**Two horizons, not one.** `BoardAge` (2 days) decides who is on the roster; `StaleAge` (31 days) decides who gets retired. Collapsing them filled the twelve-line hook roster with workspaces abandoned weeks ago.

**`board` is ranked, and the hook must not re-sort it.** Same repo first, then status before bare name, then most recent join. A bare sibling worktree outranks a statused stranger.

**`status` is sanitized on write, byte-identical to the shell version.** It ends up inside hook JSON; sanitizing at the boundary lets every reader trust the column. It is also posted to the hub, best effort, and a hub failure never fails `status`.

**The hot path is the post-tool hook with no new mail.** It runs after every tool call in every session, through the launcher (`hooks.json` calls `bin/pigeonhole` and nothing else, so a version change always re-resolves the binary). The launcher's remembered path forks nothing: parameter expansion, the `read` builtin and `test -nt`; a test runs it with an empty PATH to keep it that way. It costs a second shell start (roughly 5 ms on macOS, where `/bin/sh` is a bash stub), which is the price of never running a stale binary. Do not add a fork before the `exec`. The hook opens the existing database, reads one agent row, makes a hub request at most once a minute (one second at most), writes at most a throttled session refresh, and writes one best-effort `hook_stats` upsert after its output (bounded by the 300 ms hook timeout; the hook-health metric is wanted, so keep it). Do not add work there that is not cheap; record anything else at the point it happens.

**Migration runs inside the schema transaction and never touches the old files.** Only a database at `user_version` 0 gets the legacy import: the first `Open` creates the schema and imports the board from `~/.pigeonhole/mail/` (worktrees, `.status`, retired boxes, sessions, `.touched` edit history) in the same `BEGIN IMMEDIATE`, so concurrent first runs import exactly once. Old local mail is not imported: it lives in the hub now. Later schema versions are stepwise (`upgrades[n]` takes n to n+1) and never re-import; schema 1 to 2 keeps the old `messages` table untouched for rollback. The first creation is also serialised across processes by an `flock` on `~/.pigeonhole/.init.lock` (taken only when the file is missing or `user_version` reads 0 from its header), and `open` retries `SQLITE_BUSY` with jitter for about 2 s: without both, twenty-odd processes on a fresh HOME can fail on the first statement after the WAL pragma.

**Deletion is scoped hard.** Sweep deletes events past 90 days, sent or refused outbox rows past 7 days, and expired bookkeeping (touched, warned, claims, hook stats, leases). A queued outbox row is never deleted at any age; stale worktrees are retired, not removed.

**Only the stdlib and modernc.org/sqlite.** Pure Go keeps `CGO_ENABLED=0` cross-compiles working from one runner. The hub client is `net/http`. Ideas may come from mcp_agent_mail_rust; its code may not, because its license has a rider.

## Dual packaging

One tree serves two specs. Do not generate one from the other.

- `plugin.json` at the root is [Agent Plugins 1.0.0](https://agent-plugins.org/) and its schema is **closed** — any top-level field outside `$schema, name, version, description, author, homepage, repository, license, keywords, extensions` is non-conformant, and CI fails on it. Client-specific data belongs under `extensions`.
- `.claude-plugin/plugin.json` and `.claude-plugin/marketplace.json` are Claude Code's.
- `skills/pigeonhole/SKILL.md` is at the path **both** specs discover. It exists once. Never copy it.
- Hooks are explicitly a client extension in the portable spec, so `hooks/hooks.json` serves Claude Code only. Other clients get no auto-join, which is why `AGENTS.md` tells an agent to run `join` itself. A change to session-start behaviour usually needs a matching line in AGENTS.md.

## Constraints

`bin/pigeonhole` (the launcher) is POSIX `sh` and runs under dash and bash-as-sh: no bashisms, no arrays, no `[[` (`test -nt` is the one non-POSIX test, which dash, bash and busybox all have). It resolves a binary in this order: an installed one (`~/.local/bin/pigeonhole`, else the first `pigeonhole` on PATH) whose `version` equals `plugin.json`'s, then a `go build` into `bin/.build/pigeonhole-<version>`, then nothing. It never downloads: a hook must not block or fetch code. `install.sh` is how a binary gets onto a machine without Go. Called as a hook the launcher exits 0 in every case; it builds in the background (a lock directory keeps hooks from starting one each), and only when there is neither a matching binary nor a usable Go does session-start print a `systemMessage` saying pigeonhole is inactive and which `install.sh` command to run. A failed build writes `bin/.build/failed` and is not retried for an hour, or until `go.mod` or a `.go` file is newer than the marker. `guard check` never builds either: no binary means exit 0.

The pre-commit guard fails open: `guard check` exits 3 for "claimed" and recovers panics; the generated script exits 1 only on 3 and 0 otherwise, so a crash, a missing binary or a failed build never blocks a commit.

Keep it one binary and one SQLite file. The hub is the only server, and it is someone else's: a change needing a daemon, another dependency, or a hub endpoint that does not exist yet is the wrong change here (ask the hub for the endpoint instead).

This repo is public. Examples use placeholder names (`api-dubai`, `web-castries`, `billing-accra-v2`, `PROJ-812`) — do not paste real workspace, repo, or ticket names into docs or tests.
