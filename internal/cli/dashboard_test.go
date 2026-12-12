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
	channels := []string{"post-tool", "post-tool", "post-tool", "prompt", "session-start"}
	subjects := []string{"auth token rename", "schema change in orders", "handing off the migration", "claiming shared/auth.py", "CI is red on main", ""}
	for d := 0; d < 30; d++ {
		base := now - int64(29-d)*day
		wday := time.Unix(base, 0).Weekday()
		count := 3 + rng.Intn(6)
		if wday == time.Saturday || wday == time.Sunday {
			count = rng.Intn(3)
		}
		for k := 0; k < count; k++ {
			from := agents[rng.Intn(len(agents))]
			to := agents[rng.Intn(len(agents))]
			if from.name == to.name || from.gone {
				continue
			}
			at := base - int64(9+rng.Intn(9))*3600 + int64(rng.Intn(3600))
			if at > now {
				continue
			}
			id, err := s.Send(from.name, to.name, subjects[rng.Intn(len(subjects))], "synthetic body", 0, at, sid(from.name, 0))
			must(t, err)
			if to.gone && d > 22 {
				continue // left unread: the recipient is gone
			}
			ch := channels[rng.Intn(len(channels))]
			noticed := at + int64(30+rng.Intn(600))
			ss := sid(to.name, 0)
			if noticed > now {
				continue
			}
			s.DB.Exec(`UPDATE messages SET noticed_at = ?, noticed_via = ?, noticed_session = ? WHERE id = ?`, noticed, ch, ss, id)
			must(t, s.Log("notify", to.name, ss, 0, ch, noticed))
			lat := int64(math.Exp(rng.NormFloat64()*1.3 + 6.6)) // median about 12 minutes
			if rng.Intn(8) == 0 {
				// The noticing session never acted; another one read it hours later.
				ss = sid(to.name, 1)
				lat = int64(2+rng.Intn(5)) * 3600
			}
			read := noticed + lat
			if read > now {
				continue
			}
			must(t, s.MarkRead(id, to.name, ss, read))
			must(t, s.Archive(id, to.name, ss, read+int64(rng.Intn(300))))
			if rng.Intn(3) == 0 {
				r := read + int64(60+rng.Intn(1800))
				if r < now {
					_, err := s.Send(to.name, from.name, "", "synthetic reply", id, r, ss)
					must(t, err)
				}
			}
		}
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
				id, err := s.Send(a.name, b.name, "", "synthetic heads-up", 0, at+120, "")
				must(t, err)
				if r := at + 120 + int64(300+rng.Intn(3000)); r < now && !b.gone {
					must(t, s.Archive(id, b.name, sid(b.name, 0), r))
				}
			}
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

// TestDashboardSynthetic renders a month of synthetic data. Set
// PIGEONHOLE_DASHBOARD_OUT to a file path to keep the page, which is how the
// screenshots in the docs are made.
func TestDashboardSynthetic(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(home)
	must(t, err)
	defer s.Close()
	now := time.Date(2026, 12, 11, 16, 20, 0, 0, time.Local).Unix()
	seedSynthetic(t, s, now)
	r, err := s.Report(now)
	must(t, err)
	if r.Funnel.Sent == 0 || len(r.ReadLatency) == 0 || r.SharedMailboxes == 0 || r.Unread == 0 {
		t.Fatalf("synthetic data too thin: %+v", r.Funnel)
	}
	out := filepath.Join(home, "d.html")
	must(t, writeDashboard(out, r, time.Unix(now, 0)))
	b, err := os.ReadFile(out)
	must(t, err)
	for _, want := range []string{"</html>", "api-dubai", "From send to reply", "gone"} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	if bytes.Contains(b, []byte("<script")) || bytes.Contains(b, []byte("synthetic body")) {
		t.Error("dashboard must have no scripts and no message bodies")
	}
	if p := os.Getenv("PIGEONHOLE_DASHBOARD_OUT"); p != "" {
		must(t, os.WriteFile(p, b, 0o644))
		var buf bytes.Buffer
		writeStats(&buf, r)
		os.WriteFile(p+".stats.txt", buf.Bytes(), 0o644)
	}
}

// Every value is escaped: a name or status that reached the database
// without going through the sanitizers still cannot inject markup.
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
	out := filepath.Join(home, "d.html")
	must(t, writeDashboard(out, r, time.Now()))
	b, _ := os.ReadFile(out)
	if bytes.Contains(b, []byte("<img")) || bytes.Contains(b, []byte("<script")) {
		t.Fatal("unescaped markup in dashboard")
	}
	if !bytes.Contains(b, []byte("&lt;img")) {
		t.Fatal("expected the escaped name in the page")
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
	must(t, writeDashboard(out, r, time.Now()))
	b, _ := os.ReadFile(out)
	for _, want := range []string{"No mail sent yet", "Nobody here yet", "No hook runs recorded"} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("empty dashboard lacks the %q empty state", want)
		}
	}
	if p := os.Getenv("PIGEONHOLE_DASHBOARD_EMPTY_OUT"); p != "" {
		os.WriteFile(p, b, 0o644)
	}
}
