package main

// End-to-end tests: build the real binary and drive it the way agents and
// Claude Code do, against a throwaway HOME. These port every check of the
// old test.sh and add the features it did not have. Nothing here touches the
// real $HOME/.pigeonhole.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/cli"
	_ "modernc.org/sqlite"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pigeonhole-e2e-bin")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "pigeonhole")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build failed: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fx is a fixture: a temp HOME and git repos under it.
type fx struct {
	t    *testing.T
	root string
	home string
	env  []string
	hub  *fakeHub
}

func newFx(t *testing.T) *fx {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{t: t, root: root, home: filepath.Join(root, "home")}
	os.MkdirAll(f.home, 0o755)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME", k == "PWD", strings.HasPrefix(k, "GIT_"), strings.HasPrefix(k, "CLAUDE"), strings.HasPrefix(k, "PIGEONHOLE"):
			continue
		}
		f.env = append(f.env, kv)
	}
	f.env = append(f.env, "HOME="+f.home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	f.hub = newFakeHub(t)
	f.env = append(f.env, "PIGEONHOLE_HUB_URL="+f.hub.URL, "PIGEONHOLE_HUB_TOKEN="+hubToken)
	return f
}

// unthrottle forgets the last hub check, so the next post-tool hook asks
// again instead of waiting out its minute.
func (f *fx) unthrottle() { f.exec(`UPDATE agents SET checked_at = 0`) }

// offline points the binary at a port nothing listens on.
var offline = []string{"PIGEONHOLE_HUB_URL=http://127.0.0.1:9"}

func (f *fx) repo(name string) string {
	f.t.Helper()
	d := filepath.Join(f.root, name)
	os.MkdirAll(d, 0o755)
	f.git(d, "init", "-q", ".")
	f.git(d, "commit", "-q", "--allow-empty", "-m", "init")
	return d
}

func (f *fx) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, f.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

type result struct {
	out, err string
	code     int
}

func (f *fx) runEnv(dir, stdin string, extra []string, args ...string) result {
	f.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = append(append(append([]string{}, f.env...), "PWD="+dir), extra...)
	cmd.Stdin = strings.NewReader(stdin)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		f.t.Fatal(err)
	}
	return result{o.String(), e.String(), code}
}

func (f *fx) run(dir, stdin string, args ...string) result {
	f.t.Helper()
	return f.runEnv(dir, stdin, nil, args...)
}

// out runs a command that must succeed and returns trimmed stdout.
func (f *fx) out(dir, stdin string, args ...string) string {
	f.t.Helper()
	r := f.run(dir, stdin, args...)
	if r.code != 0 {
		f.t.Fatalf("pigeonhole %v exited %d: %s", args, r.code, r.err)
	}
	return strings.TrimSpace(r.out)
}

func (f *fx) hook(dir, event, input string) string {
	f.t.Helper()
	r := f.run(dir, input, "hook", event)
	if r.code != 0 {
		f.t.Fatalf("hook %s exited %d", event, r.code)
	}
	return strings.TrimSpace(r.out)
}

func (f *fx) db() *sql.DB {
	f.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.home, ".pigeonhole", "pigeonhole.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { db.Close() })
	return db
}

func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	db := f.db()
	if _, err := db.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
	db.Close()
}

func validJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, s)
	}
	return m
}

func contains(t *testing.T, name, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Errorf("%s: %q does not contain %q", name, s, sub)
	}
}

func lacks(t *testing.T, name, s, sub string) {
	t.Helper()
	if strings.Contains(s, sub) {
		t.Errorf("%s: %q must not contain %q", name, s, sub)
	}
}

func is(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %q, want %q", name, got, want)
	}
}

func TestIdentityAndMail(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	os.MkdirAll(filepath.Join(a, "docs"), 0o755)
	f.out(a, "", "join")
	f.out(b, "", "join")

	is(t, "whoami at repo root", f.out(a, "", "whoami"), "alpha-alpha")
	is(t, "whoami in subdir", f.out(filepath.Join(a, "docs"), "", "whoami"), "alpha-alpha")

	id := f.out(b, "hi", "send", "alpha-alpha")
	is(t, "send goes to the hub as the worktree", f.hub.sent()[0].From, "beta-beta")
	is(t, "check lists the id", f.out(a, "", "check"), id)
	if r := f.run(a, "", "archive", "../../etc/passwd.md"); r.code == 0 || !strings.Contains(r.err, "not a message id") {
		t.Errorf("archive takes ids only: %+v", r)
	}
	if r := f.run(a, "", "send", "beta-beta"); r.code == 0 || !strings.Contains(r.err, "empty") {
		t.Errorf("an empty message is refused before it is queued: %+v", r)
	}

	// Archive only ever touches your own receipts: the hub ignores the rest.
	peer := f.out(a, "y", "send", "beta-beta")
	f.out(a, "", "archive", peer)
	is(t, "a peer's message stays unread", f.out(b, "", "check"), peer)
	c := f.repo("gamma")
	f.out(c, "", "join")
	if r := f.run(c, "", "read", peer); r.code == 0 || !strings.Contains(r.err, "not one you sent or received") {
		t.Errorf("read refuses mail that is not yours: %+v", r)
	}
	contains(t, "read prints it", f.out(a, "", "read", id), "from: beta-beta")
	is(t, "read does not archive", f.out(a, "", "check"), id)
	f.out(a, "", "archive", id)
	is(t, "archive marks it read", f.out(a, "", "check"), "")

	// post fans out; ask is addressed.
	f.out(c, "deploying at five", "post")
	contains(t, "a room post reaches everyone else", f.out(a, "", "inbox"), "gamma-gamma")
	if r := f.run(c, "x", "post", "random"); r.code == 0 || !strings.Contains(r.err, "only the room") {
		t.Errorf("unknown room: %+v", r)
	}
	f.out(c, "can you review PROJ-812?", "ask", "alpha-alpha")
	ms := f.hub.sent()
	is(t, "ask kind", ms[len(ms)-1].Kind, "ask")

	// A name the hub has never seen is refused, loudly, and not queued.
	r := f.run(a, "typo", "send", "alpah-alpha")
	if r.code == 0 || !strings.Contains(r.err, "unknown agent: alpah-alpha") || strings.Contains(r.out, "queued") {
		t.Errorf("send to an unknown agent: %+v", r)
	}
	f.out(a, "hi", "send", "codex")
	// join registers a worktree with the hub, so it is addressable at once.
	d := f.repo("delta")
	f.out(d, "", "join")
	f.out(a, "welcome", "send", "delta-delta")
}

func TestLivenessHorizonsAndStatus(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")

	// Liveness is joined_at only: a sender cannot resurrect a stale worktree.
	f.exec(`UPDATE agents SET joined_at = 1577836800 WHERE name = 'beta-beta'`)
	lacks(t, "stale peer hidden", f.out(a, "", "peers"), "beta-beta")
	f.out(a, "z", "send", "beta-beta")
	lacks(t, "send does not fake liveness", f.out(a, "", "peers"), "beta-beta")

	// status is flattened to one safe line, locally and on the hub.
	f.out(a, "on \"auth\"\\stuff\nsecond line\n", "status")
	db := f.db()
	var st string
	db.QueryRow(`SELECT status FROM agents WHERE name = 'alpha-alpha'`).Scan(&st)
	db.Close()
	is(t, "status is one safe line", st, "on authstuff")
	f.hub.set(func(h *fakeHub) { is(t, "status posted to the hub", h.status["alpha-alpha"], "on authstuff") })
	f.out(b, "", "join")
	if !regexp.MustCompile(`(?m)^alpha-alpha: on authstuff$`).MatchString(f.out(b, "", "board")) {
		t.Error("board shows peer status")
	}
	is(t, "who is board", f.out(b, "", "who"), f.out(b, "", "board"))
	f.out(a, "", "status", "argument", "form")
	contains(t, "status from arguments", f.out(b, "", "board"), "alpha-alpha: argument form")
	if r := f.runEnv(a, "", offline, "status", "offline"); r.code != 0 {
		t.Errorf("status with the hub down still sets the local board: %+v", r)
	}

	// Two horizons: quiet for 5 days is off the roster, not retired.
	f.exec(`INSERT INTO agents (name, joined_at) VALUES ('quiet-quiet', ?)`, time.Now().Unix()-5*86400)
	lacks(t, "quiet worktree off the roster", f.out(a, "", "peers"), "quiet-quiet")
	f.out(a, "", "sweep")

	old := time.Now().Unix() - 40*86400
	f.exec(`UPDATE agents SET joined_at = ? WHERE name = 'beta-beta'`, old)
	f.out(a, "", "sweep")
	db = f.db()
	var retired, quiet int
	db.QueryRow(`SELECT count(*) FROM agents WHERE name = 'beta-beta' AND retired_at IS NOT NULL`).Scan(&retired)
	db.QueryRow(`SELECT count(*) FROM agents WHERE name = 'quiet-quiet' AND retired_at IS NOT NULL`).Scan(&quiet)
	db.Close()
	if retired != 1 || quiet != 0 {
		t.Errorf("retention: stale retired=%d quiet retired=%d", retired, quiet)
	}
	f.out(b, "", "join")
	contains(t, "rejoin puts it back on the roster", f.out(a, "", "peers"), "beta-beta")
}

func TestSessionStartRanking(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join")
	now := time.Now().Unix()
	f.exec(`INSERT INTO agents (name, joined_at) VALUES ('gamma-gamma', ?), ('delta-delta', ?)`, now-60, now-30)
	f.exec(`UPDATE agents SET status = 'rewriting shared/auth.py' WHERE name = 'gamma-gamma'`)

	h := f.hook(a, "session-start", "{}")
	validJSON(t, h)
	if _, err := os.Lstat(filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole")); err != nil {
		t.Error("hook links bin/pigeonhole")
	}
	contains(t, "hook lists statused peers first", h, "gamma-gamma: rewriting shared/auth.py; delta-delta")
	contains(t, "hook spells out the status command", h, "echo 'one line on what you are working on' | $HOME/.pigeonhole/bin/pigeonhole status")
	contains(t, "hook nudges send when a peer has a status", h, "pigeonhole send <name>")

	f.exec(`INSERT INTO agents (name, joined_at) VALUES ('alpha-sibling', ?)`, now-3600)
	if !regexp.MustCompile(`alpha-sibling.*gamma-gamma`).MatchString(f.hook(a, "session-start", "{}")) {
		t.Error("same repo outranks a status")
	}
	f.exec(`DELETE FROM agents WHERE name = 'alpha-sibling'`)

	f.exec(`UPDATE agents SET status = '' WHERE name = 'gamma-gamma'`)
	f.exec(`UPDATE agents SET joined_at = ? WHERE name = 'delta-delta'`, now-10*3600)
	is(t, "roster leads with the most recent join", strings.Split(f.out(a, "", "peers"), "\n")[0], "gamma-gamma")
	lacks(t, "hook omits send nudge with no statuses", f.hook(a, "session-start", "{}"), "pigeonhole send <name>")

	// Over twelve peers the hook truncates and says how many more.
	for i := 0; i < 14; i++ {
		f.exec(`INSERT INTO agents (name, joined_at) VALUES (?, ?)`, fmt.Sprintf("zz-%02d", i), now)
	}
	contains(t, "roster capped at twelve", f.hook(a, "session-start", "{}"), "and 4 more")

	// Nothing to say: no mail and nobody around.
	g := newFx(t)
	solo := g.repo("solo")
	is(t, "silent when alone", g.hook(solo, "session-start", "{}"), "")
	scratch := filepath.Join(g.root, "scratch")
	os.MkdirAll(scratch, 0o755)
	is(t, "no join outside git", g.hook(scratch, "session-start", "{}"), "")
}

func TestTodoStatusHook(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join")
	status := func() string {
		db := f.db()
		defer db.Close()
		var s string
		db.QueryRow(`SELECT status FROM agents WHERE name = 'alpha-alpha'`).Scan(&s)
		return s
	}
	todos := `{"tool_name":"TodoWrite","tool_input":{"todos":[{"content":"Read the auth module","status":"completed"},{"content":"Rewrite \"validate_token\" in shared/auth.py","status":"in_progress"},{"content":"Run the tests","status":"pending"}]}}`
	is(t, "todo hook stays silent", f.hook(a, "post-tool", todos), "")
	is(t, "todo hook writes the in-progress item", status(), "Rewrite validate_token in shared/auth.py")
	f.hook(a, "post-tool", `{"tool_name":"TodoWrite","tool_input":{"todos":[{"content":"Run the tests","status":"completed"}]}}`)
	is(t, "todo hook keeps the last status when nothing is in progress", status(), "Rewrite validate_token in shared/auth.py")

	f.exec(`UPDATE agents SET status = ''`)
	f.hook(f.root, "post-tool", todos)
	is(t, "todo hook needs a git repo", status(), "")
}

func TestMailNoticeAndStop(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")

	is(t, "prompt hook silent with no mail", f.hook(a, "prompt", ""), "")
	f.out(b, "secret body text", "send", "alpha-alpha", "-s", "secret subject")
	out := f.hook(a, "prompt", "{}")
	m := validJSON(t, out)
	if m["hookSpecificOutput"].(map[string]any)["hookEventName"] != "UserPromptSubmit" {
		t.Errorf("prompt notice event name: %s", out)
	}
	contains(t, "prompt hook names count and sender", out, "1 unread message(s) from beta-beta")
	lacks(t, "prompt hook hides message text", out, "secret")
	is(t, "prompt hook says it once", f.hook(a, "prompt", "{}"), "")
	f.out(b, "again", "send", "alpha-alpha")
	contains(t, "prompt hook speaks again on a new arrival", f.hook(a, "prompt", "{}"), "2 unread")

	f.exec(`UPDATE agents SET notified_id = 0 WHERE name = 'alpha-alpha'`)
	contains(t, "session start reports unread mail", f.hook(a, "session-start", "{}"), "2 unread message(s) from beta-beta")
	is(t, "session start marks mail as announced", f.hook(a, "prompt", "{}"), "")
	f.out(a, "", append([]string{"archive"}, strings.Fields(f.out(a, "", "check"))...)...)

	f.out(b, "third", "send", "alpha-alpha")
	f.unthrottle()
	out = f.hook(a, "post-tool", `{"tool_name":"Bash"}`)
	contains(t, "tool-call notice uses its own event name", out, `"hookEventName":"PostToolUse"`)
	is(t, "prompt notice does not repeat a tool-call notice", f.hook(a, "prompt", "{}"), "")

	// Stop: once per arrival, never under the loop guard.
	out = f.hook(a, "stop", `{"stop_hook_active":false}`)
	if validJSON(t, out)["decision"] != "block" {
		t.Errorf("stop blocks with unread mail: %s", out)
	}
	lacks(t, "stop hides message text", out, "third")
	is(t, "stop blocks once per arrival", f.hook(a, "stop", `{"stop_hook_active":false}`), "")
	f.out(b, "fourth", "send", "alpha-alpha")
	is(t, "stop never blocks under the loop guard", f.hook(a, "stop", `{"stop_hook_active":true}`), "")
	f.out(a, "", append([]string{"archive"}, strings.Fields(f.out(a, "", "check"))...)...)
	is(t, "stop lets an empty inbox finish", f.hook(a, "stop", "{}"), "")

	// Archiving the newest while an older one stays unread is not an arrival.
	f.out(b, "older", "send", "alpha-alpha")
	f.out(b, "newer", "send", "alpha-alpha")
	f.unthrottle()
	is(t, "notice stays silent for a subagent", f.hook(a, "post-tool", `{"agent_id":"sub1"}`), "")
	contains(t, "notice fires after a subagent was skipped", f.hook(a, "post-tool", "{}"), "2 unread")
	contains(t, "stop blocks on the pair", f.hook(a, "stop", "{}"), `"decision":"block"`)
	ids := strings.Fields(f.out(a, "", "check"))
	f.out(a, "", "archive", ids[len(ids)-1])
	f.unthrottle()
	is(t, "notice silent after archiving the newest", f.hook(a, "post-tool", "{}"), "")
	is(t, "stop silent after archiving the newest", f.hook(a, "stop", "{}"), "")
	f.out(b, "newest", "send", "alpha-alpha")
	f.unthrottle()
	contains(t, "notice fires for a genuinely newer message", f.hook(a, "post-tool", "{}"), "2 unread")

	// Malformed or missing input never fails a hook.
	for _, ev := range []string{"session-start", "prompt", "post-tool", "pre-tool", "stop", "session-end", "bogus"} {
		if r := f.run(a, "{not json", "hook", ev); r.code != 0 || r.err != "" {
			t.Errorf("hook %s on bad input: code %d stderr %q", ev, r.code, r.err)
		}
	}
}

// The post-tool hook asks the hub at most once a minute per worktree; the
// prompt and stop hooks always ask.
func TestPostToolRateLimit(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")
	before := f.hub.count("/hub/api/unread")
	for i := 0; i < 5; i++ {
		f.hook(a, "post-tool", "{}")
	}
	if n := f.hub.count("/hub/api/unread") - before; n != 1 {
		t.Fatalf("%d hub checks in five tool calls, want 1", n)
	}
	f.out(b, "hello", "send", "alpha-alpha")
	is(t, "within the minute mail waits", f.hook(a, "post-tool", "{}"), "")
	f.exec(`UPDATE agents SET checked_at = checked_at - 61`)
	contains(t, "a minute later it is announced", f.hook(a, "post-tool", "{}"), "1 unread")
	before = f.hub.count("/hub/api/unread")
	f.hook(a, "prompt", "{}")
	f.hook(a, "stop", `{"stop_hook_active":true}`) // the guard short-circuits before any request
	f.hook(a, "stop", "{}")
	if n := f.hub.count("/hub/api/unread") - before; n != 2 {
		t.Errorf("prompt and stop asked %d times, want 2", n)
	}
}

// A slow or dead hub costs a hook at most about a second and never a
// word of output.
func TestHooksSilentWhenHubSlowOrDown(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")
	f.out(b, "hello", "send", "alpha-alpha")
	f.hub.set(func(h *fakeHub) { h.delay = 3 * time.Second })
	for _, ev := range []string{"prompt", "stop", "post-tool"} {
		f.unthrottle()
		start := time.Now()
		r := f.run(a, "{}", "hook", ev)
		if d := time.Since(start); d > 2500*time.Millisecond {
			t.Errorf("hook %s took %s with a slow hub", ev, d)
		}
		if r.code != 0 || r.out != "" || r.err != "" {
			t.Errorf("hook %s with a slow hub: %+v", ev, r)
		}
	}
	f.hub.set(func(h *fakeHub) { h.delay, h.down = 0, true })
	for _, ev := range []string{"session-start", "prompt", "stop"} {
		r := f.run(a, "{}", "hook", ev)
		if r.code != 0 || r.err != "" || strings.Contains(r.out, "unread") {
			t.Errorf("hook %s with the hub down: %+v", ev, r)
		}
	}
	r := f.runEnv(a, "{}", offline, "hook", "prompt")
	if r.code != 0 || r.out != "" || r.err != "" {
		t.Errorf("hook with nothing listening: %+v", r)
	}
	f.hub.set(func(h *fakeHub) { h.down = false })
	contains(t, "announced once the hub is back", f.hook(a, "prompt", "{}"), "1 unread")
}

// Without a hub token the session is told once how to fix it, and nothing
// else changes: the board, collisions and the other hooks still work.
func TestHubNotConfigured(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	none := []string{"PIGEONHOLE_HUB_URL=", "PIGEONHOLE_HUB_TOKEN="}
	r := f.runEnv(a, "{}", none, "hook", "session-start")
	if r.code != 0 || validJSON(t, r.out)["systemMessage"] != "pigeonhole: hub not configured, run pigeonhole hub login" {
		t.Errorf("session-start without a hub: %+v", r)
	}
	for _, ev := range []string{"prompt", "post-tool", "stop"} {
		if r := f.runEnv(a, "{}", none, "hook", ev); r.code != 0 || r.out != "" || r.err != "" {
			t.Errorf("hook %s without a hub: %+v", ev, r)
		}
	}
	r = f.runEnv(a, "x", none, "send", "beta-beta")
	if r.code == 0 || !strings.Contains(r.err, "hub login") {
		t.Errorf("send without a hub: %+v", r)
	}
	if r := f.runEnv(a, "", none, "hub", "status"); r.code == 0 || !strings.Contains(r.out, "MISSING") {
		t.Errorf("hub status without a hub: %+v", r)
	}
	if r := f.runEnv(a, "", none, "board"); r.code != 0 {
		t.Errorf("the board works without a hub: %+v", r)
	}
	// A token alone is not enough: there is no default hub URL.
	r = f.runEnv(a, "{}", []string{"PIGEONHOLE_HUB_URL="}, "hook", "session-start")
	if !strings.Contains(r.out, "hub not configured") {
		t.Errorf("a token without a URL must count as not configured: %+v", r)
	}
	if r := f.runEnv(a, "", []string{"PIGEONHOLE_HUB_URL="}, "hub", "status"); r.code == 0 || !strings.Contains(r.out, "url:      MISSING") {
		t.Errorf("hub status without a URL: %+v", r)
	}
}

func TestHubLoginAndStatus(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join")
	none := []string{"PIGEONHOLE_HUB_URL=", "PIGEONHOLE_HUB_TOKEN="}
	if r := f.runEnv(a, "", none, "hub", "login", "ftp://x", "t"); r.code == 0 {
		t.Error("login refuses a non-http URL")
	}
	r := f.runEnv(a, hubToken+"\n", none, "hub", "login", f.hub.URL)
	if r.code != 0 {
		t.Fatalf("login with the token on stdin: %+v", r)
	}
	lacks(t, "login never prints the token", r.out+r.err, hubToken)
	env := filepath.Join(f.home, ".pigeonhole", "hub.env")
	fi, err := os.Stat(env)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("hub.env mode: %v %v", fi, err)
	}
	r = f.runEnv(a, "", none, "hub", "status")
	if r.code != 0 {
		t.Fatalf("hub status after login: %+v", r)
	}
	contains(t, "status shows the URL", r.out, f.hub.URL)
	contains(t, "status says where the token came from", r.out, "set (from")
	contains(t, "status checks the hub", r.out, "ok in")
	lacks(t, "status never prints the token", r.out+r.err, hubToken)
	f.out(a, "x", "send", "hermes") // the file is enough to send

	// The environment overrides the file, one variable at a time.
	r = f.runEnv(a, "", []string{"PIGEONHOLE_HUB_URL=", "PIGEONHOLE_HUB_TOKEN=wrong"}, "hub", "status")
	if r.code == 0 || !strings.Contains(r.out, "PIGEONHOLE_HUB_TOKEN") {
		t.Errorf("an env token overrides the file: %+v", r)
	}
	r = f.runEnv(a, "", []string{"PIGEONHOLE_HUB_TOKEN="}, "hub", "login", f.hub.URL, "second-token")
	if r.code != 0 || !strings.Contains(r.out, "overrides the file") {
		t.Errorf("login warns when the environment overrides it: %+v", r)
	}
	contains(t, "hub agents lists the hub's agents", f.out(a, "", "hub", "agents"), "alpha-alpha")
}

// A rejected token is an error the user sees, never a silent queue.
func TestHubAuthErrors(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join")
	bad := []string{"PIGEONHOLE_HUB_TOKEN=wrong"}
	r := f.runEnv(a, "hello", bad, "send", "beta-beta")
	if r.code == 0 || !strings.Contains(r.err, "401") || !strings.Contains(r.err, "hub login") {
		t.Errorf("send with a bad token: %+v", r)
	}
	if r := f.runEnv(a, "", bad, "check"); r.code == 0 || !strings.Contains(r.err, "401") {
		t.Errorf("check with a bad token: %+v", r)
	}
	db := f.db()
	var n int
	db.QueryRow(`SELECT count(*) FROM outbox`).Scan(&n)
	db.Close()
	if n != 0 {
		t.Errorf("%d rows left in the outbox after a refused token", n)
	}
	if len(f.hub.sent()) != 0 {
		t.Error("nothing reaches the hub with a bad token")
	}
	if r := f.runEnv(a, "{}", bad, "hook", "prompt"); r.code != 0 || r.out != "" || r.err != "" {
		t.Errorf("hooks stay silent on a bad token: %+v", r)
	}
}

// Offline, send and reply queue; the next successful call delivers them,
// oldest first, once.
func TestOutboxQueueAndFlush(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")
	q := f.out(b, "question", "send", "alpha-alpha")
	for i, text := range []string{"one", "two", "three"} {
		r := f.runEnv(a, text, offline, "send", "beta-beta")
		if r.code != 0 || strings.TrimSpace(r.out) != "queued (hub unreachable)" {
			t.Fatalf("send %d offline: %+v", i, r)
		}
	}
	if r := f.runEnv(a, "answer", offline, "reply", q); strings.TrimSpace(r.out) != "queued (hub unreachable)" {
		t.Fatalf("reply offline: %+v", r)
	}
	f.hub.set(func(h *fakeHub) { h.down = true })
	if r := f.run(a, "four", "send", "beta-beta"); strings.TrimSpace(r.out) != "queued (hub unreachable)" {
		t.Fatalf("a 503 queues too: %+v", r)
	}
	contains(t, "hub status counts the queue", f.run(a, "", "hub", "status").out, "5 queued")
	f.hub.set(func(h *fakeHub) { h.down = false })
	before := len(f.hub.sent())
	r := f.run(b, "", "check")
	if r.code != 0 {
		t.Fatalf("check: %+v", r)
	}
	// The outbox is per machine, not per worktree: beta's call flushes it.
	contains(t, "a later call delivers the queue", r.err, "delivered 5 queued message(s)")
	got := f.hub.sent()[before:]
	var texts []string
	for _, m := range got {
		texts = append(texts, m.Text)
		if m.From != "alpha-alpha" {
			t.Errorf("queued message sent as %q", m.From)
		}
	}
	is(t, "oldest first, once", strings.Join(texts, ","), "one,two,three,answer,four")
	if got[3].Kind != "reply" || fmt.Sprint(got[3].ParentID) != q {
		t.Errorf("the queued reply keeps its parent: %+v", got[3])
	}
	f.out(b, "", "check")
	if len(f.hub.sent()) != before+5 {
		t.Error("a second call sent the queue again")
	}
	db := f.db()
	var unsent int
	db.QueryRow(`SELECT count(*) FROM outbox WHERE sent_id IS NULL`).Scan(&unsent)
	db.Close()
	if unsent != 0 {
		t.Errorf("%d rows without a hub id", unsent)
	}
}

// Twenty processes send while the hub is unreachable, then twenty more
// processes all call it at once: every message arrives exactly once, in
// the order it was queued.
func TestOfflineConcurrentSendsFlushOnce(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join")
	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := f.runEnv(a, fmt.Sprintf("m%02d", i), offline, "send", "hermes")
			if r.code != 0 || !strings.HasPrefix(strings.TrimSpace(r.out), "queued") {
				t.Errorf("offline send %d: %+v", i, r)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := f.run(a, "", "check"); r.code != 0 {
				t.Errorf("check: %+v", r)
			}
		}()
	}
	wg.Wait()
	got := f.hub.sent()
	if len(got) != n {
		t.Fatalf("%d messages reached the hub, want %d", len(got), n)
	}
	seen := map[string]bool{}
	for _, m := range got {
		if seen[m.Text] || seen[m.ClientID] {
			t.Fatalf("duplicate: %+v", m)
		}
		seen[m.Text], seen[m.ClientID] = true, true
	}
	db := f.db()
	rows, err := db.Query(`SELECT client_id FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for rows.Next() {
		var c string
		rows.Scan(&c)
		order = append(order, c)
	}
	rows.Close()
	for i, m := range got {
		if m.ClientID != order[i] {
			t.Fatalf("message %d sent out of queue order", i)
		}
	}
}

func TestReplyThreadSearch(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")
	q := f.out(b, "question about the token rename", "send", "alpha-alpha", "-s", "token rename")
	inbox := f.out(a, "", "inbox")
	contains(t, "inbox lists the sender", inbox, "beta-beta")
	contains(t, "inbox lists the subject", inbox, "token rename")
	read := f.out(a, "", "read", q)
	contains(t, "read prints the body", read, "question about the token rename")
	contains(t, "read prints frontmatter", read, "from: beta-beta")
	reply := f.out(a, "answer", "reply", q)
	is(t, "reply reaches the sender", f.out(b, "", "check"), reply)
	is(t, "replying archives the question", f.out(a, "", "check"), "")
	th := f.out(b, "", "thread", reply)
	contains(t, "thread shows the reply", th, "in-reply-to: "+q)
	if i, j := strings.Index(th, "question about"), strings.Index(th, "answer"); i < 0 || j < i {
		t.Errorf("thread shows both sides, oldest first:\n%s", th)
	}
	contains(t, "read <id> reaches sent mail", f.out(b, "", "read", q), "to: alpha-alpha")
	contains(t, "search covers sent mail", f.out(b, "", "search", "token"), q)
	if r := f.run(b, "", "reply", reply); r.code == 0 {
		t.Error("an empty reply is refused")
	}
	if r := f.run(b, "self", "reply", q); r.code == 0 || !strings.Contains(r.err, "your own") {
		t.Errorf("the hub's refusal reaches the user: %+v", r)
	}
	contains(t, "search finds archived mail", f.out(a, "", "search", "TOKEN", "rename"), q)
	is(t, "search is your own mail only", f.out(f.repo("gamma"), "", "search", "token"), "")
	if r := f.run(a, "", "search"); r.code == 0 {
		t.Error("search needs text")
	}
	f.out(b, "one", "send", "alpha-alpha")
	f.out(b, "two", "send", "alpha-alpha")
	all := f.out(a, "", "read")
	if !strings.Contains(all, "one") || !strings.Contains(all, "two") {
		t.Errorf("read with no ids prints all unread: %s", all)
	}
}

func TestCollisionsAndClaims(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	for _, d := range []string{a, wt} {
		os.MkdirAll(filepath.Join(d, "src"), 0o755)
	}
	f.out(a, "", "join")
	f.out(wt, "", "join")
	edit := func(p string) string { return fmt.Sprintf(`{"tool_name":"Edit","tool_input":{"file_path":%q}}`, p) }

	f.hook(wt, "post-tool", edit(filepath.Join(wt, "src", "app.py")))
	out := f.hook(a, "pre-tool", edit(filepath.Join(a, "src", "app.py")))
	validJSON(t, out)
	contains(t, "sibling edit of the same file warns", out, "editing app.py. alpha-wt edited it 0 min ago")
	is(t, "collision warns once per edit", f.hook(a, "pre-tool", edit(filepath.Join(a, "src", "app.py"))), "")
	is(t, "a different file does not warn", f.hook(a, "pre-tool", edit(filepath.Join(a, "src", "other.py"))), "")
	lines := f.out(a, "", "touched", "src/app.py")
	if !regexp.MustCompile(`^alpha-wt\t\d+$`).MatchString(lines) {
		t.Errorf("touched output: %q", lines)
	}

	b := f.repo("beta")
	os.MkdirAll(filepath.Join(b, "src"), 0o755)
	f.out(b, "", "join")
	is(t, "another repo's same path does not warn", f.hook(b, "pre-tool", edit(filepath.Join(b, "src", "app.py"))), "")

	// Same basename under different parents is two repos.
	x1 := f.repo("x1/app")
	x2 := f.repo("x2/app")
	x2wt := filepath.Join(f.root, "x2", "app-wt")
	f.git(x2, "worktree", "add", "-q", x2wt)
	f.out(x1, "", "join")
	f.out(x2wt, "", "join")
	f.hook(x1, "post-tool", edit(filepath.Join(x1, "src", "a.py")))
	is(t, "same basename in another parent does not warn", f.hook(x2wt, "pre-tool", edit(filepath.Join(x2wt, "src", "a.py"))), "")

	// Claims: advisory, warned once, refused for a second claimant.
	f.out(wt, "", "claim", "src", "2")
	if r := f.run(a, "", "claim", "src/app.py"); r.code == 0 || !strings.Contains(r.err, "claimed by alpha-wt") {
		t.Errorf("a claimed path cannot be claimed again: %+v", r)
	}
	contains(t, "claims lists the claim", f.out(a, "", "claims"), "alpha-wt")
	out = f.hook(a, "pre-tool", edit(filepath.Join(a, "src", "new.py")))
	contains(t, "pre-tool warns about a claim", out, "alpha-wt has claimed src/ until")
	contains(t, "claim warning is advisory", out, "advisory")
	is(t, "claim warned once", f.hook(a, "pre-tool", edit(filepath.Join(a, "src", "new.py"))), "")
	contains(t, "unclaim", f.out(wt, "", "unclaim", "--all"), "released 1")
	is(t, "no claims left", f.out(a, "", "claims"), "")
}

func TestGuard(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	f.out(a, "", "join")
	f.out(wt, "", "join")
	f.hook(a, "session-start", "{}") // creates the ~/.pigeonhole/bin link the git hook calls
	link := filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole")
	os.Remove(link)
	os.Symlink(binary, link)

	contains(t, "guard install", f.out(a, "", "guard", "install"), "pre-commit")
	f.out(a, "", "guard", "install") // idempotent
	f.out(wt, "", "claim", "shared.py")

	os.WriteFile(filepath.Join(a, "shared.py"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(a, "free.py"), []byte("x"), 0o644)
	f.git(a, "add", "free.py")
	f.git(a, "commit", "-q", "-m", "free file") // unclaimed: allowed

	f.git(a, "add", "shared.py")
	cmd := exec.Command("git", "commit", "-q", "-m", "claimed file")
	cmd.Dir, cmd.Env = a, f.env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("guard let a commit of a claimed file through")
	}
	contains(t, "guard names the holder", string(out), "claimed by alpha-wt")
	contains(t, "guard points at the override", string(out), "--no-verify")
	f.git(a, "commit", "-q", "--no-verify", "-m", "override")

	// The holder's own commits are not blocked.
	os.WriteFile(filepath.Join(wt, "shared.py"), []byte("y"), 0o644)
	f.git(wt, "add", "shared.py")
	f.git(wt, "commit", "-q", "-m", "holder commits")

	// A foreign pre-commit hook is never overwritten.
	f.out(a, "", "guard", "uninstall")
	hookPath := strings.TrimSpace(f.git(a, "rev-parse", "--git-path", "hooks/pre-commit"))
	if !filepath.IsAbs(hookPath) {
		hookPath = filepath.Join(a, hookPath)
	}
	if _, err := os.Stat(hookPath); err == nil {
		t.Error("uninstall left the hook")
	}
	os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if r := f.run(a, "", "guard", "install"); r.code == 0 {
		t.Error("install must refuse to overwrite a foreign hook")
	}
	if r := f.run(a, "", "guard", "uninstall"); r.code == 0 {
		t.Error("uninstall must refuse to remove a foreign hook")
	}
}

func TestSessionsEndAndHooksJSON(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	f.out(a, "", "join")

	for _, s := range []string{"s1", "s2"} {
		f.hook(wt, "session-start", fmt.Sprintf(`{"session_id":%q}`, s))
	}
	f.hook(wt, "session-end", `{"session_id":"s1"}`)
	contains(t, "first session ending keeps the roster entry", f.out(a, "", "peers"), "alpha-wt")
	f.hook(wt, "session-end", `{"session_id":"s2"}`)
	lacks(t, "last session ending leaves the roster", f.out(a, "", "peers"), "alpha-wt")
	f.hook(wt, "session-start", `{}`)
	f.hook(wt, "session-end", `{}`)
	lacks(t, "ended session leaves the roster", f.out(a, "", "peers"), "alpha-wt")

	// Every command in hooks.json runs and exits 0, through the fast path
	// (bin/.build/pigeonhole) and through the launcher fallback.
	src, _ := filepath.Abs("../..")
	raw, err := os.ReadFile(filepath.Join(src, "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hj struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &hj); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(f.root, "plugin")
	os.MkdirAll(filepath.Join(plugin, "bin"), 0o755)
	launcher, _ := os.ReadFile(filepath.Join(src, "bin", "pigeonhole"))
	os.WriteFile(filepath.Join(plugin, "bin", "pigeonhole"), launcher, 0o755)
	manifest, _ := os.ReadFile(filepath.Join(src, "plugin.json"))
	os.WriteFile(filepath.Join(plugin, "plugin.json"), manifest, 0o644)
	bin, _ := os.ReadFile(binary)
	// A bare PATH: neither a Go toolchain nor a pigeonhole of the developer's own.
	env := append(append([]string{}, f.env...), "PATH=/usr/bin:/bin", "CLAUDE_PLUGIN_ROOT="+plugin)
	runAll := func(label string) {
		n := 0
		for ev, entries := range hj.Hooks {
			for _, e := range entries {
				for _, h := range e.Hooks {
					n++
					cmd := exec.Command("sh", "-c", h.Command)
					cmd.Dir = a
					cmd.Env = env
					cmd.Stdin = strings.NewReader(`{"session_id":"hj"}`)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Errorf("%s: hooks.json %s command failed: %v\n%s", label, ev, err, out)
					}
				}
			}
		}
		if n != 6 {
			t.Errorf("%s: %d hook commands, want 6", label, n)
		}
	}
	installed := filepath.Join(f.home, ".local", "bin", "pigeonhole")
	os.MkdirAll(filepath.Dir(installed), 0o755)
	os.WriteFile(installed, bin, 0o755)
	runAll("installed binary via launcher")
	built := filepath.Join(plugin, "bin", ".build", "pigeonhole-"+cli.Version)
	if fi, err := os.Lstat(built); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("launcher should remember the installed binary in bin/.build for the fast path")
	}
	runAll("remembered binary")
	// The stable link points at the launcher, not at the binary.
	target, _ := os.Readlink(filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole"))
	is(t, "symlink targets the launcher", target, filepath.Join(plugin, "bin", "pigeonhole"))

	// No binary and no way to build one: hooks still exit 0 and say nothing
	// (session-start says it is inactive), the CLI fails clearly.
	os.Remove(installed)
	os.RemoveAll(filepath.Join(plugin, "bin", ".build"))
	cmd := exec.Command("sh", filepath.Join(plugin, "bin", "pigeonhole"), "hook", "prompt")
	cmd.Dir, cmd.Env, cmd.Stdin = a, env, strings.NewReader("{}")
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Errorf("hook without a binary: %v %q", err, out)
	}
	cmd = exec.Command("sh", filepath.Join(plugin, "bin", "pigeonhole"), "hook", "session-start")
	cmd.Dir, cmd.Env, cmd.Stdin = a, env, strings.NewReader("{}")
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "pigeonhole inactive") || !strings.Contains(string(out), "install.sh") {
		t.Errorf("session-start without a binary: %v %q", err, out)
	}
	cmd = exec.Command("sh", filepath.Join(plugin, "bin", "pigeonhole"), "check")
	cmd.Dir, cmd.Env = a, env
	if err := cmd.Run(); err == nil {
		t.Error("CLI without a binary must fail")
	}
}

func TestStatsDashboardDoctor(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	for _, d := range []string{a, b, wt} {
		f.out(d, "", "join")
	}
	os.MkdirAll(filepath.Join(a, "src"), 0o755)
	os.MkdirAll(filepath.Join(wt, "src"), 0o755)
	f.hook(a, "session-start", `{"session_id":"x"}`)
	f.hook(wt, "post-tool", fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q}}`, filepath.Join(wt, "src", "x.go")))
	f.hook(a, "pre-tool", fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q}}`, filepath.Join(a, "src", "x.go")))
	f.out(a, "heads up", "send", "alpha-wt")

	st := f.out(a, "", "stats")
	contains(t, "stats has hub mail", st, "mail (hub "+f.hub.URL)
	contains(t, "stats has the funnel", st, "delivery funnel")
	contains(t, "stats lists hub agents", st, "hermes")
	contains(t, "stats counts collision warnings", st, "collision warns   1")
	contains(t, "stats counts coordination", st, "warns answered    1")
	contains(t, "stats has hook health", st, "post-tool")
	f.hub.set(func(h *fakeHub) { h.down = true })
	st = f.out(a, "", "stats")
	contains(t, "stats marks mail unavailable", st, "mail              unavailable")
	contains(t, "local numbers stay", st, "collision warns   1")
	f.hub.set(func(h *fakeHub) { h.down = false })

	page := f.out(a, "", "dashboard")
	html, err := os.ReadFile(page)
	if err != nil || !bytes.Contains(html, []byte("</html>")) {
		t.Fatal("dashboard writes a page")
	}
	contains(t, "dashboard lists worktrees", string(html), "alpha-wt")
	contains(t, "dashboard lists hub agents", string(html), "Agents on the hub")
	lacks(t, "dashboard has no scripts", string(html), "<script")
	lacks(t, "dashboard has no bodies", string(html), "heads up")
	f.hub.set(func(h *fakeHub) { h.down = true })
	html, _ = os.ReadFile(f.out(a, "", "dashboard"))
	contains(t, "dashboard marks mail unavailable", string(html), "Mail numbers are unavailable")
	f.hub.set(func(h *fakeHub) { h.down = false })

	// Old events are trimmed by sweep; recent ones stay.
	f.exec(`INSERT INTO events (at, event, agent, arg) VALUES (1, 'send', 'old', 'x/')`)
	f.out(a, "", "sweep")
	db := f.db()
	var old, recent int
	db.QueryRow(`SELECT count(*) FROM events WHERE at = 1`).Scan(&old)
	db.QueryRow(`SELECT count(*) FROM events WHERE event = 'send'`).Scan(&recent)
	db.Close()
	if old != 0 || recent == 0 {
		t.Errorf("sweep trims old events: old=%d recent=%d", old, recent)
	}

	d := f.run(a, "", "doctor")
	if !regexp.MustCompile(`(?m)^you:\s+alpha-alpha$`).MatchString(d.out) {
		t.Errorf("doctor identifies you:\n%s", d.out)
	}
	contains(t, "doctor reports WAL", d.out, "journal wal")
	contains(t, "doctor checks the hub", d.out, f.hub.URL+" ok")
	contains(t, "doctor shows the outbox", d.out, "0 queued")
	d = f.runEnv(a, "", offline, "doctor")
	if d.code == 0 || !strings.Contains(d.out, "UNREACHABLE") {
		t.Errorf("doctor flags an unreachable hub: %+v", d)
	}
	os.Remove(filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole"))
	d = f.run(a, "", "doctor")
	contains(t, "doctor flags a broken symlink", d.out, "MISSING")
	if d.code == 0 {
		t.Error("doctor exits nonzero on problems")
	}
	g := newFx(t)
	g.run(g.repo("fresh"), "", "doctor")
	if _, err := os.Stat(filepath.Join(g.home, ".pigeonhole", "pigeonhole.db")); err == nil {
		t.Error("doctor must not create the database")
	}
}

func TestMigrationThroughBinary(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	box := filepath.Join(f.home, ".pigeonhole", "mail", "alpha-alpha")
	os.MkdirAll(filepath.Join(box, "read"), 0o755)
	os.WriteFile(filepath.Join(box, ".joined"), nil, 0o644)
	os.WriteFile(filepath.Join(box, ".status"), []byte("old status\n"), 0o644)
	name := "20261201-100000-1-11-beta-beta.md"
	os.WriteFile(filepath.Join(box, name), []byte("---\nfrom: beta-beta\nat: 2026-12-01T10:00:00Z\n---\n\nlegacy hello\n"), 0o644)
	os.MkdirAll(filepath.Join(f.home, ".pigeonhole", "mail", "beta-beta"), 0o755)

	r := f.run(a, "", "board")
	if r.code != 0 {
		t.Fatalf("board after migration: %+v", r)
	}
	contains(t, "migration announces itself once", r.err, "imported the old board")
	db := f.db()
	var st string
	db.QueryRow(`SELECT status FROM agents WHERE name = 'alpha-alpha'`).Scan(&st)
	db.Close()
	is(t, "the status line came along", st, "old status")
	lacks(t, "no second import", f.run(a, "", "board").err, "imported")
	is(t, "old local mail is not imported", f.out(a, "", "check"), "")
	if _, err := os.Stat(filepath.Join(box, name)); err != nil {
		t.Error("old file must be kept for rollback")
	}
	contains(t, "doctor reports the migration", f.run(a, "", "doctor").out, "kept for rollback")
}

// Twenty processes send while twenty more run the prompt hook: no message
// lost or duplicated, and every arrival announced at most once.
func TestConcurrentProcesses(t *testing.T) {
	f := newFx(t)
	inbox := f.repo("inbox")
	f.out(inbox, "", "join")
	const n, each = 20, 3
	senders := make([]string, n)
	for i := range senders {
		senders[i] = f.repo(fmt.Sprintf("s%02d", i))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	announced := 0
	re := regexp.MustCompile(`(\d+) unread`)
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for k := 0; k < each; k++ {
				if r := f.run(senders[i], fmt.Sprintf("m%d-%d", i, k), "send", "inbox-inbox"); r.code != 0 {
					t.Errorf("send failed: %s", r.err)
				}
			}
		}(i)
		go func() {
			defer wg.Done()
			for k := 0; k < each; k++ {
				r := f.run(inbox, `{"session_id":"c"}`, "hook", "prompt")
				if re.MatchString(r.out) {
					mu.Lock()
					announced++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	ids := strings.Fields(f.out(inbox, "", "check"))
	if len(ids) != n*each || len(f.hub.sent()) != n*each {
		t.Fatalf("lost or duplicated messages: %d unread, %d sent, want %d", len(ids), len(f.hub.sent()), n*each)
	}
	if announced > n*each {
		t.Errorf("%d notices for %d messages", announced, n*each)
	}
	f.hook(inbox, "prompt", "{}")
	is(t, "nothing left to announce", f.hook(inbox, "prompt", "{}"), "")
}
