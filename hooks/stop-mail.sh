#!/bin/sh
# pigeonhole Stop hook.
#
# AGENTS.md asks agents to run `check` before reporting a task finished. Most
# do not: two thirds of the mail on one real machine was never archived. This
# makes it structural. If unread mail is waiting when the agent tries to end
# its turn, the stop is blocked once and the agent is told to read it.
#
# Once per arrival, tracked in .stopblocked, so an agent that reads a message
# and decides to leave it unread is not trapped in a loop. stop_hook_active is
# Claude Code's own loop guard: it is true when this stop was already forced
# to continue by a Stop hook, and then we never block again.

set -u

PG="$(cd "$(dirname "$0")/../bin" 2>/dev/null && pwd)/pigeonhole"
[ -x "$PG" ] || exit 0

IN=$(cat)
printf '%s' "$IN" | grep -q '"stop_hook_active"[ ]*:[ ]*true' && exit 0

git rev-parse --git-dir >/dev/null 2>&1 || exit 0

ME=$("$PG" whoami 2>/dev/null) || exit 0
BOX="$HOME/.pigeonhole/mail/$ME"
[ -d "$BOX" ] || exit 0

UNREAD=$("$PG" check 2>/dev/null)
[ -n "$UNREAD" ] || exit 0

NEWEST=$(printf '%s\n' "$UNREAD" | tail -n 1)
NEWEST=${NEWEST##*/}
# Block only when something unread sorts after the marker; archiving the newest
# while an older message stays unread is not a new arrival.
LAST=$(cat "$BOX/.stopblocked" 2>/dev/null)
if [ -n "$LAST" ]; then
  [ "$LAST" != "$NEWEST" ] &&
    [ "$(printf '%s\n%s\n' "$LAST" "$NEWEST" | LC_ALL=C sort | tail -n 1)" = "$NEWEST" ] || exit 0
fi
printf '%s\n' "$NEWEST" > "$BOX/.stopblocked"

N=$(printf '%s\n' "$UNREAD" | wc -l | tr -d ' ')
"$PG" log block "$N" 2>/dev/null

printf '{"decision":"block","reason":"pigeonhole: %s unread message(s) from other agents are waiting. Invoke the pigeonhole skill, read and archive them, and act on anything that changes your work before finishing."}\n' "$N"
