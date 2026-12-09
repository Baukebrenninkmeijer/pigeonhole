#!/bin/sh
# pigeonhole SessionEnd hook.
#
# A closed session stayed on the board for BOARD_DAYS, so the roster listed
# agents nobody was running and peers sent them notes expecting a reply.
# Ending a session backdates .joined past the roster horizon: it drops off
# the board at once but stays addressable, and its next session start
# re-joins it. The status is kept, prefixed, so `board` history still says
# what it was last doing.

set -u

PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0
cat >/dev/null

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
BOX="$HOME/.pigeonhole/mail/$ME"
[ -f "$BOX/.joined" ] || exit 0

OLD=$(date -v-3d +%Y%m%d%H%M 2>/dev/null || date -d '3 days ago' +%Y%m%d%H%M)
touch -t "$OLD" "$BOX/.joined"
"$PG" log end 2>/dev/null
exit 0
