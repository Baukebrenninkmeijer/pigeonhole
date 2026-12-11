#!/bin/sh
# pigeonhole SessionEnd hook.
#
# A closed session stayed on the board for BOARD_DAYS, so the roster listed
# agents nobody was running and peers sent them notes expecting a reply.
# Ending a session backdates .joined past the roster horizon: it drops off
# the board at once but stays addressable, and its next session start
# re-joins it. The status file is left as it was.
#
# Several sessions can share one worktree. session-start creates one file per
# session id in .sessions/, and only the last one to end backdates .joined; otherwise the
# first to close would hide the others from the roster. With no session id
# in the input, it backdates unconditionally.

set -u

PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0
IN=$(cat)

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
BOX="$HOME/.pigeonhole/mail/$ME"
[ -f "$BOX/.joined" ] || exit 0

SID=$(printf '%s' "$IN" | grep -oE '"session_id"[ ]*:[ ]*"[^"]*"' | head -n 1 | sed 's/.*:[ ]*"//; s/"$//' | tr -c 'A-Za-z0-9\n-' '-')
if [ -n "$SID" ] && [ -d "$BOX/.sessions" ]; then
  rm -f "$BOX/.sessions/$SID"
  if find "$BOX/.sessions" -type f 2>/dev/null | grep -q .; then
    "$PG" log end 2>/dev/null
    exit 0
  fi
fi

OLD=$(date -v-3d +%Y%m%d%H%M 2>/dev/null || date -d '3 days ago' +%Y%m%d%H%M)
touch -t "$OLD" "$BOX/.joined"
"$PG" log end 2>/dev/null
exit 0
