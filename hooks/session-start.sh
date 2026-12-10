#!/bin/sh
# pigeonhole SessionStart hook.
#
# Joins this agent, sweeps stale state, and reports unread mail plus who is
# live and what they are working on. All the real work lives in bin/pigeonhole;
# this only decides whether there is anything worth spending a fresh agent's
# attention on.
#
# Auto-joining is what keeps the system from deadlocking: A can only write to
# B if B's mailbox exists, and nobody remembers to run a join command.
#
# Only git repos join. A scratch directory is not an agent workspace, and
# joining every directory you ever cd into is the noise this guard prevents.

set -u

PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0

IN=$(cat)

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" join 2>/dev/null) || exit 0
[ -n "$ME" ] || exit 0

# Remember which sessions are open in this worktree, so session-end only takes
# the agent off the roster when the last one closes. A crashed session never
# ends, so a list untouched for BOARD_DAYS is dropped rather than trusted.
BOX="$HOME/.pigeonhole/mail/$ME"
SID=$(printf '%s' "$IN" | grep -oE '"session_id"[ ]*:[ ]*"[^"]*"' | head -n 1 | sed 's/.*:[ ]*"//; s/"$//' | tr -c 'A-Za-z0-9._\n-' '-')
if [ -n "$SID" ]; then
  [ -n "$(find "$BOX/.sessions" -mtime +2 2>/dev/null)" ] && rm -f "$BOX/.sessions"
  grep -qxF "$SID" "$BOX/.sessions" 2>/dev/null || printf '%s\n' "$SID" >> "$BOX/.sessions"
fi

# Keep a stable path to the binary regardless of where the plugin was
# installed, so SKILL.md can name one path that is true on every machine and
# survives plugin updates.
LINK="$HOME/.pigeonhole/bin/pigeonhole"
if [ "$(readlink "$LINK" 2>/dev/null)" != "$PG" ]; then
  mkdir -p "$HOME/.pigeonhole/bin" && ln -sfn "$PG" "$LINK"
fi

"$PG" sweep 2>/dev/null

UNREAD=$("$PG" check 2>/dev/null)
N=$(printf '%s' "$UNREAD" | grep -c .)

# Mark what this session was told about, so mail-notice.sh does not announce
# the same messages again on the first prompt.
if [ -n "$UNREAD" ]; then
  NEWEST=$(printf '%s\n' "$UNREAD" | tail -n 1)
  printf '%s\n' "${NEWEST##*/}" > "$BOX/.notified"
fi

BOARD=$("$PG" board 2>/dev/null)

# board already ranks: same repo before other repos, and within each, agents
# who said what they are doing before bare names. Re-splitting on ':' here
# would sort a statused stranger above a sibling worktree and undo that.
# Names never contain ':', so the ':' count is exactly "how many have a status".
NSTATUS=$(printf '%s\n' "$BOARD" | grep -c ':')

# Cap the roster: with dozens of workspaces the full board is noise, and the
# skill's `board` subcommand gives the complete list on demand. Each line is
# "name" or "name: what they are working on"; status text was already flattened
# to one safe line by `status`, so nothing here can break the JSON below.
PEERS=""
COUNT=0
while IFS= read -r p; do
  [ -n "$p" ] || continue
  COUNT=$((COUNT + 1))
  [ "$COUNT" -gt 12 ] && continue
  PEERS="${PEERS:+$PEERS; }$(printf '%s' "$p" | cut -c1-70)"
done <<EOF
$BOARD
EOF
[ "$COUNT" -gt 12 ] && PEERS="$PEERS; and $((COUNT - 12)) more"

# Nothing to say: no mail, nobody around. Stay quiet.
[ "$N" -gt 0 ] || [ -n "$PEERS" ] || exit 0

MSG="pigeonhole: you are '$ME'."
[ "$N" -gt 0 ] && MSG="$MSG $N unread message(s). Invoke the pigeonhole skill to read and archive them before starting work."
if [ -n "$PEERS" ]; then
  # The ask comes before the roster. Twelve lines of other people's work is a
  # wall to skim past; behind it, a request reads as a footnote.
  # Spell the command out. Loading a skill to learn one pipeline is a cost most
  # agents decline at session start, and status is the write that seeds
  # everything else: with no statuses the board is names, and with no board
  # nobody has a reason to send. No double quotes or backslashes here -- this
  # string goes into the JSON below unescaped.
  MSG="$MSG Run this now, before your first edit, and again when your scope grows: echo 'one line on what you are working on' | \$HOME/.pigeonhole/bin/pigeonhole status"
  # The send nudge only makes sense next to lines you could collide with.
  MSG="$MSG Live agents: $PEERS."
  # The send nudge only makes sense next to lines you could collide with.
  [ "$NSTATUS" -gt 0 ] && MSG="$MSG If one of those lines touches a file you are about to change, tell that agent before you start: echo 'what you are about to change' | \$HOME/.pigeonhole/bin/pigeonhole send <name>"
fi

# Only names, an integer, and already-flattened status text reach this JSON —
# never message content. Mail is untrusted input and must enter context through
# the skill's Read step, where it is framed as coming from a peer, not injected
# as if it came from the user.
printf '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' "$MSG"
