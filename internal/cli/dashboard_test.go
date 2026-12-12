package cli

import (
	"bytes"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// seedSynthetic fills a store with a month of made-up activity: placeholder
// agent names only, never real ones, because the repo is public and the
// screenshots in the PR are rendered from this.
func seedSynthetic(t *testing.T, s *store.Store, now int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	type ag struct {
		name, status string
		gone         bool
	}
	agents := []ag{
		{"api-dubai", "PROJ-812: reworking auth in shared/auth.py and the API callers", false},
		{"api-seville", "", false},
		{"web-castries", "migrating the settings page to the new form components", false},
		{"web-osaka", "PROJ-790: dark mode tokens", false},
		{"billing-accra-v2", "bumping the payments SDK to 4.2", false},
		{"billing-accra", "", false},
		{"docs-lima", "rewriting the quickstart", false},
		{"infra-tallinn", "terraform: moving the queue to the new VPC", false},
		{"search-oslo", "reindex job for the catalogue", false},
		{"ml-nairobi", "", true},
		{"api-quito", "flaky test in tests/test_orders.py", true},
		{"web-hanoi", "", false},
	}
	day := int64(store.Day)
	for i, a := range agents {
		joined := now - int64(rng.Intn(20))*3600
		if a.gone {
			joined = now - 4*day - int64(i)*3600
		}
		must(t, s.Join(a.name, "1234-"+strings.SplitN(a.name, "-", 2)[0], "/work/"+a.name, "", joined))
		if a.status != "" {
			must(t, s.SetStatus(a.name, "", "", a.status, "", joined))
		}
	}
	sid := func(name string, k int) string { return name + "-s" + string(rune('a'+k)) }
	for i, a := range agents {
		for d := 0; d < 30; d += 1 + rng.Intn(3) {
			if a.gone && d > 24 {
				break
			}
			start := now - int64(29-d)*day - 8*3600 + int64(rng.Intn(4*3600))
			if start > now {
				continue
			}
			end := start + int64(1+rng.Intn(6))*3600
			n := 1
			if i%4 == 0 && rng.Intn(3) == 0 {
				n = 2 + rng.Intn(2) // a shared worktree
			}
			for k := 0; k < n; k++ {
				must(t, s.StartSession(a.name, "", "", sid(a.name, k), start+int64(k)*600))
				if end < now-3600 {
					s.EndSession(a.name, sid(a.name, k), end)
				}
			}
		}
	}
	// Everyone still working rejoined today; session ends above backdated them.
	for _, a := range agents {
		if !a.gone {
			must(t, s.Join(a.name, "", "", "", now-int64(rng.Intn(10*3600))))
		}
	}
	for d := 0; d < 30; d++ {
		base := now - int64(29-d)*day
		for k := 0; k < 15+rng.Intn(40); k++ {
			a := agents[rng.Intn(len(agents))]
			at := base - int64(rng.Intn(10*3600))
			if at < now {
				must(t, s.Log("edit", a.name, "", 0, "src/app.py", at))
			}
		}
		for k := 0; k < rng.Intn(3); k++ {
			a, b := agents[rng.Intn(5)], agents[5+rng.Intn(5)]
			at := base - int64(rng.Intn(8*3600))
			must(t, s.Log("warn", a.name, "", 0, b.name, at))
			if rng.Intn(2) == 0 {
				must(t, s.Log("send", a.name, "", 0, b.name+"/", at+120))
			}
		}
		for k := 0; k < 2+rng.Intn(6); k++ {
			a := agents[rng.Intn(len(agents))]
			must(t, s.Log("send", a.name, "", 0, "hermes/", base-int64(9+rng.Intn(9))*3600))
		}
		must(t, s.Log("status", agents[rng.Intn(len(agents))].name, "", 0, "", base-int64(rng.Intn(9*3600))))
	}
	must(t, s.AddClaim("api-dubai", "1234-api", "shared/auth.py", now+3*3600, now-1800))
	must(t, s.AddClaim("web-osaka", "1234-web", "src/theme/", now+5400, now-600))
	must(t, s.AddClaim("billing-accra-v2", "1234-billing", "sdk/", now-3600, now-5*3600))
	must(t, s.Log("guard-block", "billing-accra", "", 0, "billing-accra-v2", now-4*3600))
	for _, h := range []struct {
		name string
		n    int
		ms   float64
	}{{"post-tool", 4200, 1.4}, {"prompt", 610, 1.6}, {"pre-tool", 980, 1.9}, {"stop", 300, 1.3}, {"session-start", 140, 4.5}, {"session-end", 120, 1.8}} {
		for k := 0; k < h.n; k++ {
			ms := h.ms * math.Exp(rng.NormFloat64()*0.5)
			must(t, s.RecordHook(h.name, ms, now-int64(rng.Intn(14))*day))
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// syntheticHub is a hub stats payload with made-up agents and numbers, in
// the exact shape GET /hub/api/stats returns.
func syntheticHub(now int64) *hub.Stats {
	rng := rand.New(rand.NewSource(7))
	h := &hub.Stats{Days: 14, Now: now}
	day := int64(store.Day)
	sent, read := 0, 0
	for d := 0; d < 14; d++ {
		t := time.Unix(now-int64(13-d)*day, 0)
		n := 6 + rng.Intn(14)
		if wd := t.Weekday(); wd == time.Saturday || wd == time.Sunday {
			n = rng.Intn(5)
		}
		r := max(0, n-rng.Intn(4))
		sent, read = sent+n, read+r
		h.Daily = append(h.Daily, struct {
			Day  string `json:"day"`
			Sent int    `json:"sent"`
			Read int    `json:"read"`
		}{t.Format("2006-01-02"), n, r})
	}
	ptr := func(v int64) *int64 { return &v }
	str := func(v string) *string { return &v }
	rate := func(v float64) *float64 { return &v }
	h.KPIs.Messages, h.KPIs.OpenAsks, h.KPIs.Unread = sent, 3, 7
	h.KPIs.MedianReadS, h.KPIs.ActiveAgents, h.KPIs.Agents, h.KPIs.FailedDeliveries = ptr(14*60), 7, 9, 1
	h.Funnel.Sent, h.Funnel.Delivered, h.Funnel.Read, h.Funnel.Replied = sent+12, sent+5, read, read/3
	h.Aging = map[string]int{"<1h": 3, "1-6h": 2, "6-24h": 1, "1-3d": 0, ">3d": 1}
	h.Deliveries = map[string]hub.Delivery{"hermes": {Configured: true, OK: 41, Pending: 1, Failed: 1}, "discord": {Configured: true, OK: sent}}
	for _, a := range []struct {
		name, client, status string
		sent, recv, unread   int
		seen                 int64
		rate                 float64
		ttr                  int64
	}{
		{"hermes", "hermes", "checking disk usage on the build host", 38, 44, 1, 120, 0.97, 95},
		{"api-dubai", "claude-code", "PROJ-812: reworking auth in shared/auth.py", 21, 17, 2, 600, 0.88, 11 * 60},
		{"grokbot", "grokbot", "", 12, 9, 0, 3 * 3600, 1, 40 * 60},
		{"web-osaka", "claude-code", "PROJ-790: dark mode tokens", 9, 14, 0, 1800, 1, 7 * 60},
		{"codex", "codex", "", 6, 8, 1, 5 * 3600, 0.75, 2 * 3600},
		{"billing-accra-v2", "claude-code", "bumping the payments SDK to 4.2", 7, 6, 0, 2 * 3600, 1, 22 * 60},
		{"docs-lima", "claude-code", "rewriting the quickstart", 3, 5, 0, 9 * 3600, 1, 35 * 60},
		{"infra-tallinn", "claude-code", "", 4, 2, 0, 20 * 3600, 1, 4 * 60},
		{"ml-nairobi", "claude-code", "", 2, 4, 3, 4 * day, 0.25, 6 * 3600},
	} {
		h.Agents = append(h.Agents, hub.StatsAgent{Name: a.name, Client: str(a.client), Status: str(a.status), LastSeen: ptr(now - a.seen),
			Sent: a.sent, Received: a.recv, Read: int(float64(a.recv) * a.rate), ReadRate: rate(a.rate), MedianReadS: ptr(a.ttr), Unread: a.unread})
	}
	return h
}

func synthetic(t *testing.T) (*fullReport, int64) {
	t.Helper()
	s, err := store.Open(t.TempDir())
	must(t, err)
	t.Cleanup(func() { s.Close() })
	now := time.Date(2026, 12, 11, 16, 20, 0, 0, time.Local).Unix()
	seedSynthetic(t, s, now)
	r, err := s.Report(now)
	must(t, err)
	if r.SharedWorktrees == 0 || r.Totals["warn"] == 0 || r.WarningsCoordinated == 0 {
		t.Fatalf("synthetic data too thin: %+v", r)
	}
	return &fullReport{Local: r, Hub: syntheticHub(now), HubURL: "https://hub.example.invalid"}, now
}

// TestDashboardSynthetic renders a month of synthetic data. Set
// PIGEONHOLE_DASHBOARD_OUT to a file path to keep the page, which is how the
// screenshots in the docs are made; the unavailable-hub variant is written
// next to it as <path>.offline.html.
func TestDashboardSynthetic(t *testing.T) {
	fr, now := synthetic(t)
	out := filepath.Join(t.TempDir(), "d.html")
	must(t, writeDashboard(out, fr, time.Unix(now, 0)))
	b, err := os.ReadFile(out)
	must(t, err)
	for _, want := range []string{"</html>", "api-dubai", "hermes", "From send to reply", "Agents on the hub", "Collisions", "Hook health"} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	if bytes.Contains(b, []byte("<script")) || bytes.Contains(b, []byte("unavailable")) {
		t.Error("dashboard must have no scripts, and the hub answered")
	}

	fr.Hub, fr.HubErr = nil, "hub unreachable: dial tcp: connection refused"
	off := filepath.Join(t.TempDir(), "off.html")
	must(t, writeDashboard(off, fr, time.Unix(now, 0)))
	ob, err := os.ReadFile(off)
	must(t, err)
	for _, want := range []string{"Mail numbers are unavailable", "connection refused", "hub.example.invalid", "Collisions", "api-dubai", "Hook health"} {
		if !bytes.Contains(ob, []byte(want)) {
			t.Errorf("offline dashboard lacks %q", want)
		}
	}
	if bytes.Contains(ob, []byte("Agents on the hub")) {
		t.Error("offline dashboard must not show hub sections")
	}
	if p := os.Getenv("PIGEONHOLE_DASHBOARD_OUT"); p != "" {
		must(t, os.WriteFile(p, b, 0o644))
		must(t, os.WriteFile(p+".offline.html", ob, 0o644))
		var buf bytes.Buffer
		fr.Hub = syntheticHub(now)
		writeStats(&buf, fr)
		os.WriteFile(p+".stats.txt", buf.Bytes(), 0o644)
	}
}

// Every value is escaped: a name or status that reached the database or
// came from the hub without going through the sanitizers still cannot
// inject markup.
func TestDashboardEscapes(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(home)
	must(t, err)
	defer s.Close()
	now := time.Now().Unix()
	_, err = s.DB.Exec(`INSERT INTO agents (name, joined_at, status) VALUES (?, ?, ?)`, `<img src=x onerror=alert(1)>`, now, `</td><script>alert(1)</script>`)
	must(t, err)
	r, err := s.Report(now)
	must(t, err)
	h := syntheticHub(now)
	evil := `</td><script>alert(2)</script>`
	h.Agents[0].Status = &evil
	out := filepath.Join(home, "d.html")
	must(t, writeDashboard(out, &fullReport{Local: r, Hub: h}, time.Now()))
	b, _ := os.ReadFile(out)
	if bytes.Contains(b, []byte("<img")) || bytes.Contains(b, []byte("<script")) {
		t.Fatal("unescaped markup in dashboard")
	}
	if !bytes.Contains(b, []byte("&lt;img")) || !bytes.Contains(b, []byte("&lt;script&gt;alert(2)")) {
		t.Fatal("expected the escaped values in the page")
	}
}

func TestDashboardEmpty(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(home)
	must(t, err)
	defer s.Close()
	r, err := s.Report(time.Now().Unix())
	must(t, err)
	out := filepath.Join(home, "d.html")
	empty := &hub.Stats{Days: 14, Aging: map[string]int{}}
	must(t, writeDashboard(out, &fullReport{Local: r, Hub: empty}, time.Now()))
	b, _ := os.ReadFile(out)
	for _, want := range []string{"No mail in this window", "Inbox zero", "Nobody on the hub yet", "Nobody here yet", "No hook runs recorded"} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("empty dashboard lacks the %q empty state", want)
		}
	}
	if p := os.Getenv("PIGEONHOLE_DASHBOARD_EMPTY_OUT"); p != "" {
		os.WriteFile(p, b, 0o644)
	}
}
