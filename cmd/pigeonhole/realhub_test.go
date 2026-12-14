package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRealHub runs the mail round trip against a real brain hub. It is
// skipped unless PIGEONHOLE_E2E_HUB_URL and PIGEONHOLE_E2E_HUB_TOKEN are set;
// point it at a throwaway server, never a production one: it creates agents.
func TestRealHub(t *testing.T) {
	url, token := os.Getenv("PIGEONHOLE_E2E_HUB_URL"), os.Getenv("PIGEONHOLE_E2E_HUB_TOKEN")
	if url == "" || token == "" {
		t.Skip("set PIGEONHOLE_E2E_HUB_URL and PIGEONHOLE_E2E_HUB_TOKEN to run against a real hub")
	}
	f := newFx(t)
	f.env = append(f.env, "PIGEONHOLE_HUB_URL="+url, "PIGEONHOLE_HUB_TOKEN="+token)
	tag := fmt.Sprint(time.Now().UnixNano() % 1e6)
	a, b := f.repo("alpha"+tag), f.repo("beta"+tag)
	f.out(a, "", "join")
	f.out(b, "", "join")
	an, bn := f.out(a, "", "whoami"), f.out(b, "", "whoami")

	contains(t, "hub status", f.out(a, "", "hub", "status"), "ok in")
	q := f.out(b, "real hub question", "send", an, "-s", "PROJ-812")
	is(t, "check", f.out(a, "", "check"), q)
	contains(t, "prompt hook", f.hook(a, "prompt", "{}"), "1 unread message(s) from "+bn)
	contains(t, "read", f.out(a, "", "read", q), "real hub question")
	r := f.out(a, "real hub answer", "reply", q)
	is(t, "reply arrives", f.out(b, "", "check"), r)
	is(t, "replying marks the question read", f.out(a, "", "check"), "")
	th := f.out(b, "", "thread", r)
	contains(t, "thread has the reply", th, "in-reply-to: "+q)
	contains(t, "thread has the sender's own question", th, "real hub question")
	contains(t, "search", f.out(a, "", "search", "question"), q)
	contains(t, "search covers sent mail", f.out(b, "", "search", "question"), q)
	contains(t, "read <id> of sent mail", f.out(b, "", "read", q), "to: "+an)
	if r := f.run(a, "x", "send", "nobody-"+tag); r.code == 0 || !strings.Contains(r.err, "unknown agent") {
		t.Errorf("send to an unknown agent: %+v", r)
	}
	f.out(b, "", "archive", r)
	is(t, "archive", f.out(b, "", "check"), "")
	f.out(a, "on PROJ-812", "status")
	contains(t, "hub agents", f.out(a, "", "hub", "agents"), "on PROJ-812")
	contains(t, "stats", f.out(a, "", "stats"), "mail (hub "+strings.TrimRight(url, "/"))

	// Offline then back: the queue reaches the real hub once.
	if out := f.runEnv(a, "queued while away", offline, "send", bn).out; !strings.Contains(out, "queued") {
		t.Fatalf("offline send: %q", out)
	}
	f.out(a, "", "check")
	ids := strings.Fields(f.out(b, "", "check"))
	if len(ids) != 1 {
		t.Fatalf("after the flush %s has %v unread, want exactly the queued one", bn, ids)
	}
	contains(t, "queued text", f.out(b, "", "read", ids[0]), "queued while away")
}
