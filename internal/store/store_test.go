package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

func TestNoticeOncePerArrival(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("alpha-alpha", "", "", "", now))
	must(t, s.Join("beta-beta", "", "", "", now))
	notified := func(a *Agent) int64 { return a.NotifiedID }
	announce := func() *Notice {
		_, max, err := s.PendingNotice("alpha-alpha", notified)
		must(t, err)
		if max == 0 {
			return nil
		}
		n, err := s.ClaimNotice("alpha-alpha", max, false, "prompt", "", now)
		must(t, err)
		return n
	}
	if announce() != nil {
		t.Fatal("notice with no mail")
	}
	id1, _ := s.Send("beta-beta", "alpha-alpha", "", "older", 0, now, "")
	id2, _ := s.Send("beta-beta", "alpha-alpha", "", "newer", 0, now, "") // same second
	if id2 <= id1 {
		t.Fatalf("ids must grow within one second: %d then %d", id1, id2)
	}
	if n := announce(); n == nil || n.Unread != 2 || n.Senders[0] != "beta-beta" {
		t.Fatalf("first notice = %+v", n)
	}
	if announce() != nil {
		t.Fatal("announced twice")
	}
	must(t, s.Archive(id2, "alpha-alpha", "", now))
	if announce() != nil {
		t.Fatal("archiving the newest re-announced the rest")
	}
	s.Send("beta-beta", "alpha-alpha", "", "newest", 0, now, "")
	if n := announce(); n == nil || n.Unread != 2 {
		t.Fatalf("new arrival not announced: %+v", n)
	}
}

// Twenty writers on separate connections, as twenty hook processes would
// be, plus readers racing to announce. No message may be lost and no
// arrival announced twice.
func TestConcurrentSendAndNotice(t *testing.T) {
	home := t.TempDir()
	s := openT(t, home)
	now := time.Now().Unix()
	const writers, each = 20, 15
	for i := 0; i < writers; i++ {
		must(t, s.Join(fmt.Sprintf("w-%02d", i), "", "", "", now))
	}
	must(t, s.Join("inbox-box", "", "", "", now))

	var wg sync.WaitGroup
	errs := make(chan error, writers*each*2)
	var mu sync.Mutex
	var announced []int64
	stop := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := Open(home)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			for k := 0; k < each; k++ {
				if _, err := c.Send(fmt.Sprintf("w-%02d", i), "inbox-box", "", fmt.Sprintf("m %d %d", i, k), 0, now, ""); err != nil {
					errs <- err
				}
			}
		}(i)
	}
	var rg sync.WaitGroup
	for r := 0; r < 5; r++ {
		rg.Add(1)
		go func() {
			defer rg.Done()
			c, err := Open(home)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, max, err := c.PendingNotice("inbox-box", func(a *Agent) int64 { return a.NotifiedID })
				if err != nil {
					errs <- err
					return
				}
				if max == 0 {
					continue
				}
				n, err := c.ClaimNotice("inbox-box", max, false, "post-tool", "", now)
				if err != nil {
					errs <- err
					return
				}
				if n != nil {
					mu.Lock()
					announced = append(announced, max)
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	rg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	ms, err := s.Unread("inbox-box")
	must(t, err)
	if len(ms) != writers*each {
		t.Fatalf("lost messages: %d of %d", len(ms), writers*each)
	}
	seen := map[int64]bool{}
	for _, m := range announced {
		if seen[m] {
			t.Fatalf("arrival up to id %d announced twice", m)
		}
		seen[m] = true
	}
	sorted := append([]int64(nil), announced...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if a, _ := s.Agent("inbox-box"); len(sorted) > 0 && a.NotifiedID != sorted[len(sorted)-1] {
		t.Fatalf("high-water mark %d is not the last announcement %d", a.NotifiedID, sorted[len(sorted)-1])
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
	if _, err := s.Send("a-wt", "a-wt", "", "x", 0, now, ""); err != nil {
		t.Fatal("ended agent must stay addressable")
	}
}

func TestSweepRetention(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	old := now - 40*Day
	must(t, s.Join("me-me", "", "", "", now))
	must(t, s.Join("stale-stale", "", "", "", old))
	must(t, s.Join("quiet-quiet", "", "", "", now-5*Day))
	unread, _ := s.Send("me-me", "stale-stale", "", "never read", 0, old, "")
	arch, _ := s.Send("stale-stale", "me-me", "", "acted on", 0, old, "")
	must(t, s.Archive(arch, "me-me", "", old))
	must(t, s.Log("send", "x", "", 0, "y/1", 1))
	must(t, s.Sweep("me-me", now))

	if m, _ := s.Message(unread); m == nil {
		t.Fatal("unread mail deleted")
	}
	if m, _ := s.Message(arch); m != nil {
		t.Fatal("old archived mail kept")
	}
	if a, _ := s.Agent("stale-stale"); a == nil || !a.Retired {
		t.Fatal("stale mailbox not retired (or deleted)")
	}
	if a, _ := s.Agent("quiet-quiet"); a.Retired {
		t.Fatal("quiet mailbox inside the stale horizon retired")
	}
	if _, err := s.Send("me-me", "stale-stale", "", "x", 0, now, ""); err != ErrNoMailbox {
		t.Fatalf("send to a retired mailbox: %v", err)
	}
	must(t, s.Join("stale-stale", "", "", "", now))
	if ms, _ := s.Unread("stale-stale"); len(ms) != 1 {
		t.Fatal("rejoining a retired mailbox must bring its unread mail back")
	}
	var n int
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

func TestSearchAndThread(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("a-a", "", "", "", now))
	must(t, s.Join("b-b", "", "", "", now))
	must(t, s.Join("c-c", "", "", "", now))
	q, _ := s.Send("b-b", "a-a", "tokens", "Renamed UserSession.token to access_token", 0, now, "")
	r, _ := s.Send("a-a", "b-b", "", "thanks, rebasing", q, now, "")
	s.Send("b-b", "c-c", "", "token secrets for c only", 0, now, "")
	must(t, s.Archive(q, "a-a", "", now))

	hits, err := s.Search("a-a", "token", 10)
	must(t, err)
	if len(hits) != 1 || hits[0].ID != q {
		t.Fatalf("search = %+v (archived mail must be found, others' must not)", hits)
	}
	if _, err := s.Search("a-a", `"unbalanced AND (`, 10); err != nil {
		t.Fatalf("odd input must not be a syntax error: %v", err)
	}
	th, err := s.Thread(r, "a-a")
	must(t, err)
	if len(th) != 2 || th[0].ID != q || th[1].ReplyTo != q {
		t.Fatalf("thread = %+v", th)
	}
	if _, err := s.Thread(q, "c-c"); err != ErrNotYours {
		t.Fatal("a thread you are not part of must stay private")
	}
}

func TestArchiveConfined(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("a-a", "", "", "", now))
	must(t, s.Join("b-b", "", "", "", now))
	id, _ := s.Send("a-a", "b-b", "", "for b", 0, now, "")
	if err := s.Archive(id, "a-a", "", now); err != ErrNotYours {
		t.Fatalf("archiving a peer's message: %v", err)
	}
	if ms, _ := s.Unread("b-b"); len(ms) != 1 {
		t.Fatal("peer's message moved")
	}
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
	if r.Agents != 3 || r.Retired != 1 || r.Unread != 4 || r.Archived != 1 || r.Sessions != 1 || r.Touched != 1 || r.Events != 1 {
		t.Fatalf("imported %s", r)
	}
	a, _ := s.Agent("alpha-alpha")
	if a.Status != "on auth" {
		t.Fatalf("status %q", a.Status)
	}
	ms, _ := s.Unread("alpha-alpha")
	if len(ms) != 3 || ms[0].Body != "first\n" || ms[2].From != "gamma-gamma" {
		t.Fatalf("unread = %+v", ms)
	}
	// Both announced messages stay announced; the unannounced one is newer.
	if a.NotifiedID != ms[1].ID {
		t.Fatalf("notified_id = %d, want %d", a.NotifiedID, ms[1].ID)
	}
	if id, _ := s.ByLegacyName("alpha-alpha", "20261201-100000-1-11-beta-beta.md"); id != ms[0].ID {
		t.Fatal("legacy filename does not resolve")
	}
	if old, _ := s.Agent("old-old"); old == nil || !old.Retired {
		t.Fatal("retired mailbox not imported as retired")
	}
	if _, err := os.Stat(filepath.Join(mail, "alpha-alpha", "20261201-100000-1-11-beta-beta.md")); err != nil {
		t.Fatal("migration must leave the old files in place")
	}
	s.Close()

	// Idempotent: a second open imports nothing and duplicates nothing.
	s2 := openT(t, home)
	if s2.Migrated != nil {
		t.Fatal("imported twice")
	}
	var n int
	s2.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n)
	if n != 5 {
		t.Fatalf("%d messages after reopening, want 5", n)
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

func TestReportFunnelNested(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("a-a", "", "", "", now))
	must(t, s.Join("b-b", "", "", "", now))
	q, _ := s.Send("b-b", "a-a", "", "q", 0, now-600, "")
	must(t, s.MarkRead(q, "a-a", "", now-300)) // read without a notice
	s.Send("a-a", "b-b", "", "r", q, now-200, "")
	r, err := s.Report(now)
	must(t, err)
	f := r.Funnel
	if !(f.Sent >= f.Noticed && f.Noticed >= f.Read && f.Read >= f.Replied) || f.Replied != 1 {
		t.Fatalf("funnel not nested: %+v", f)
	}
	if store := Median(r.ReplyLatency); store != 400 {
		t.Fatalf("time to reply %d, want 400", store)
	}
}

// FTS5 ships in every modernc.org/sqlite build, which is why search has no
// substring fallback. If a dependency bump ever drops it, this fails first.
func TestFTS5AlwaysPresent(t *testing.T) {
	s := openT(t, t.TempDir())
	var used int
	must(t, s.DB.QueryRow(`SELECT sqlite_compileoption_used('ENABLE_FTS5')`).Scan(&used))
	if used != 1 {
		t.Fatal("this SQLite build has no FTS5")
	}
	if _, err := s.DB.Exec(`SELECT count(*) FROM messages_fts`); err != nil {
		t.Fatal(err)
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
	must(t, s.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d messages imported at open", n)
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

// Notices without a session id cannot be attributed, so they are neither
// "acted on" nor "ignored": they leave the metric alone.
func TestNoticesWithoutSessionAreNotUnacted(t *testing.T) {
	s := openT(t, t.TempDir())
	now := time.Now().Unix()
	must(t, s.Join("a-a", "", "", "", now))
	must(t, s.Log("notify", "a-a", "", 0, "prompt", now-100))      // no session: excluded
	must(t, s.Log("notify", "a-a", "sess-1", 0, "prompt", now-90)) // session, never acted on
	must(t, s.Log("notify", "a-a", "sess-2", 0, "prompt", now-80)) // session, then read
	must(t, s.Log("read", "a-a", "sess-2", 1, "", now-70))
	r, err := s.Report(now)
	must(t, err)
	if r.NoticesWithSession != 2 || r.NoticesUnacted != 1 {
		t.Fatalf("with session %d, unacted %d; want 2 and 1", r.NoticesWithSession, r.NoticesUnacted)
	}
}
