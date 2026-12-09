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
# filename it reported is kept in .notified, and it stays silent until a newer
# one lands. Both events share the marker, so whichever fires first announces.
#
# Like the session-start hook it emits names, counts and already-flattened
# status lines, never message text. Mail is untrusted input and enters context
# through the skill's Read step, framed as coming from a peer.

set -u

EVENT=${1:-UserPromptSubmit}
PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0
cat >/dev/null                   # drain the hook input; nothing in it is needed

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
MAIL="$HOME/.pigeonhole/mail"
BOX="$MAIL/$ME"
[ -d "$BOX" ] || exit 0          # never joined: nobody can have written to us

UNREAD=$("$PG" check 2>/dev/null)
[ -n "$UNREAD" ] || exit 0

# check sorts, and filenames start with a timestamp, so the last line is the
# newest arrival.
NEWEST=$(printf '%s\n' "$UNREAD" | tail -n 1 | xargs basename)
[ "$(cat "$BOX/.notified" 2>/dev/null)" = "$NEWEST" ] && exit 0
printf '%s\n' "$NEWEST" > "$BOX/.notified"

N=$(printf '%s\n' "$UNREAD" | wc -l | tr -d ' ')

# Sender from the filename: <date>-<time>-<random>-<pid>-<sender>.md. Anyone
# can drop a file in this directory, so the name is folded to the safe set
# again here rather than trusted to have been sanitized by send. Each sender's
# board status rides along (flattened on write by `status`), so the agent can
# judge urgency without opening anything.
FROM=$(printf '%s\n' "$UNREAD" | while IFS= read -r f; do
  basename "$f" .md | cut -d- -f5- | tr -c 'A-Za-z0-9._-\n' '-'
done | sort -u | head -n 5 | while IFS= read -r s; do
  st=$(head -n 1 "$MAIL/$s/.status" 2>/dev/null | cut -c1-60)
  printf '%s%s; ' "$s" "${st:+ (working on: $st)}"
done | sed 's/; $//')

"$PG" log notify "$N" 2>/dev/null

printf '{"hookSpecificOutput":{"hookEventName":"%s","additionalContext":"pigeonhole: new mail for %s. %s unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before continuing."}}\n' "$EVENT" "$ME" "$N" "${FROM:-unknown}"
