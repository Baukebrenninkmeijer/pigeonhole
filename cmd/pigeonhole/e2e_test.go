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
	return f
}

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

func TestIdentityAndArchiveConfinement(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	os.MkdirAll(filepath.Join(a, "docs"), 0o755)
	f.out(a, "", "join")
	f.out(b, "", "join")

	is(t, "whoami at repo root", f.out(a, "", "whoami"), "alpha-alpha")
	is(t, "whoami in subdir", f.out(filepath.Join(a, "docs"), "", "whoami"), "alpha-alpha")

	f.out(b, "hi", "send", "alpha-alpha")
	msg := f.out(a, "", "check")
	if msg == "" {
		t.Fatal("send delivers: alpha has no unread mail")
	}

	outside := filepath.Join(f.root, "outside.md")
	os.WriteFile(outside, []byte("x"), 0o644)
	if r := f.run(a, "", "archive", outside); r.code == 0 {
		t.Error("archive must refuse a foreign path")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("outside.md was moved")
	}
	if r := f.run(a, "", "archive", "../../etc/passwd.md"); r.code == 0 || !strings.Contains(r.err, "..") {
		t.Error("archive must refuse ..")
	}

	f.out(a, "y", "send", "beta-beta")
	stolen := f.out(b, "", "check")
	if r := f.run(a, "", "archive", stolen); r.code == 0 {
		t.Error("archive must refuse a peer's mail")
	}
	is(t, "peer's message still there", f.out(b, "", "check"), stolen)
	c := f.repo("gamma")
	f.out(c, "", "join")
	if r := f.run(c, "", "read", stolen); r.code == 0 {
		t.Error("read must refuse mail you neither sent nor received")
	}
	contains(t, "the sender may reread what it sent", f.out(a, "", "read", stolen), "to: beta-beta")
	f.out(a, "", "archive", msg)
	is(t, "archive accepts own mail", f.out(a, "", "check"), "")
}

func TestLivenessHorizonsAndStatus(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")

	// Liveness is joined_at only: a sender cannot resurrect a stale mailbox.
	f.exec(`UPDATE agents SET joined_at = 1577836800 WHERE name = 'beta-beta'`)
	lacks(t, "stale peer hidden", f.out(a, "", "peers"), "beta-beta")
	f.out(a, "z", "send", "beta-beta")
	lacks(t, "send does not fake liveness", f.out(a, "", "peers"), "beta-beta")

	// status is flattened to one safe line.
	f.out(a, "on \"auth\"\\stuff\nsecond line\n", "status")
	db := f.db()
	var st string
	db.QueryRow(`SELECT status FROM agents WHERE name = 'alpha-alpha'`).Scan(&st)
	db.Close()
	is(t, "status is one safe line", st, "on authstuff")
	f.out(b, "", "join")
	if !regexp.MustCompile(`(?m)^alpha-alpha: on authstuff$`).MatchString(f.out(b, "", "board")) {
		t.Error("board shows peer status")
	}
	is(t, "who is board", f.out(b, "", "who"), f.out(b, "", "board"))
	f.out(a, "", "status", "argument", "form")
	contains(t, "status from arguments", f.out(b, "", "board"), "alpha-alpha: argument form")

	// Two horizons: quiet for 5 days is off the roster, not retired, and
	// still addressable.
	f.exec(`INSERT INTO agents (name, joined_at) VALUES ('quiet-quiet', ?)`, time.Now().Unix()-5*86400)
	lacks(t, "quiet mailbox off the roster", f.out(a, "", "peers"), "quiet-quiet")
	f.out(a, "", "sweep")
	f.out(a, "q", "send", "quiet-quiet")

	// Retention: old archived mail goes, unread never does, stale boxes retire.
	old := time.Now().Unix() - 40*86400
	f.exec(`UPDATE agents SET joined_at = ? WHERE name = 'beta-beta'`, old)
	f.exec(`INSERT INTO messages (from_agent, to_agent, body, created_at) VALUES ('x', 'beta-beta', 'old unread', ?)`, old)
	f.exec(`INSERT INTO messages (from_agent, to_agent, body, created_at, archived_at) VALUES ('x', 'alpha-alpha', 'old archived', ?, ?)`, old, old)
	f.out(a, "", "sweep")
	db = f.db()
	var unread, archived, retired int
	db.QueryRow(`SELECT count(*) FROM messages WHERE body = 'old unread'`).Scan(&unread)
	db.QueryRow(`SELECT count(*) FROM messages WHERE body = 'old archived'`).Scan(&archived)
	db.QueryRow(`SELECT count(*) FROM agents WHERE name = 'beta-beta' AND retired_at IS NOT NULL`).Scan(&retired)
	db.Close()
	if unread != 1 || archived != 0 || retired != 1 {
		t.Errorf("retention: unread kept=%d archived left=%d retired=%d", unread, archived, retired)
	}
	if r := f.run(a, "x", "send", "beta-beta"); r.code == 0 {
		t.Error("a retired mailbox must not be addressable")
	}
	f.out(b, "", "join")
	contains(t, "rejoin brings retired mail back", f.out(b, "", "inbox"), "x")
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
	f.out(b, "secret body text", "send", "alpha-alpha")
	out := f.hook(a, "prompt", "{}")
	m := validJSON(t, out)
	if m["hookSpecificOutput"].(map[string]any)["hookEventName"] != "UserPromptSubmit" {
		t.Errorf("prompt notice event name: %s", out)
	}
	contains(t, "prompt hook names count and sender", out, "1 unread message(s) from beta-beta")
	lacks(t, "prompt hook hides message text", out, "secret")
	is(t, "prompt hook says it once", f.hook(a, "prompt", "{}"), "")
	f.out(b, "again", "send", "alpha-alpha") // same second: ids, not names, order it
	contains(t, "prompt hook speaks again on a new arrival", f.hook(a, "prompt", "{}"), "2 unread")

	f.exec(`UPDATE agents SET notified_id = 0 WHERE name = 'alpha-alpha'`)
	f.hook(a, "session-start", "{}")
	is(t, "session start marks mail as announced", f.hook(a, "prompt", "{}"), "")
	for _, id := range strings.Fields(f.out(a, "", "check")) {
		f.out(a, "", "archive", id)
	}

	f.out(b, "third", "send", "alpha-alpha")
	out = f.hook(a, "post-tool", `{"tool_name":"Bash"}`)
	contains(t, "tool-call notice uses its own event name", out, `"hookEventName":"PostToolUse"`)
	is(t, "prompt notice does not repeat a tool-call notice", f.hook(a, "prompt", "{}"), "")
	f.out(b, "fixing the auth tests", "status")
	f.out(b, "fourth", "send", "alpha-alpha")
	contains(t, "notice carries the sender's status", f.hook(a, "prompt", "{}"), "beta-beta (working on: fixing the auth tests)")

	// Stop: once per arrival, never under the loop guard.
	out = f.hook(a, "stop", `{"stop_hook_active":false}`)
	if validJSON(t, out)["decision"] != "block" {
		t.Errorf("stop blocks with unread mail: %s", out)
	}
	lacks(t, "stop hides message text", out, "fourth")
	is(t, "stop blocks once per arrival", f.hook(a, "stop", `{"stop_hook_active":false}`), "")
	f.out(b, "fifth", "send", "alpha-alpha")
	is(t, "stop never blocks under the loop guard", f.hook(a, "stop", `{"stop_hook_active":true}`), "")
	for _, id := range strings.Fields(f.out(a, "", "check")) {
		f.out(a, "", "archive", id)
	}
	is(t, "stop lets an empty inbox finish", f.hook(a, "stop", "{}"), "")

	// Archiving the newest while an older one stays unread is not an arrival.
	f.out(b, "older", "send", "alpha-alpha")
	f.out(b, "newer", "send", "alpha-alpha")
	is(t, "notice stays silent for a subagent", f.hook(a, "post-tool", `{"agent_id":"sub1"}`), "")
	contains(t, "notice fires after a subagent was skipped", f.hook(a, "post-tool", "{}"), "2 unread")
	contains(t, "stop blocks on the pair", f.hook(a, "stop", "{}"), `"decision":"block"`)
	ids := strings.Fields(f.out(a, "", "check"))
	f.out(a, "", "archive", ids[len(ids)-1])
	is(t, "notice silent after archiving the newest", f.hook(a, "post-tool", "{}"), "")
	is(t, "stop silent after archiving the newest", f.hook(a, "stop", "{}"), "")
	f.out(b, "newest", "send", "alpha-alpha")
	contains(t, "notice fires for a genuinely newer message", f.hook(a, "post-tool", "{}"), "2 unread")

	// Malformed or missing input never fails a hook.
	for _, ev := range []string{"session-start", "prompt", "post-tool", "pre-tool", "stop", "session-end", "bogus"} {
		if r := f.run(a, "{not json", "hook", ev); r.code != 0 || r.err != "" {
			t.Errorf("hook %s on bad input: code %d stderr %q", ev, r.code, r.err)
		}
	}
}

func TestReplyThreadSearch(t *testing.T) {
	f := newFx(t)
	a, b := f.repo("alpha"), f.repo("beta")
	f.out(a, "", "join")
	f.out(b, "", "join")
	q := f.out(b, "question about the token rename", "send", "alpha-alpha", "-s", "token rename")
	contains(t, "inbox lists sender and subject", f.out(a, "", "inbox"), "beta-beta")
	contains(t, "inbox lists subject", f.out(a, "", "inbox"), "token rename")
	read := f.out(a, "", "read", q)
	contains(t, "read prints the body", read, "question about the token rename")
	contains(t, "read prints frontmatter", read, "from: beta-beta")
	reply := f.out(a, "answer", "reply", q)
	is(t, "reply reaches the sender", f.out(b, "", "check"), reply)
	contains(t, "reply keeps the subject", f.out(b, "", "read", reply), "subject: Re: token rename")
	th := f.out(b, "", "thread", reply)
	if strings.Index(th, "question about") > strings.Index(th, "answer") || !strings.Contains(th, "in-reply-to: "+q) {
		t.Errorf("thread shows the conversation in order:\n%s", th)
	}
	f.out(a, "", "archive", q)
	contains(t, "search finds archived mail", f.out(a, "", "search", "toke"), "archived")
	is(t, "search is your own mail only", f.out(f.repo("gamma"), "", "search", "token"), "")
	if r := f.run(a, "", "search"); r.code == 0 {
		t.Error("search needs text")
	}
	// read with no ids prints all unread and marks them read.
	f.out(b, "one", "send", "alpha-alpha")
	f.out(b, "two", "send", "alpha-alpha")
	all := f.out(a, "", "read")
	if !strings.Contains(all, "one") || !strings.Contains(all, "two") {
		t.Errorf("read with no ids: %s", all)
	}
	if strings.Contains(f.out(a, "", "inbox"), "*") {
		t.Error("read marks messages as opened")
	}
	if r := f.run(a, "", "send", "nobody-here"); r.code == 0 || !strings.Contains(r.err, "no mailbox") {
		t.Error("send to an unknown name fails loudly")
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
	f.out(a, "late", "send", "alpha-wt")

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
	for i := 0; i < 2; i++ {
		f.out(b, "ping", "send", "alpha-alpha")
		f.hook(a, "stop", "{}")
		for _, id := range strings.Fields(f.out(a, "", "check")) {
			f.out(a, "", "archive", id)
		}
	}
	f.hook(wt, "post-tool", fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q}}`, filepath.Join(wt, "src", "x.go")))
	f.hook(a, "pre-tool", fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q}}`, filepath.Join(a, "src", "x.go")))
	f.out(a, "heads up", "send", "alpha-wt")

	st := f.out(a, "", "stats")
	contains(t, "stats counts stop blocks", st, "stops blocked     2")
	contains(t, "stats reports time to read", st, "time to read      median")
	contains(t, "stats counts collision warnings", st, "collision warns   1")
	contains(t, "stats counts coordination", st, "warns answered    1")
	contains(t, "stats has the funnel", st, "delivery funnel")
	contains(t, "stats has hook health", st, "post-tool")

	page := f.out(a, "", "dashboard")
	html, err := os.ReadFile(page)
	if err != nil || !bytes.Contains(html, []byte("</html>")) {
		t.Fatal("dashboard writes a page")
	}
	contains(t, "dashboard lists agents", string(html), "alpha-wt")
	lacks(t, "dashboard has no scripts", string(html), "<script")
	lacks(t, "dashboard has no bodies", string(html), "heads up")

	// Old events are trimmed by sweep; recent ones stay.
	f.exec(`INSERT INTO events (at, event, agent, arg) VALUES (1, 'send', 'old', 'x/y')`)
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
	os.Remove(filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole"))
	d = f.run(a, "", "doctor")
	contains(t, "doctor flags a broken symlink", d.out, "MISSING")
	if d.code == 0 {
		t.Error("doctor exits nonzero on problems")
	}
	g := newFx(t)
	d = g.run(g.repo("fresh"), "", "doctor")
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

	r := f.run(a, "", "check")
	if r.code != 0 || strings.TrimSpace(r.out) == "" {
		t.Fatalf("check after migration: %+v", r)
	}
	contains(t, "migration announces itself once", r.err, "imported the old mail store")
	lacks(t, "no second import", f.run(a, "", "check").err, "imported")
	contains(t, "migrated body", f.out(a, "", "read"), "legacy hello")
	// A path from before the upgrade still archives.
	f.out(a, "", "archive", filepath.Join(box, name))
	is(t, "legacy path archived", f.out(a, "", "check"), "")
	if _, err := os.Stat(filepath.Join(box, name)); err != nil {
		t.Error("old file must be kept for rollback")
	}
	contains(t, "doctor reports the migration", f.run(a, "", "doctor").out, "kept for rollback")
}

// Twenty processes at once, each sending and announcing: no message lost,
// and every arrival announced at most once across all of them.
func TestConcurrentProcesses(t *testing.T) {
	f := newFx(t)
	inbox := f.repo("inbox")
	f.out(inbox, "", "join")
	const n, each = 20, 5
	senders := make([]string, n)
	for i := range senders {
		senders[i] = f.repo(fmt.Sprintf("s%02d", i))
		f.out(senders[i], "", "join")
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
				r := f.run(inbox, `{"session_id":"c"}`, "hook", "post-tool")
				if m := re.FindStringSubmatch(r.out); m != nil {
					mu.Lock()
					announced++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	ids := strings.Fields(f.out(inbox, "", "check"))
	if len(ids) != n*each {
		t.Fatalf("lost messages: %d of %d", len(ids), n*each)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
	db := f.db()
	var notices, maxID, mark int
	db.QueryRow(`SELECT count(*) FROM events WHERE event = 'notify'`).Scan(&notices)
	db.QueryRow(`SELECT max(id) FROM messages`).Scan(&maxID)
	db.QueryRow(`SELECT notified_id FROM agents WHERE name = 'inbox-inbox'`).Scan(&mark)
	db.Close()
	if notices != announced {
		t.Errorf("%d notices printed but %d logged", announced, notices)
	}
	// Every notice advanced the mark, so there can be at most one per message.
	if announced > n*each {
		t.Errorf("%d notices for %d messages", announced, n*each)
	}
	// One more call catches anything that arrived after the last notice; then silence.
	f.hook(inbox, "post-tool", "{}")
	is(t, "nothing left to announce", f.hook(inbox, "post-tool", "{}"), "")
}
