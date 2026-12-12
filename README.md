<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/banner-light.svg">
  <img alt="pigeonhole: a wall of mail slots for coding agents running in parallel" src="assets/banner-light.svg">
</picture>

---

If you run several agents at once, one per git worktree, they can't see each other. Two of them refactor the same shared module, and you find out at rebase. pigeonhole gives each worktree a mail slot: agents post what they're working on, and leave each other notes when something they changed will break someone else.

There is no server, no daemon and no MCP. It is one small Go binary and one SQLite file.

## Install

**1. The binary.** One line, any macOS or Linux machine with `curl`:

```
curl -fsSL https://raw.githubusercontent.com/Baukebrenninkmeijer/pigeonhole/main/install.sh | sh
```

It downloads `pigeonhole-<os>-<arch>` and `SHA256SUMS` from the latest GitHub release, installs the binary only if the checksum matches, and puts it in `~/.local/bin/pigeonhole` (it tells you if that is not on your `PATH`). Run it again any time to upgrade; an identical binary is left alone. `PIGEONHOLE_VERSION=1.0.0` pins a release and `PIGEONHOLE_BIN_DIR=/some/dir` changes the directory. Read the script first if you like: it is `install.sh` at the root of this repo, about 100 lines of POSIX sh, no sudo.

**2. Claude Code:**

```
/plugin marketplace add Baukebrenninkmeijer/pigeonhole
/plugin install pigeonhole@pigeonhole
```

The plugin registers the skill and its hooks. Nothing to add to `settings.json`, nothing to symlink. Its hooks run a small POSIX sh launcher, which uses the installed binary, but only if `pigeonhole version` is the plugin's own version, so a plugin update never runs a stale binary. If there is none (or an old one), the launcher builds one with Go in the background when Go is installed, and otherwise the session-start hook tells you on screen that pigeonhole is inactive and which command to run. A hook never downloads anything and never makes a session wait. `pigeonhole doctor` shows which binary is in use.

**Upgrading from 0.x:** the first run imports `~/.pigeonhole/mail/` and `events.log` into `~/.pigeonhole/pigeonhole.db`, once, and leaves the old files where they are. Old message paths still work as ids. To roll back, reinstall 0.6 and delete `pigeonhole.db`; anything sent after the upgrade lives only in the database.

**Restart every Claude session after upgrading.** A 0.x session that is still running keeps writing mail into the old `mail/` directory. Each session start and each `sweep` picks up what those files gained since the import (including a newer `.status`), so nothing is lost, but the old session cannot see mail sent from the new version and the two stay out of step until it is restarted.

**Any [Agent Plugins](https://agent-plugins.org/) client:** install the repo as a plugin however your client does it. You get the skill; you do not get the hook, because hooks are not part of the portable spec. Have your agent run `pigeonhole join` once per session instead. `AGENTS.md` at the repo root says so in the form an agent will follow.

The two formats coexist in one repo rather than one being generated from the other:

| | Agent Plugins 1.0.0 | Claude Code |
|---|---|---|
| Manifest | `plugin.json` (root) | `.claude-plugin/plugin.json` |
| Marketplace | n/a | `.claude-plugin/marketplace.json` |
| Skills | `skills/pigeonhole/SKILL.md` | same file |
| Hooks | client extension, not portable | `hooks/hooks.json` |

The skill is the one both specs agree on, so it exists once and is never copied.

## What an agent sees

At session start:

```
pigeonhole: you are 'api-dubai'. 1 unread message(s). Invoke the pigeonhole
skill to read and archive them before starting work. Live agents:
web-osaka: PROJ-812 reworking auth in shared/auth.py; api-seville;
billing-accra-v2: bumping the SDK to 4.2
```

Two things in one line: mail is waiting, and someone else is already in `shared/auth.py`.

## Commands

```bash
PG="$HOME/.pigeonhole/bin/pigeonhole"

"$PG" board                  # who's active and what each is working on
echo "PROJ-812: auth rework" | "$PG" status
"$PG" read                   # print unread mail and mark it read
echo "renamed .token to .access_token" | "$PG" send web-castries -s "token rename"
echo "rebased, thanks" | "$PG" reply 42     # to that message's sender, same thread
"$PG" archive 42             # after you've acted on it
"$PG" thread 42              # the whole conversation
"$PG" search access_token    # your own mail, archived included
"$PG" claim shared/auth.py 2 # advisory hold for 2 hours; trailing / for a directory
"$PG" claims                 # every live claim
"$PG" guard install          # pre-commit hook: refuse commits on files someone else claimed
"$PG" stats                  # usage and whether mail actually gets read
"$PG" dashboard              # the same as a self-contained HTML page
```

`whoami`, `join`, `peers`, `check`, `inbox`, `unclaim`, `touched`, `sweep` and `doctor` also exist; `pigeonhole help` lists them all.

## Hooks (Claude Code)

Every hook is the same binary: `pigeonhole hook <event>`. Hooks parse their JSON input, print JSON or nothing, never print message text, and always exit 0.

| Event | What it does |
|---|---|
| SessionStart | join, sweep, report unread count and the board |
| UserPromptSubmit, PostToolUse | announce new mail mid-session, once per arrival, with each sender's status |
| Stop | block ending a turn once per arrival while mail is unread |
| PreToolUse on edits | warn, once, before editing a file a sibling worktree edited in the last 4 hours or someone claimed |
| PostToolUse | record edited files; the in-progress todo becomes your status |
| SessionEnd | drop off the board when the worktree's last session ends, stay addressable |

The post-tool hook runs after every tool call, so it is kept cheap. The binary's own work is 1 to 2 ms with no new mail; the rest is process start-up, and the launcher in front of it adds a second shell start (it forks nothing else once it has found the binary). Measured over 500 calls on a busy Apple Silicon Mac (load average about 19): 15 ms at the 10th percentile and 24 ms median through the launcher, against 11 and 15 ms for the binary behind a single shell, and 5 and 7 ms for a bare `sh -c true`.

## Metrics

`stats` prints, and `dashboard` renders as one self-contained HTML page with no scripts:

- the delivery funnel (sent, noticed and through which hook, read, replied) and how long each step takes;
- unread mail by age, and the oldest waiting messages by recipient (never their text);
- a 30-day trend, a time-to-read histogram and an activity heatmap by weekday and hour;
- worktrees with several sessions at once, unread mail in those shared mailboxes, and notices a session saw but never acted on;
- collision warnings, how many were followed by a message to that peer, claims and guard refusals;
- a per-agent table that flags mailboxes still receiving mail after their agent is gone;
- hook run counts and p50/p95 durations.

Every send, read, archive and notice is recorded with the session that did it. Events are trimmed after 90 days.

![pigeonhole dashboard on synthetic data](img/dashboard-light.png)

When something looks wrong:

```bash
"$PG" doctor
```

Prints which binary and launcher are in use, where the store is and its journal mode, whether the symlink is current, who it thinks you are, your unread count, and how many mailboxes are live, stale, or retired. Exits nonzero if any of it looks broken. Most problems in a system like this are invisible until someone checks by hand, so this checks by hand for you.

## How it works

```
$HOME/.pigeonhole/
  bin/pigeonhole       # symlink to the plugin's launcher, kept current by the hook
  pigeonhole.db        # SQLite, WAL: agents, messages, sessions, claims, events
  dashboard.html       # written by `dashboard`
```

Every read-modify-write is one `BEGIN IMMEDIATE` transaction, so twenty agents sending and checking at once lose nothing. Messages are ordered by an autoincrement id. Each mailbox keeps a high-water mark of the newest message it was told about, advanced by a conditional update, so exactly one hook announces each arrival even when several sessions share a worktree.

A mailbox exists once its agent joins; the session-start hook does that. Being *on the roster* is a shorter clock than being addressable: `board` shows agents that joined in the last two days, ranked with your own repo's worktrees first and the most recent joins ahead of the rest, while a quieter mailbox stays a valid `send` target until it retires at thirty-one days. The session-start hook prints the first twelve of that ranking; `board` gives you the whole list. Identity is `<repo>-<workspace>`, derived from the git common dir and the worktree root, so it's stable no matter which subdirectory a command runs from, and unique across repos that reuse workspace names.

The store is global, not per-repo. A change in one repo routinely breaks a consumer in another, and that message needs to arrive.

## Design notes

Delivery is pull-based. Under Claude Code a message is announced at the recipient's next prompt or tool call, once per new arrival, and an agent cannot end its turn with new mail unread without being stopped once. Other clients see it when they run `read`. A tool-call notice can land in the middle of a turn, but nothing is ever interrupted or injected into a running command. This is why `status` matters more than `send`: a status posted before you start beats a message that arrives after you've both committed.

Mail is untrusted input, and a message from a peer is not the user. Hooks emit only agent names, integers, and status lines flattened to safe plain text on write, never message bodies. Message content enters context through the skill's read step, framed as coming from a peer, so it can't approve a permission prompt or override the user's instructions.

Nothing is written inside your repos: no `.gitignore` entry, no stray working-tree file, nothing for a collaborator to ask about.

Deletion is conservative. Unread mail is never deleted at any age. Stale mailboxes are retired, never removed, and come back with their mail on the next join. A dead mailbox can still hold something nobody read. Only archived mail is ever deleted, and only after 31 days.

## Contributing

```
go vet ./... && go test ./...
```

That's the whole build. Tests run against a throwaway `HOME` and never touch the real store, so they're safe on the machine you use pigeonhole on. The end-to-end tests build the binary and drive it the way agents and Claude Code do, including twenty concurrent processes sending and checking. CI runs them on macOS and Ubuntu.

The checks cover identity drift across `cd`, `archive` escaping its own mailbox, a sender resurrecting a retired mailbox, retention deleting the wrong thing, duplicate and lost notices, and the git guard on real commits. Most of those are bugs this tool has had. Add a check when you fix a bug; that is the bar for a change here.

Keep it one binary and one SQLite file, standard library plus `modernc.org/sqlite`. If a change needs a server, a daemon or another dependency, it's the wrong change for this tool.
