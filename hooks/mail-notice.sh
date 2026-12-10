#!/bin/sh
# pigeonhole new-mail notice, for UserPromptSubmit and PostToolUse.
#
#   mail-notice.sh <HookEventName>
#
# The session-start hook only sees mail that was waiting when the session
# began. A long-running session never starts again, so a note sent to it an
# hour in sat unread until the agent happened to run `check`. This looks again
# on every prompt and after every tool call. The tool-call half is what reaches
# an agent working on its own: it may not see a prompt for an hour.
#
# It speaks once per new arrival, not once per call: the newest unread
# filename it reported is kept in .notified, and it stays silent until an
# unread one sorts after it. (Not "differs from": archiving the newest while an
# older one stays unread must not re-announce.) Both events share the marker,
# so whichever fires first announces. It runs after every tool call, so the
# common case, nothing newer than the marker, is settled with one find.
#
# Like the session-start hook it emits names, counts and already-flattened
# status lines, never message text. Mail is untrusted input and enters context
# through the skill's Read step, framed as coming from a peer.

set -u

EVENT=${1:-UserPromptSubmit}
PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0
IN=$(cat)                        # drain the hook input
# A subagent's tool calls fire this hook too, and its context is not the one
# that should be told. Announcing there would also use up the marker.
printf '%s' "$IN" | grep -q '"agent_id"' && exit 0

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
MAIL="$HOME/.pigeonhole/mail"
BOX="$MAIL/$ME"
[ -d "$BOX" ] || exit 0          # never joined: nobody can have written to us

# Fast path: no message newer than the marker, nothing to announce.
if [ -f "$BOX/.notified" ] &&
   [ -z "$(find "$BOX" -maxdepth 1 -name '*.md' -newer "$BOX/.notified" 2>/dev/null)" ]; then
  exit 0
fi

# Same listing as `check`, without the extra whoami it costs. Filenames start
# with a timestamp, so the last line is the newest arrival.
UNREAD=$(find "$BOX" -maxdepth 1 -name '*.md' 2>/dev/null | sort)
[ -n "$UNREAD" ] || exit 0

NEWEST=$(printf '%s\n' "$UNREAD" | tail -n 1)
NEWEST=${NEWEST##*/}
LAST=$(cat "$BOX/.notified" 2>/dev/null)
if [ -n "$LAST" ]; then
  [ "$LAST" != "$NEWEST" ] &&
    [ "$(printf '%s\n%s\n' "$LAST" "$NEWEST" | LC_ALL=C sort | tail -n 1)" = "$NEWEST" ] || exit 0
fi
printf '%s\n' "$NEWEST" > "$BOX/.notified"

N=$(printf '%s\n' "$UNREAD" | wc -l | tr -d ' ')

# Sender from the filename: <date>-<time>-<random>-<pid>-<sender>.md. Anyone
# can drop a file in this directory, so the name is folded to the safe set
# again here rather than trusted to have been sanitized by send. Each sender's
# board status rides along (flattened on write by `status`), so the agent can
# judge urgency without opening anything.
FROM=$(printf '%s\n' "$UNREAD" | while IFS= read -r f; do
  basename "$f" .md | cut -d- -f5- | tr -c 'A-Za-z0-9._\n-' '-'
done | sort -u | head -n 5 | while IFS= read -r s; do
  st=$(head -n 1 "$MAIL/$s/.status" 2>/dev/null | cut -c1-60)
  printf '%s%s; ' "$s" "${st:+ (working on: $st)}"
done | sed 's/; $//')

"$PG" log notify "$N" 2>/dev/null

printf '{"hookSpecificOutput":{"hookEventName":"%s","additionalContext":"pigeonhole: new mail for %s. %s unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before continuing."}}\n' "$EVENT" "$ME" "$N" "${FROM:-unknown}"
