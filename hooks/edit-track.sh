#!/bin/sh
# pigeonhole edit tracking, for PreToolUse and PostToolUse on file edits.
#
#   edit-track.sh warn     before an edit: tell the agent if a sibling worktree
#                          edited the same file in the last few hours
#   edit-track.sh record   after an edit: remember that this agent touched it
#
# Collisions used to be caught only if an agent chose to send a note, and
# agents rarely send. Recording every edit and checking before the next one
# catches the case pigeonhole exists for, two worktrees rewriting one module,
# with no effort from either agent.
#
# Warn only, never block: the other agent may be done, or the edit may be
# disjoint. Each peer's edit of a file is warned about once (.warned), and
# again only if that peer edits it again.

set -u

MODE=${1:-record}
PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0

IN=$(cat)
git rev-parse --git-dir >/dev/null 2>&1 || exit 0

# ponytail: string surgery, not a JSON parser, same as todo-status.sh. A path
# with an escaped quote in it is not tracked.
F=$(printf '%s' "$IN" | grep -oE '"(file_path|notebook_path)"[ ]*:[ ]*"[^"]*"' | head -n 1 | sed 's/.*:[ ]*"//; s/"$//')
[ -n "$F" ] || exit 0

if [ "$MODE" = record ]; then
  "$PG" touch "$F" >/dev/null 2>&1
  exit 0
fi

ME=$("$PG" whoami 2>/dev/null) || exit 0
BOX="$HOME/.pigeonhole/mail/$ME"
[ -d "$BOX" ] || exit 0

HITS=$("$PG" touched "$F" 2>/dev/null)
[ -n "$HITS" ] || exit 0

NOW=$(date +%s)
REL=$(basename "$F" | tr -c 'A-Za-z0-9._/\n-' '-')
MSG=""
TAB=$(printf '\t')
while IFS="$TAB" read -r peer at st; do
  [ -n "$peer" ] || continue
  # .touched is a peer's file: only a plain integer may reach the arithmetic.
  case "$at" in ''|*[!0-9]*) continue ;; esac
  key="$peer$TAB$F$TAB$at"
  grep -qxF "$key" "$BOX/.warned" 2>/dev/null && continue
  printf '%s\n' "$key" >> "$BOX/.warned"
  "$PG" log warn "$peer" 2>/dev/null
  # Peer names come off the filesystem; fold them to the safe set before they
  # go into JSON, as mail-notice.sh does for senders.
  spn=$(printf '%s' "$peer" | tr -c 'A-Za-z0-9._-' '-')
  MSG="${MSG:+$MSG; }$spn edited it $(( (NOW - at) / 60 )) min ago${st:+ (working on: $(printf '%s' "$st" | cut -c1-60))}"
done <<HITS_EOF
$HITS
HITS_EOF
[ -n "$MSG" ] || exit 0

printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"pigeonhole: another worktree of this repo is editing %s. %s. If your change could conflict, tell them before you continue: echo what you are changing | $HOME/.pigeonhole/bin/pigeonhole send <name>"}}\n' "$REL" "$MSG"
