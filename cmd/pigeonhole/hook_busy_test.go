package main

import (
	"context"
	"testing"
	"time"
)

// A hook that finds the database write-locked skips quietly and fast; the
// mail it would have announced is announced by the next one.
func TestHookSkipsQuietlyWhenDatabaseIsLocked(t *testing.T) {
	f := newFx(t)
	inbox := f.repo("inbox")
	other := f.repo("other")
	f.out(inbox, "", "join")
	f.out(other, "", "join")
	f.out(other, "hello", "send", "inbox-inbox")

	db := f.db()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r := f.run(inbox, `{"session_id":"x"}`, "hook", "prompt")
	elapsed := time.Since(start)
	if r.code != 0 || r.out != "" || r.err != "" {
		t.Fatalf("a locked database must be skipped quietly: %+v", r)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the hook waited %s for the lock", elapsed)
	}
	conn.ExecContext(context.Background(), "ROLLBACK")
	conn.Close()

	contains(t, "the arrival is announced afterwards", f.hook(inbox, "prompt", `{"session_id":"x"}`), "new mail for inbox-inbox")
}
