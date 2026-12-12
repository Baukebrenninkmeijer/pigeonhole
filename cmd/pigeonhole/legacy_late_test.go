package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An old session of the shell version keeps writing into mail/ after the
// upgrade. Its mail arrives on the next session start, once, and is
// announced like any other.
func TestOldPluginMailArrivesAfterUpgrade(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	f.out(a, "", "join") // upgraded: the store exists, nothing legacy yet
	box := filepath.Join(f.home, ".pigeonhole", "mail", "alpha-alpha")
	os.MkdirAll(box, 0o755)
	msg := "---\nfrom: beta-beta\nat: 2026-12-09T12:00:00Z\n---\n\nfrom a session that was never restarted\n"
	name := "20261209-120000-1-11-beta-beta.md"
	os.WriteFile(filepath.Join(box, name), []byte(msg), 0o644)
	future := time.Now().Add(3 * time.Second)
	os.Chtimes(filepath.Join(box, name), future, future)

	out := f.hook(a, "session-start", `{"session_id":"s1"}`)
	contains(t, "session-start announces the old plugin's mail", out, "1 unread message(s)")
	contains(t, "body is readable", f.out(a, "", "read"), "never restarted")
	f.hook(a, "session-start", `{"session_id":"s2"}`)
	ids := strings.Fields(f.out(a, "", "check"))
	if len(ids) != 1 {
		t.Fatalf("imported %d times: %v", len(ids), ids)
	}
	f.out(a, "", "archive", ids[0])
	f.out(a, "", "sweep")
	f.hook(a, "session-start", `{"session_id":"s3"}`)
	is(t, "an archived message does not come back", f.out(a, "", "check"), "")
}
