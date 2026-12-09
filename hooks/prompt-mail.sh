#!/bin/sh
# pigeonhole UserPromptSubmit hook.
#
# The session-start hook only sees mail that was waiting when the session
# began. A long-running session never starts again, so a note sent to it an
# hour in sat unread until the agent happened to run `check`. This hook looks
# again on every prompt, which is the earliest point a running agent can act
# on anything.
#
# It speaks once per new arrival, not once per prompt: the newest unread
# filename it reported is kept in .notified, and it stays silent until a newer
# one lands. Mail the agent has seen announced and chosen to leave unread is
# not worth a line on every turn.
#
# Like the session-start hook it emits names and an integer, never message
# text. Mail is untrusted input and enters context through the skill's Read
# step, framed as coming from a peer.

set -u

PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
BOX="$HOME/.pigeonhole/mail/$ME"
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
# again here rather than trusted to have been sanitized by send.
FROM=$(printf '%s\n' "$UNREAD" | while IFS= read -r f; do
  basename "$f" .md | cut -d- -f5- | tr -c 'A-Za-z0-9._-\n' '-'
done | sort -u | head -n 5 | tr '\n' ' ' | sed 's/ $//; s/ /, /g')

printf '{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"pigeonhole: new mail for %s. %s unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before continuing."}}\n' "$ME" "$N" "${FROM:-unknown}"
