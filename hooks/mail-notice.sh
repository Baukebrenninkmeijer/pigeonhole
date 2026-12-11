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
# It speaks once per new arrival, not once per call: the sorted list of unread
# filenames it has reported is kept in .notified, and it stays silent until an
# unread one is not on that list. (A set, not a high-water name: a message that
# sorts before an announced one still counts, and archiving one never
# re-announces the rest.) Both events share the marker, so whichever fires
# first announces. It runs after every tool call, so the common case, nothing
# newer than the marker, is settled with one find. It also touches this
# session's file in .sessions/, which keeps a long session from looking crashed.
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

if [ -d "$BOX/.sessions" ]; then
  case "$IN" in *'"session_id"'*)
    SID=$(printf '%s' "$IN" | grep -oE '"session_id"[ ]*:[ ]*"[^"]*"' | head -n 1 | sed 's/.*:[ ]*"//; s/"$//' | tr -c 'A-Za-z0-9\n-' '-')
    [ -n "$SID" ] && touch "$BOX/.sessions/$SID" 2>/dev/null ;;
  esac
fi

# Fast path: no message newer than the marker, nothing to announce.
if [ -f "$BOX/.notified" ] &&
   [ -z "$(find "$BOX" -maxdepth 1 -name '*.md' -newer "$BOX/.notified" 2>/dev/null)" ]; then
  exit 0
fi

# Same listing as `check`, without the extra whoami it costs. Filenames start
# with a timestamp, so the last line is the newest arrival.
UNREAD=$(find "$BOX" -maxdepth 1 -name '*.md' 2>/dev/null | LC_ALL=C sort)
# Dates the marker to the earlier of now and the newest message. A message with
# a future mtime must not push the marker ahead of mail that arrives later.
# Does nothing when there is no marker to refresh.
date_marker_() {
  [ -f "$BOX/.notified" ] || return 0
  touch "$BOX/.notified" 2>/dev/null
  NEWEST=$(printf '%s\n' "$UNREAD" | tr '\n' '\0' | xargs -0 ls -t 2>/dev/null | head -n 1)
  [ -n "$NEWEST" ] || return 0
  [ "$NEWEST" -nt "$BOX/.notified" ] || touch -r "$NEWEST" "$BOX/.notified" 2>/dev/null
}

[ -n "$UNREAD" ] || { date_marker_; exit 0; }

CUR=$(printf '%s\n' "$UNREAD" | sed 's|.*/||')
SEEN="$BOX/.notified"; [ -f "$SEEN" ] || SEEN=/dev/null
[ -n "$(printf '%s\n' "$CUR" | LC_ALL=C comm -13 "$SEEN" -)" ] || { date_marker_; exit 0; }
printf '%s\n' "$CUR" > "$BOX/.notified"
# Date the marker to the newest listed message, so one that landed between the
# listing and this write is still newer than it on the next call.
date_marker_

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
