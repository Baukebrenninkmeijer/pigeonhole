package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openT(t *testing.T, home string) *Store {
	t.Helper()
	s, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSanitizeStatusMatchesShell(t *testing.T) {
	cases := map[string]string{
		"on \"auth\"\\stuff\nsecond line": "on authstuff",
		"tabs\tand <tags> & 'quotes'":     "tabs and  tags     quotes",
		strings.Repeat("x", 200):          strings.Repeat("x", 120),
		"trailing   ":                     "trailing",
		"PROJ-812: shared/auth.py (#3)":   "PROJ-812: shared/auth.py (#3)",
	}
	for in, want := range cases {
		if got := SanitizeStatus(in); got != want {
			t.Errorf("SanitizeStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionsAndEnd(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.StartSession("a-wt", "", "", "s1", now))
	must(t, s.StartSession("a-wt", "", "", "s2", now))
	left, err := s.EndSession("a-wt", "s1", now)
	must(t, err)
	if left {
		t.Fatal("first session ending took the agent off the roster")
	}
	left, _ = s.EndSession("a-wt", "s2", now)
	if !left {
		t.Fatal("last session ending kept the agent on the roster")
	}
	live, _ := s.Live(now)
	if len(live) != 0 {
		t.Fatal("ended agent still live")
	}
	if a, _ := s.Agent("a-wt"); a == nil || a.Retired {
		t.Fatal("ended agent must stay on record")
	}
}

func TestSweepRetention(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	old := now - 40*Day
	must(t, s.Join("me-me", "", "", "", now))
	must(t, s.Join("stale-stale", "", "", "", old))
	must(t, s.Join("quiet-quiet", "", "", "", now-5*Day))
	must(t, s.Log("send", "x", "", 0, "y/", 1))
	queued, _ := s.Enqueue(Queued{Sender: "me-me", Kind: "direct", Recipient: "x", Text: "never sent"}, old)
	sent, _ := s.Enqueue(Queued{Sender: "me-me", Kind: "direct", Recipient: "x", Text: "sent long ago"}, old)
	_, err := s.MarkSent(sent, 99, old)
	must(t, err)
	must(t, s.Sweep("me-me", now))

	var n int
	s.DB.QueryRow(`SELECT count(*) FROM outbox WHERE id = ?`, queued).Scan(&n)
	if n != 1 {
		t.Fatal("a queued send must never age out")
	}
	s.DB.QueryRow(`SELECT count(*) FROM outbox WHERE id = ?`, sent).Scan(&n)
	if n != 0 {
		t.Fatal("an old sent outbox row was kept")
	}
	if a, _ := s.Agent("stale-stale"); a == nil || !a.Retired {
		t.Fatal("stale mailbox not retired (or deleted)")
	}
	if a, _ := s.Agent("quiet-quiet"); a.Retired {
		t.Fatal("quiet mailbox inside the stale horizon retired")
	}
	must(t, s.Join("stale-stale", "", "", "", now))
	if a, _ := s.Agent("stale-stale"); a.Retired {
		t.Fatal("rejoining must bring a retired worktree back")
	}
	s.DB.QueryRow(`SELECT count(*) FROM events WHERE at = 1`).Scan(&n)
	if n != 0 {
		t.Fatal("old events not trimmed")
	}
}

func TestClaims(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.AddClaim("a", "k-repo", "src/", now+3600, now))
	var ec *ErrClaimed
	if err := s.AddClaim("b", "k-repo", "src/app.py", now+3600, now); err == nil || !asClaimed(err, &ec) || ec.Claim.Agent != "a" {
		t.Fatalf("claim under a claimed directory: %v", err)
	}
	must(t, s.AddClaim("b", "other-repo", "src/app.py", now+3600, now)) // another repo
	if cs, _ := s.ClaimsAgainst("b", "k-repo", "src/x/y.go", now); len(cs) != 1 {
		t.Fatal("directory claim does not cover a nested file")
	}
	if cs, _ := s.ClaimsAgainst("a", "k-repo", "src/x/y.go", now); len(cs) != 0 {
		t.Fatal("your own claim must not count against you")
	}
	n, _ := s.ReleaseClaim("a", "", "", now)
	if n != 1 {
		t.Fatalf("released %d", n)
	}
	must(t, s.AddClaim("b", "k-repo", "src/app.py", now+3600, now))
}

func asClaimed(err error, ec **ErrClaimed) bool {
	e, ok := err.(*ErrClaimed)
	*ec = e
	return ok
}

// writeLegacy builds a shell-era store: two mailboxes, unread and archived
// mail, markers, a retired box and an event log.
func writeLegacy(t *testing.T, home string) string {
	t.Helper()
	hole := filepath.Join(home, ".pigeonhole")
	mail := filepath.Join(hole, "mail")
	mk := func(p, body string, mt time.Time) {
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(body), 0o644))
		must(t, os.Chtimes(p, mt, mt))
	}
	now := time.Now()
	msg := func(from, at, body string) string {
		return "---\nfrom: " + from + "\nat: " + at + "\n---\n\n" + body
	}
	mk(filepath.Join(mail, "alpha-alpha", ".joined"), "", now)
	mk(filepath.Join(mail, "alpha-alpha", ".status"), "on \"auth\"\n", now)
	mk(filepath.Join(mail, "alpha-alpha", "20261201-100000-1-11-beta-beta.md"), msg("beta-beta", "2026-12-01T10:00:00Z", "first\n"), now)
	mk(filepath.Join(mail, "alpha-alpha", "20261201-110000-2-12-beta-beta.md"), msg("beta-beta", "2026-12-01T11:00:00Z", "second\n"), now)
	mk(filepath.Join(mail, "alpha-alpha", "20261202-090000-3-13-gamma-gamma.md"), "no frontmatter at all\n", now)
	mk(filepath.Join(mail, "alpha-alpha", "read", "20261101-090000-4-14-beta-beta.md"), msg("beta-beta", "2026-11-01T09:00:00Z", "old\n"), now.Add(-24*time.Hour))
	mk(filepath.Join(mail, "alpha-alpha", ".notified"), "20261201-100000-1-11-beta-beta.md\n20261201-110000-2-12-beta-beta.md\n", now)
	mk(filepath.Join(mail, "alpha-alpha", ".sessions", "sess-1"), "", now)
	mk(filepath.Join(mail, "alpha-alpha", ".touched"), fmt.Sprintf("%d\t123-alpha\tsrc/app.py\nNOW[$(pwned)]\t123-alpha\tsrc/x\n", now.Unix()), now)
	mk(filepath.Join(mail, "beta-beta", ".joined"), "", now.Add(-5*24*time.Hour))
	mk(filepath.Join(mail, ".retired", "old-old", ".joined"), "", now.Add(-60*24*time.Hour))
	mk(filepath.Join(mail, ".retired", "old-old", "20261001-000000-0-1-alpha-alpha.md"), msg("alpha-alpha", "2026-10-01T00:00:00Z", "unread in a retired box\n"), now)
	mk(filepath.Join(hole, "events.log"), fmt.Sprintf("%d\tsend\tbeta-beta\talpha-alpha/x.md\nnot\ta line\n", now.Unix()-100), now)
	return mail
}

func TestMigration(t *testing.T) {
	home := t.TempDir()
	mail := writeLegacy(t, home)
	s := openT(t, home)
	r := s.Migrated
	if r == nil {
		t.Fatal("legacy store not imported")
	}
	if r.Agents != 3 || r.Retired != 1 || r.Sessions != 1 || r.Touched != 1 {
		t.Fatalf("imported %s", r)
	}
	a, _ := s.Agent("alpha-alpha")
	if a.Status != "on auth" {
		t.Fatalf("status %q", a.Status)
	}
	if a.NotifiedID != 0 || a.StopID != 0 {
		t.Fatal("old local marks must not carry over to hub ids")
	}
	if hits, _ := s.Touched("someone-else", "123-alpha", "src/app.py", 0); len(hits) != 1 {
		t.Fatal("edit history not imported")
	}
	if old, _ := s.Agent("old-old"); old == nil || !old.Retired {
		t.Fatal("retired mailbox not imported as retired")
	}
	if _, err := os.Stat(filepath.Join(mail, "alpha-alpha", "20261201-100000-1-11-beta-beta.md")); err != nil {
		t.Fatal("migration must leave the old files in place")
	}
	var tables int
	s.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('messages', 'messages_fts')`).Scan(&tables)
	if tables != 0 {
		t.Fatal("a fresh store must have no local mail tables")
	}
	s.Close()

	// Idempotent: a second open imports nothing and duplicates nothing.
	s2 := openT(t, home)
	if s2.Migrated != nil {
		t.Fatal("imported twice")
	}
	var n int
	s2.DB.QueryRow(`SELECT count(*) FROM touched`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d edits after reopening, want 1", n)
	}
}

// Two first runs at once: exactly one imports.
func TestConcurrentFirstOpen(t *testing.T) {
	home := t.TempDir()
	writeLegacy(t, home)
	var wg sync.WaitGroup
	var mu sync.Mutex
	imports := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(home)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			if s.Migrated != nil {
				mu.Lock()
				imports++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if imports != 1 {
		t.Fatalf("%d imports, want 1", imports)
	}
}

// The legacy import belongs to database creation only. A database that
// already has a version never imports at Open, and a later schema version is
// reached through its stepwise migration instead.
func TestLegacyImportOnlyAtVersionZeroAndStepwiseUpgrades(t *testing.T) {
	home := t.TempDir()
	s := openT(t, home) // no mail/ yet: schema v1, nothing imported
	s.Close()
	writeLegacy(t, home)
	s = openT(t, home)
	if s.Migrated != nil {
		t.Fatal("legacy import ran against an existing database")
	}
	var n int
	must(t, s.DB.QueryRow(`SELECT count(*) FROM agents`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d worktrees imported at open", n)
	}
	s.Close()

	old, oldUp := schemaVer, upgrades
	t.Cleanup(func() { schemaVer, upgrades = old, oldUp })
	schemaVer = old + 2
	ran := []int{}
	upgrades = map[int]func(*sql.Tx) error{
		old: func(tx *sql.Tx) error {
			ran = append(ran, old)
			_, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('step1', 'x')`)
			return err
		},
		old + 1: func(tx *sql.Tx) error { ran = append(ran, old+1); return nil },
	}
	s = openT(t, home)
	if s.Migrated != nil {
		t.Fatal("upgrade re-ran the legacy import")
	}
	if len(ran) != 2 || ran[0] != old || ran[1] != old+1 || s.Meta("step1") != "x" {
		t.Fatalf("steps run = %v", ran)
	}
	var v int
	must(t, s.DB.QueryRow(`PRAGMA user_version`).Scan(&v))
	if v != old+2 {
		t.Fatalf("user_version = %d", v)
	}
	s.Close()
	openT(t, home) // already current: no step runs again
	if len(ran) != 2 {
		t.Fatalf("steps ran again: %v", ran)
	}
}

// A first-ever Open from many processes at once: the init lock serialises
// creation. (The e2e suite does the same with real processes.)
func TestConcurrentFirstOpenNoLegacy(t *testing.T) {
	home := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(home)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			if err := s.Join(fmt.Sprintf("a-%d", i), "", "", "", time.Now().Unix()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestNeedsInit(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(HoleDir(home), DBName)
	if !needsInit(path) {
		t.Fatal("a missing file needs init")
	}
	s := openT(t, home)
	s.Close() // last connection closed: WAL checkpointed into the header
	if needsInit(path) {
		t.Fatal("a created database does not need init")
	}
}

func TestIsBusy(t *testing.T) {
	if IsBusy(nil) || IsBusy(errors.New("boom")) {
		t.Fatal("false positive")
	}
	if !IsBusy(errors.New("database is locked (5) (SQLITE_BUSY)")) {
		t.Fatal("busy text not recognised")
	}
}

// A database created by the first 1.0 build (schema 1, local mail) moves to
// schema 2: the marks reset, because they were local message ids and the hub
// counts from its own; the outbox and check time appear; the old mail table
// is left alone.
func TestUpgradeFromLocalMailSchema(t *testing.T) {
	home := t.TempDir()
	dir := HoleDir(home)
	must(t, os.MkdirAll(dir, 0o700))
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, DBName))
	must(t, err)
	for _, q := range []string{
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE agents (name TEXT PRIMARY KEY, repo_key TEXT NOT NULL DEFAULT '', worktree TEXT NOT NULL DEFAULT '',
			joined_at INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '', status_at INTEGER NOT NULL DEFAULT 0,
			retired_at INTEGER, notified_id INTEGER NOT NULL DEFAULT 0, stop_id INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE sessions (agent TEXT NOT NULL, session_id TEXT NOT NULL, started_at INTEGER NOT NULL, seen_at INTEGER NOT NULL, ended_at INTEGER, PRIMARY KEY (agent, session_id))`,
		`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, from_agent TEXT NOT NULL, to_agent TEXT NOT NULL, body TEXT NOT NULL, created_at INTEGER NOT NULL)`,
		`CREATE TABLE touched (agent TEXT NOT NULL, repo_key TEXT NOT NULL, relpath TEXT NOT NULL, at INTEGER NOT NULL)`,
		`CREATE TABLE warned (agent TEXT NOT NULL, peer TEXT NOT NULL, kind TEXT NOT NULL, repo_key TEXT NOT NULL, relpath TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (agent, peer, kind, repo_key, relpath, at)) WITHOUT ROWID`,
		`CREATE TABLE claims (repo_key TEXT NOT NULL, relpath TEXT NOT NULL, agent TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY (repo_key, relpath))`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, event TEXT NOT NULL, agent TEXT NOT NULL DEFAULT '', session TEXT NOT NULL DEFAULT '', msg_id INTEGER, arg TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE hook_stats (day INTEGER NOT NULL, hook TEXT NOT NULL, bucket INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY (day, hook, bucket)) WITHOUT ROWID`,
		`INSERT INTO agents (name, joined_at, status, notified_id, stop_id) VALUES ('a-a', 1, 'on auth', 812, 812)`,
		`INSERT INTO messages (from_agent, to_agent, body, created_at) VALUES ('b-b', 'a-a', 'kept', 1)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	db.Close()
	s := openT(t, home)
	a, err := s.Agent("a-a")
	must(t, err)
	if a == nil || a.Status != "on auth" || a.NotifiedID != 0 || a.StopID != 0 || a.CheckedAt != 0 {
		t.Fatalf("after upgrade: %+v", a)
	}
	if _, err := s.Enqueue(Queued{Sender: "a-a", Kind: "direct", Recipient: "b-b", Text: "x"}, 1); err != nil {
		t.Fatal("outbox missing after upgrade:", err)
	}
	var n int
	s.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n)
	if n != 1 {
		t.Fatal("the upgrade must leave the old mail table alone")
	}
}

// The post-tool check is shared: within the gap exactly one caller wins,
// and a gap of zero (prompt, stop) always wins.
func TestClaimCheckThrottle(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("a-a", "", "", "", now))
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.ClaimCheck("a-a", now, 60)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d checks won inside one minute, want 1", wins)
	}
	if ok, _ := s.ClaimCheck("a-a", now+30, 60); ok {
		t.Fatal("a check 30 s later must wait")
	}
	if ok, _ := s.ClaimCheck("a-a", now+60, 60); !ok {
		t.Fatal("a check a minute later must go")
	}
	if ok, _ := s.ClaimCheck("a-a", now+61, 0); !ok {
		t.Fatal("gap zero always checks")
	}
}

// Notices are high-water marks: one winner per arrival, never again for the
// same or an older id, and session start only ever raises the mark.
func TestNoticeMarks(t *testing.T) {
	s := openT(t, t.TempDir())
	must(t, s.Join("a-a", "", "", "", 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := s.ClaimNotice("a-a", 40, false); ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d hooks announced one arrival", wins)
	}
	if ok, _ := s.ClaimNotice("a-a", 39, false); ok {
		t.Fatal("an older newest id (the newest was archived) is not an arrival")
	}
	if ok, _ := s.ClaimNotice("a-a", 40, true); !ok {
		t.Fatal("the stop mark is separate from the notice mark")
	}
	must(t, s.MarkAnnounced("a-a", 30))
	if a, _ := s.Agent("a-a"); a.NotifiedID != 40 {
		t.Fatalf("session start lowered the mark to %d", a.NotifiedID)
	}
	must(t, s.MarkAnnounced("a-a", 50))
	if ok, _ := s.ClaimNotice("a-a", 50, false); ok {
		t.Fatal("what session start reported must not be announced again")
	}
}

// The outbox hands out rows oldest first, records the hub id exactly once,
// and a refused row stops blocking the queue.
func TestOutboxOrderAndExactlyOnce(t *testing.T) {
	s := openT(t, t.TempDir())
	var ids []int64
	for i := 0; i < 3; i++ {
		id, err := s.Enqueue(Queued{Sender: "a-a", Kind: "direct", Recipient: "b-b", Text: fmt.Sprint("m", i)}, int64(i))
		must(t, err)
		ids = append(ids, id)
	}
	q, _ := s.NextQueued()
	if q == nil || q.ID != ids[0] || q.Text != "m0" || !strings.HasPrefix(q.ClientID, "ph-") {
		t.Fatalf("next = %+v", q)
	}
	if ok, _ := s.MarkSent(ids[0], 101, 5); !ok {
		t.Fatal("first MarkSent must record")
	}
	if ok, _ := s.MarkSent(ids[0], 102, 6); ok {
		t.Fatal("a second MarkSent must not overwrite the hub id")
	}
	must(t, s.MarkFailed(ids[1], "no such agent", 7))
	q, _ = s.NextQueued()
	if q == nil || q.ID != ids[2] {
		t.Fatalf("a refused row must not block the queue: next = %+v", q)
	}
	must(t, s.MarkAttempt(ids[2], "connection refused"))
	if q, _ := s.NextQueued(); q == nil || q.Attempts != 1 {
		t.Fatal("an attempt that did not reach the hub keeps the row queued")
	}
	queued, sent, failed, err := s.OutboxCounts()
	must(t, err)
	if queued != 1 || sent != 1 || failed != 1 {
		t.Fatalf("counts %d %d %d", queued, sent, failed)
	}
}

// One flusher at a time: a live lease is exclusive, renewable by its
// owner, and taken over only once it expires.
func TestLease(t *testing.T) {
	s := openT(t, t.TempDir())
	if ok, _ := s.TakeLease("outbox", "p1", 100, 60); !ok {
		t.Fatal("a free lease must be taken")
	}
	if ok, _ := s.TakeLease("outbox", "p2", 110, 60); ok {
		t.Fatal("a live lease is exclusive")
	}
	if ok, _ := s.TakeLease("outbox", "p1", 150, 60); !ok {
		t.Fatal("the owner renews")
	}
	if ok, _ := s.TakeLease("outbox", "p2", 200, 60); ok {
		t.Fatal("renewed until 210")
	}
	if ok, _ := s.TakeLease("outbox", "p2", 211, 60); !ok {
		t.Fatal("an expired lease is taken over")
	}
	must(t, s.ReleaseLease("outbox", "p1")) // not the owner any more: no effect
	if ok, _ := s.TakeLease("outbox", "p3", 212, 60); ok {
		t.Fatal("a stale owner cannot release someone else's lease")
	}
}
