package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An upgraded user's old 0.6 session is still running and still writes into
// mail/. Mail it delivers after the first import must reach the new store,
// once, on session start or sweep; mail from before must not come back.
func TestLegacyMailFromCoexistingSession(t *testing.T) {
	home := t.TempDir()
	mail := writeLegacy(t, home)
	s := openT(t, home)
	if s.Migrated == nil {
		t.Fatal("first import did not run")
	}
	count := func() int {
		var n int
		must(t, s.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n))
		return n
	}
	before := count()
	now := time.Now().Add(2 * time.Second)
	put := func(p, body string, mt time.Time) {
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(body), 0o644))
		must(t, os.Chtimes(p, mt, mt))
	}
	box := filepath.Join(mail, "alpha-alpha")
	late := "20261209-120000-5-15-beta-beta.md"
	put(filepath.Join(box, late), "---\nfrom: beta-beta\nat: 2026-12-09T12:00:00Z\n---\n\nsent by the old plugin\n", now)
	put(filepath.Join(box, ".status"), "old plugin status\n", now)
	// A file older than the migration is not new mail, whatever its name.
	put(filepath.Join(box, "20260101-000000-6-16-beta-beta.md"), "ancient\n", now.Add(-72*time.Hour))
	// A box the first import never saw.
	put(filepath.Join(mail, "delta-delta", ".joined"), "", now)
	put(filepath.Join(mail, "delta-delta", "20261209-120001-7-17-beta-beta.md"), "---\nfrom: beta-beta\n---\n\nto a new box\n", now)

	for i := 0; i < 3; i++ { // idempotent: every sweep sees the same files
		must(t, s.Sweep("zz-zz", now.Unix()))
		if got := count(); got != before+2 {
			t.Fatalf("after sweep %d: %d messages, want %d", i+1, got, before+2)
		}
	}
	ms, _ := s.Unread("alpha-alpha")
	if last := ms[len(ms)-1]; last.Body != "sent by the old plugin\n" || last.From != "beta-beta" {
		t.Fatalf("late message = %+v", last)
	}
	if a, _ := s.Agent("alpha-alpha"); a.Status != "old plugin status" {
		t.Fatalf("status = %q, want the newer .status file", a.Status)
	}
	if id, _ := s.ByLegacyName("alpha-alpha", "20260101-000000-6-16-beta-beta.md"); id != 0 {
		t.Fatal("a file older than the migration was imported")
	}
	if d, _ := s.Agent("delta-delta"); d == nil {
		t.Fatal("new mailbox not created")
	}
	// A status posted through the new version is not overwritten by an older file.
	must(t, s.SetStatus("alpha-alpha", "", "", "new status", "", now.Unix()+60))
	must(t, s.Sweep("zz-zz", now.Unix()+61))
	if a, _ := s.Agent("alpha-alpha"); a.Status != "new status" {
		t.Fatalf("status = %q, an older file overwrote a newer status", a.Status)
	}

	// The old plugin archives what this version already imported.
	must(t, os.Rename(filepath.Join(box, late), filepath.Join(box, "read", late)))
	must(t, s.Sweep("zz-zz", now.Unix()+62))
	id, _ := s.ByLegacyName("alpha-alpha", late)
	if m, _ := s.Message(id); m == nil || m.ArchivedAt == 0 {
		t.Fatalf("archive by the old plugin not followed: %+v", m)
	}
	// ...and a swept archive must not come back as unread mail.
	must(t, s.sweep("zz-zz", now.Unix()+62+ArchiveAge+10))
	// Both archived messages (the fixture's and the late one) are gone; the
	// unread ones stay.
	if got := count(); got != before {
		t.Fatalf("%d messages after the archive aged out, want %d", got, before)
	}
	must(t, s.Sweep("zz-zz", now.Unix()+63+ArchiveAge+10))
	if id, _ := s.ByLegacyName("alpha-alpha", late); id != 0 {
		t.Fatal("a deleted archived message was imported again")
	}
}
