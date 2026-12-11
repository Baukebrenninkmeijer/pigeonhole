#!/bin/sh
# Regression checks for bin/pigeonhole. Runs against a throwaway HOME in a temp
# dir — it never reads or writes the real $HOME/.pigeonhole.
#
#   sh test.sh
#
# Only covers behaviour that has actually broken: identity drift across cwd,
# archive escaping its own mailbox, liveness forgeable by a sender, and the
# retention rules around deleting mail.

set -u

PG=$(cd "$(dirname "$0")" && pwd)/bin/pigeonhole
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAILED=0

ok()   { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n     %s\n' "$1" "$2"; FAILED=1; }
is()   { [ "$2" = "$3" ] && ok "$1" || fail "$1" "expected '$3', got '$2'"; }

# Two worktrees of one repo, plus a second repo, all under a fake HOME.
export HOME="$TMP/home"
mkdir -p "$HOME"
for r in alpha beta; do
  mkdir -p "$TMP/$r" && (cd "$TMP/$r" && git init -q . && git commit -q --allow-empty -m init)
done
mkdir -p "$TMP/alpha/docs"

A="cd $TMP/alpha && $PG"
B="cd $TMP/beta && $PG"
M="$HOME/.pigeonhole/mail"

sh -n "$PG" || fail "syntax" "bin/pigeonhole does not parse"

eval "$A join" >/dev/null
eval "$B join" >/dev/null

# Identity is the worktree, not the cwd: a subdirectory must not fork a mailbox.
is "whoami at repo root" "$(eval "$A whoami")" "alpha-alpha"
is "whoami in subdir"    "$(cd "$TMP/alpha/docs" && sh "$PG" whoami)" "alpha-alpha"

# archive is confined to your own unread mail.
echo "hi" | eval "$B send alpha-alpha" >/dev/null
MSG=$(eval "$A check")
[ -n "$MSG" ] && ok "send delivers" || fail "send delivers" "alpha has no unread mail"

echo x > "$TMP/outside.md"
eval "$A archive $TMP/outside.md" 2>/dev/null && \
  fail "archive refuses foreign path" "moved a file from outside the mailbox" || \
  ok "archive refuses foreign path"
[ -f "$TMP/outside.md" ] || fail "archive refuses foreign path" "outside.md was moved anyway"

echo y | eval "$A send beta-beta" >/dev/null
STOLEN=$(eval "$B check")
eval "$A archive $STOLEN" 2>/dev/null && \
  fail "archive refuses a peer's mail" "took another agent's unread message" || \
  ok "archive refuses a peer's mail"
[ -f "$STOLEN" ] || fail "archive refuses a peer's mail" "peer's message vanished"

eval "$A archive $MSG" 2>/dev/null && ok "archive accepts own mail" \
  || fail "archive accepts own mail" "refused a path check printed"

# Liveness is .joined only — a sender must not resurrect a stale mailbox.
touch -t 202001010000 "$M/beta-beta/.joined"
eval "$A peers" | grep -q beta-beta && \
  fail "stale peer hidden" "beta-beta still listed as live" || ok "stale peer hidden"
echo z | eval "$A send beta-beta" >/dev/null
eval "$A peers" | grep -q beta-beta && \
  fail "send does not fake liveness" "sending mail made beta-beta look live" || \
  ok "send does not fake liveness"

# status is flattened to one safe line (it ends up inside the hook's JSON).
printf 'on "auth"\\stuff\nsecond line\n' | eval "$A status" >/dev/null
S=$(cat "$M/alpha-alpha/.status")
is "status is one safe line" "$S" "on authstuff"
eval "$B board" | grep -q "alpha-alpha: on authstuff$" \
  && ok "board shows peer status" || fail "board shows peer status" "not in board output"

# Retention: old archived mail goes, unread mail never does, mailboxes move.
UNREAD="$M/alpha-alpha/old-unread.md"
ARCH="$M/alpha-alpha/read/old-archived.md"
KEEP="$M/alpha-alpha/read/keep.txt"
touch "$UNREAD" "$ARCH" "$KEEP"
touch -t 202001010000 "$UNREAD" "$ARCH" "$KEEP"
eval "$A sweep"
[ -f "$UNREAD" ] && ok "old unread mail kept" || fail "old unread mail kept" "deleted"
[ -f "$ARCH" ] && fail "old archived mail deleted" "still present" || ok "old archived mail deleted"
[ -f "$KEEP" ] && ok "non-md in read/ kept" || fail "non-md in read/ kept" "deleted"
[ -d "$M/.retired/beta-beta" ] \
  && ok "stale mailbox retired, not deleted" \
  || fail "stale mailbox retired, not deleted" "beta-beta is not in .retired/"
[ -n "$(find "$M/.retired/beta-beta" -maxdepth 1 -name '*.md')" ] \
  && ok "retired mailbox keeps its unread mail" \
  || fail "retired mailbox keeps its unread mail" "mail lost on retire"

# Two horizons: quiet for BOARD_DAYS drops you off the roster, quiet for
# STALE_DAYS retires you. A mailbox between the two must stay addressable, or
# you cannot hand work to an agent who has not been back yet today.
FIVED=$(date -v-5d +%Y%m%d%H%M 2>/dev/null || date -d '5 days ago' +%Y%m%d%H%M)
mkdir -p "$M/quiet-quiet/read" && touch -t "$FIVED" "$M/quiet-quiet/.joined"
eval "$A peers" | grep -q quiet-quiet \
  && fail "quiet mailbox off the roster" "listed a peer last seen 5 days ago" \
  || ok "quiet mailbox off the roster"
eval "$A sweep"
[ -d "$M/quiet-quiet" ] && ok "quiet mailbox not retired" \
  || fail "quiet mailbox not retired" "sweep retired a mailbox inside STALE_DAYS"
echo q | eval "$A send quiet-quiet" >/dev/null \
  && ok "quiet mailbox still addressable" \
  || fail "quiet mailbox still addressable" "send refused an off-roster mailbox"
rm -rf "$M/quiet-quiet"

# Two peers in another repo for the hook to report: one with a status, one
# without. gamma is touched first, so recency alone would lead with delta.
for p in gamma-gamma delta-delta; do mkdir -p "$M/$p/read" && touch "$M/$p/.joined"; done
echo "rewriting shared/auth.py" > "$M/gamma-gamma/.status"

# The hook must emit exactly one line of valid JSON, and must not leak message text.
HOOK=$(cd "$TMP/alpha" && sh "$(dirname "$PG")/../hooks/session-start.sh")
printf '%s' "$HOOK" | python3 -c 'import json,sys; json.loads(sys.stdin.read())' 2>/dev/null \
  && ok "hook emits valid JSON" || fail "hook emits valid JSON" "$HOOK"
[ -L "$HOME/.pigeonhole/bin/pigeonhole" ] && ok "hook links bin/pigeonhole" \
  || fail "hook links bin/pigeonhole" "symlink not created"

# Within one repo tier a bare name is nothing to collide with, so the statused
# peer leads or the 12-line cap spends itself on names.
printf '%s' "$HOOK" | grep -q 'gamma-gamma: rewriting shared/auth.py; delta-delta' \
  && ok "hook lists statused peers first" \
  || fail "hook lists statused peers first" "$HOOK"

# But a sibling worktree of your own repo outranks a statused stranger: it is
# the one you can actually collide with. alpha-sibling has no status at all and
# still has to come before gamma-gamma, which does.
mkdir -p "$M/alpha-sibling/read" && touch "$M/alpha-sibling/.joined"
printf '%s' "$(cd "$TMP/alpha" && sh "$(dirname "$PG")/../hooks/session-start.sh")" \
  | grep -q 'alpha-sibling.*gamma-gamma' \
  && ok "same repo outranks a status" \
  || fail "same repo outranks a status" "gamma-gamma came first"
rm -rf "$M/alpha-sibling"

# With nothing else to break the tie, the roster is most recently joined
# first. delta sorts first alphabetically and is the older join, so only real
# mtime ordering puts gamma on top. Distinct timestamps, not two touches in
# the same second: ls -t breaks ties however it likes.
rm -f "$M/gamma-gamma/.status"
TENH=$(date -v-10H +%Y%m%d%H%M 2>/dev/null || date -d '10 hours ago' +%Y%m%d%H%M)
touch -t "$TENH" "$M/delta-delta/.joined" && touch "$M/gamma-gamma/.joined"
eval "$A peers" | head -n 1 | grep -q gamma-gamma \
  && ok "roster leads with the most recent join" \
  || fail "roster leads with the most recent join" "$(eval "$A peers" | head -n 1)"
touch "$M/delta-delta/.joined"
echo "rewriting shared/auth.py" > "$M/gamma-gamma/.status"

# Both nudges must be runnable lines, not a pointer at the skill.
printf '%s' "$HOOK" | grep -q "echo 'one line on what you are working on' | .HOME/.pigeonhole/bin/pigeonhole status" \
  && ok "hook spells out the status command" || fail "hook spells out the status command" "$HOOK"
printf '%s' "$HOOK" | grep -q 'pigeonhole send <name>' \
  && ok "hook nudges send when a peer has a status" \
  || fail "hook nudges send when a peer has a status" "$HOOK"

# With nobody statused there is nothing to collide with, so no send nudge.
rm -f "$M/gamma-gamma/.status"
printf '%s' "$(cd "$TMP/alpha" && sh "$(dirname "$PG")/../hooks/session-start.sh")" \
  | grep -q 'pigeonhole send <name>' \
  && fail "hook omits send nudge with no statuses" "nudged send at an empty board" \
  || ok "hook omits send nudge with no statuses"

# The todo hook is what actually fills the board: agents do not post their own
# status when asked, but they do write todo lists, so the in-progress item is
# the status. Agent-authored, and it moves when the work moves.
TH="$(dirname "$PG")/../hooks/todo-status.sh"
TODOS='{"tool_name":"TodoWrite","tool_input":{"todos":[{"content":"Read the auth module","status":"completed"},{"content":"Rewrite \\"validate_token\\" in shared/auth.py","status":"in_progress"},{"content":"Run the tests","status":"pending"}]}}'
rm -f "$M/alpha-alpha/.status"
OUT=$(cd "$TMP/alpha" && printf '%s' "$TODOS" | sh "$TH")
is "todo hook writes the in-progress item" "$(cat "$M/alpha-alpha/.status" 2>/dev/null)" \
   "Rewrite validate_token in shared/auth.py"
is "todo hook stays silent" "$OUT" ""

# A finished list has nothing in progress, and must not blank a live status.
(cd "$TMP/alpha" && printf '{"tool_input":{"todos":[{"content":"Run the tests","status":"completed"}]}}' | sh "$TH")
is "todo hook keeps the last status when nothing is in progress" \
   "$(cat "$M/alpha-alpha/.status" 2>/dev/null)" "Rewrite validate_token in shared/auth.py"

# Outside a git repo there is no agent to speak for.
rm -f "$M/alpha-alpha/.status"
(cd "$TMP" && printf '%s' "$TODOS" | sh "$TH")
[ -f "$M/alpha-alpha/.status" ] && fail "todo hook needs a git repo" "wrote a status from outside one" \
  || ok "todo hook needs a git repo"

# The prompt hook tells a running session about mail that arrived after it
# started, once per arrival, and never leaks the body.
PH="$(dirname "$PG")/../hooks/mail-notice.sh"
for f in $(eval "$A check"); do eval "$A archive $f"; done
rm -f "$M/alpha-alpha/.notified"
is "prompt hook silent with no mail" "$(cd "$TMP/alpha" && sh "$PH" </dev/null)" ""
echo "secret body text" | eval "$B send alpha-alpha" >/dev/null
OUT=$(cd "$TMP/alpha" && sh "$PH" </dev/null)
printf '%s' "$OUT" | python3 -c 'import json,sys; json.loads(sys.stdin.read())' 2>/dev/null \
  && ok "prompt hook emits valid JSON" || fail "prompt hook emits valid JSON" "$OUT"
printf '%s' "$OUT" | grep -q '1 unread message(s) from beta-beta' \
  && ok "prompt hook names count and sender" || fail "prompt hook names count and sender" "$OUT"
printf '%s' "$OUT" | grep -q 'secret' \
  && fail "prompt hook hides message text" "$OUT" || ok "prompt hook hides message text"
is "prompt hook says it once" "$(cd "$TMP/alpha" && sh "$PH" </dev/null)" ""
sleep 1   # filenames sort by second; a same-second send could sort before the first
echo again | eval "$B send alpha-alpha" >/dev/null
(cd "$TMP/alpha" && sh "$PH" </dev/null) | grep -q '2 unread' \
  && ok "prompt hook speaks again on a new arrival" \
  || fail "prompt hook speaks again on a new arrival" "silent after a second message"
rm -f "$M/alpha-alpha/.notified"
(cd "$TMP/alpha" && sh "$(dirname "$PG")/../hooks/session-start.sh" </dev/null) >/dev/null
is "session start marks mail as announced" "$(cd "$TMP/alpha" && sh "$PH" </dev/null)" ""
for f in $(eval "$A check"); do eval "$A archive $f"; done

# The same notice after a tool call, under that event's name, sharing the marker.
eval "$B join" >/dev/null     # the retention checks above retired beta
echo third | eval "$B send alpha-alpha" >/dev/null
OUT=$(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse)
printf '%s' "$OUT" | grep -q '"hookEventName":"PostToolUse"' \
  && ok "tool-call notice uses its own event name" || fail "tool-call notice uses its own event name" "$OUT"
is "prompt notice does not repeat a tool-call notice" "$(cd "$TMP/alpha" && echo '{}' | sh "$PH" </dev/null)" ""
echo "fixing the auth tests" > "$M/beta-beta/.status"
sleep 1; echo fourth | eval "$B send alpha-alpha" >/dev/null
(cd "$TMP/alpha" && echo '{}' | sh "$PH" </dev/null) | grep -q 'beta-beta (working on: fixing the auth tests)' \
  && ok "notice carries the sender's status" || fail "notice carries the sender's status" "no status in notice"

# Stop: block once per arrival while mail is unread, never under the loop guard.
SH="$(dirname "$PG")/../hooks/stop-mail.sh"
OUT=$(cd "$TMP/alpha" && echo '{"stop_hook_active":false}' | sh "$SH")
printf '%s' "$OUT" | grep -q '"decision":"block"' \
  && ok "stop blocks with unread mail" || fail "stop blocks with unread mail" "$OUT"
is "stop blocks once per arrival" "$(cd "$TMP/alpha" && echo '{"stop_hook_active":false}' | sh "$SH")" ""
sleep 1; echo fifth | eval "$B send alpha-alpha" >/dev/null
is "stop never blocks under the loop guard" "$(cd "$TMP/alpha" && echo '{"stop_hook_active":true}' | sh "$SH")" ""
for f in $(eval "$A check"); do eval "$A archive $f"; done
is "stop lets an empty inbox finish" "$(cd "$TMP/alpha" && echo '{}' | sh "$SH")" ""

# reply goes to the from: line of the message it answers.
echo "question" | eval "$B send alpha-alpha" >/dev/null
Q=$(eval "$A check")
echo "answer" | eval "$A reply $Q" >/dev/null
eval "$B check" | grep -q 'alpha-alpha.md$' && ok "reply reaches the sender" || fail "reply reaches the sender" "nothing in beta's inbox"
eval "$A archive $Q"; for f in $(eval "$B check"); do eval "$B archive $f"; done

# Archiving the newest message while an older one stays unread is not a new
# arrival: neither the notice nor the stop block may fire again.
for f in $(eval "$A check"); do eval "$A archive $f"; done
rm -f "$M/alpha-alpha/.notified" "$M/alpha-alpha/.stopblocked"
echo older | eval "$B send alpha-alpha" >/dev/null
sleep 1; echo newer | eval "$B send alpha-alpha" >/dev/null
# A subagent's tool call must not announce, nor use up the marker.
is "notice stays silent for a subagent" "$(cd "$TMP/alpha" && echo '{"agent_id":"sub1"}' | sh "$PH" PostToolUse)" ""
(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse) | grep -q '2 unread' \
  && ok "notice fires after a subagent was skipped" || fail "notice fires after a subagent was skipped" "silent"
(cd "$TMP/alpha" && echo '{}' | sh "$SH") | grep -q '"decision":"block"' \
  && ok "stop blocks on the pair" || fail "stop blocks on the pair" "did not block"
eval "$A archive $(eval "$A check" | tail -n 1)"
is "notice silent after archiving the newest" "$(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse)" ""
is "stop silent after archiving the newest" "$(cd "$TMP/alpha" && echo '{}' | sh "$SH")" ""
sleep 1; echo newest | eval "$B send alpha-alpha" >/dev/null
(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse) | grep -q '2 unread' \
  && ok "notice fires for a genuinely newer message" || fail "notice fires for a genuinely newer message" "silent"
for f in $(eval "$A check"); do eval "$A archive $f"; done

# A message whose name sorts before one already announced is still an arrival.
rm -f "$M/alpha-alpha/.notified" "$M/alpha-alpha/.stopblocked"
echo first | eval "$B send alpha-alpha" >/dev/null
(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse) | grep -q '1 unread' \
  && ok "notice announces the first message" || fail "notice announces the first message" "silent"
(cd "$TMP/alpha" && echo '{}' | sh "$SH") | grep -q '"decision":"block"' \
  && ok "stop blocks on the first message" || fail "stop blocks on the first message" "did not block"
sleep 1; echo early > "$M/alpha-alpha/19990101-000000-0-1-beta-beta.md"
(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse) | grep -q '2 unread' \
  && ok "notice announces a message that sorts earlier" || fail "notice announces a message that sorts earlier" "silent"
(cd "$TMP/alpha" && echo '{}' | sh "$SH") | grep -q '"decision":"block"' \
  && ok "stop blocks on a message that sorts earlier" || fail "stop blocks on a message that sorts earlier" "did not block"
is "notice silent once the set is announced" "$(cd "$TMP/alpha" && echo '{}' | sh "$PH" PostToolUse)" ""
for f in $(eval "$A check"); do eval "$A archive $f"; done

# Collision: a sibling worktree's edit of the same file warns, once, and only
# for that repo. alpha-wt is a real second worktree of alpha.
(cd "$TMP/alpha" && git worktree add -q "$TMP/wt" 2>/dev/null)
mkdir -p "$TMP/alpha/src" "$TMP/wt/src"
W="cd $TMP/wt && $PG"; eval "$W join" >/dev/null
ET="$(dirname "$PG")/../hooks/edit-track.sh"
(cd "$TMP/wt" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/wt/src/app.py" | sh "$ET" record)
OUT=$(cd "$TMP/alpha" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/alpha/src/app.py" | sh "$ET" warn)
printf '%s' "$OUT" | python3 -c 'import json,sys; json.loads(sys.stdin.read())' 2>/dev/null \
  && ok "collision warning is valid JSON" || fail "collision warning is valid JSON" "$OUT"
printf '%s' "$OUT" | grep -q "editing app.py\. alpha-wt edited it 0 min ago" \
  && ok "sibling edit of the same file warns" || fail "sibling edit of the same file warns" "$OUT"
is "collision warns once per edit" "$(cd "$TMP/alpha" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/alpha/src/app.py" | sh "$ET" warn)" ""
is "a different file does not warn" "$(cd "$TMP/alpha" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/alpha/src/other.py" | sh "$ET" warn)" ""
mkdir -p "$TMP/beta/src"
is "another repo's same path does not warn" "$(cd "$TMP/beta" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/beta/src/app.py" | sh "$ET" warn)" ""

# A peer's .touched is untrusted: a non-numeric epoch must never reach shell
# arithmetic, where $(...) inside it would run.
printf '%s\t%s\n' 'NOW[$(touch '"$TMP"'/pwned)]' "$(tail -n 1 "$M/alpha-wt/.touched" | cut -f2-)" >> "$M/alpha-wt/.touched"
(cd "$TMP/alpha" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/alpha/src/app.py" | sh "$ET" warn) >/dev/null 2>&1
is "malicious .touched line exits 0" "$?" "0"
[ -e "$TMP/pwned" ] && fail "malicious .touched line runs nothing" "command executed" || ok "malicious .touched line runs nothing"
(cd "$TMP/alpha" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/alpha/src/app.py" | dash "$ET" warn) >/dev/null 2>&1
[ -e "$TMP/pwned" ] && fail "malicious .touched line runs nothing (dash)" "command executed" || ok "malicious .touched line runs nothing (dash)"
sed -i.bak '/^NOW/d' "$M/alpha-wt/.touched"; rm -f "$M/alpha-wt/.touched.bak"

# Same repo basename under different parents is two repos: no cross warnings.
mkdir -p "$TMP/x1/app" "$TMP/x2/app"
for r in x1 x2; do (cd "$TMP/$r/app" && git init -q . && git commit -q --allow-empty -m init && mkdir -p src); done
(cd "$TMP/x2/app" && git worktree add -q "$TMP/x2/app-wt" 2>/dev/null && mkdir -p "$TMP/x2/app-wt/src")
(cd "$TMP/x1/app" && sh "$PG" join >/dev/null && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/x1/app/src/a.py" | sh "$ET" record)
is "same basename in another parent does not warn" "$(cd "$TMP/x2/app-wt" && printf '{"tool_input":{"file_path":"%s"}}' "$TMP/x2/app-wt/src/a.py" | sh "$ET" warn)" ""

# Every command in hooks.json must actually run: a misplaced quote makes the
# script path "edit-track.sh warn", which does not exist, and sh exits 2.
CMDS=$(grep '"command": "' "$(dirname "$PG")/../hooks/hooks.json" | sed 's/^ *"command": *"//; s/",\{0,1\}$//; s/\\"/"/g')
[ -n "$CMDS" ] || fail "hooks.json commands run" "no commands found"
printf '%s\n' "$CMDS" | while IFS= read -r cmd; do
  (cd "$TMP" && CLAUDE_PLUGIN_ROOT="$(dirname "$PG")/.." sh -c "$cmd" </dev/null >/dev/null 2>&1) \
    && ok "hooks.json runs: $cmd" || fail "hooks.json runs: $cmd" "nonzero exit"
done > "$TMP/hooks.out"
cat "$TMP/hooks.out"; grep -q '^FAIL' "$TMP/hooks.out" && FAILED=1

# Two sessions in one worktree: the first to end must not hide the second.
SS="$(dirname "$PG")/../hooks/session-start.sh"; SE="$(dirname "$PG")/../hooks/session-end.sh"
for s in s1 s2; do (cd "$TMP/wt" && printf '{"session_id":"%s"}' "$s" | sh "$SS" >/dev/null); done
(cd "$TMP/wt" && echo '{"session_id":"s1"}' | sh "$SE")
[ -f "$M/alpha-wt/.sessions/s2" ] && ok "session start writes one file per session" \
  || fail "session start writes one file per session" "no .sessions/s2"
eval "$A peers" | grep -q alpha-wt && ok "first session ending keeps the roster entry" \
  || fail "first session ending keeps the roster entry" "dropped while s2 is open"
(cd "$TMP/wt" && echo '{"session_id":"s2"}' | sh "$SE")
eval "$A peers" | grep -q alpha-wt && fail "last session ending leaves the roster" "still listed" \
  || ok "last session ending leaves the roster"

# Session end takes the agent off the roster but leaves it addressable.
(cd "$TMP/wt" && echo '{}' | sh "$(dirname "$PG")/../hooks/session-end.sh")
eval "$A peers" | grep -q alpha-wt && fail "ended session leaves the roster" "still listed" \
  || ok "ended session leaves the roster"
echo late | eval "$A send alpha-wt" >/dev/null && ok "ended session still addressable" \
  || fail "ended session still addressable" "send refused"

# stats and dashboard read the event log every command above has been filling.
ST=$(eval "$A stats")
printf '%s' "$ST" | grep -q 'stops blocked     4' && ok "stats counts stop blocks" || fail "stats counts stop blocks" "$ST"
printf '%s' "$ST" | grep -q 'time to read      median' && ok "stats reports time to read" || fail "stats reports time to read" "$ST"
printf '%s' "$ST" | grep -q 'collision warns   1' && ok "stats counts collision warnings" || fail "stats counts collision warnings" "$ST"
DB=$(eval "$A dashboard")
[ -f "$DB" ] && grep -q '</html>' "$DB" && ok "dashboard writes a page" || fail "dashboard writes a page" "$DB"
grep -q 'alpha-wt' "$DB" || grep -q 'beta-beta' "$DB" && ok "dashboard lists agents" || fail "dashboard lists agents" "no agent in page"
grep -q '<script' "$DB" && fail "dashboard has no scripts" "found a script tag" || ok "dashboard has no scripts"

# The log is trimmed by age, never wiped.
# The log is chronological, so the oldest line is the first one.
{ printf '1\tsend\told\tx/y\n'; cat "$HOME/.pigeonhole/events.log"; } > "$TMP/events.new" && mv "$TMP/events.new" "$HOME/.pigeonhole/events.log"
eval "$A sweep"
grep -q "$(printf '^1\t')" "$HOME/.pigeonhole/events.log" && fail "sweep trims old events" "kept a 1970 line" \
  || ok "sweep trims old events"
grep -q "$(printf '\tsend\t')" "$HOME/.pigeonhole/events.log" && ok "sweep keeps recent events" \
  || fail "sweep keeps recent events" "log emptied"

# Sweep leaves a log alone until it is a day past the horizon.
{ printf '%s\tsend\told\tx/y\n' "$(( $(date +%s) - 90 * 86400 - 3600 ))"; cat "$HOME/.pigeonhole/events.log"; } > "$TMP/events.new" \
  && mv "$TMP/events.new" "$HOME/.pigeonhole/events.log"
N0=$(wc -l < "$HOME/.pigeonhole/events.log")
eval "$A sweep"
is "sweep waits a day past the horizon" "$(wc -l < "$HOME/.pigeonhole/events.log")" "$N0"

# doctor reports rather than mutates, and must survive a broken install.
eval "$A doctor" | grep -q '^you:.*alpha-alpha' && ok "doctor identifies you" \
  || fail "doctor identifies you" "no 'you:' line for alpha-alpha"
rm -f "$HOME/.pigeonhole/bin/pigeonhole"
eval "$A doctor" | grep -q 'MISSING' && ok "doctor flags a broken symlink" \
  || fail "doctor flags a broken symlink" "did not report the missing link"
eval "$A doctor" >/dev/null 2>&1 && fail "doctor exits nonzero on problems" "exited 0" \
  || ok "doctor exits nonzero on problems"

[ "$FAILED" -eq 0 ] && echo "all passed" || echo "FAILURES"
exit "$FAILED"
