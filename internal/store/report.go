package store

import (
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Report is every local number stats and the dashboard show: the board,
// sessions, collisions, claims and hook health. Mail numbers come from the
// hub. It is computed from the events table and the current state of the
// other tables, nothing else.
type Report struct {
	Now      int64
	LogSince int64 // oldest event, 0 when there are none

	Known, Retired, Live, LiveWithStatus int

	Totals, Last7 map[string]int // event counts by name

	SharedWorktrees  int    // worktrees that had more than one session at once
	MaxConcurrency   int    // the most sessions one worktree had at once
	MaxConcurrentBox string // which one

	WarningsCoordinated int // collision warnings followed by a send to that peer within 10 min
	ClaimsActive        int
	ClaimsExpired       int
	Agents              []AgentRow
	Hooks               []HookRow
	Heat                [7][24]int
	HeatMax             int
}

// AgentRow is one line of the per-worktree table.
type AgentRow struct {
	Name          string
	Edits, Warned int
	Sessions      int
	MaxConcurrent int
	LastSeen      int64
	Status        string
	OnRoster      bool
	Retired       bool
}

// HookRow is one hook's invocation count and duration percentiles.
type HookRow struct {
	Hook     string
	N, N7    int
	P50, P95 string
}

// Count is a labelled count.
type Count struct {
	Label string
	N     int
}

// Pct returns a/b as a whole percentage, -1 when b is zero.
func Pct(a, b int) int {
	if b <= 0 {
		return -1
	}
	return a * 100 / b
}

type ev struct {
	at    int64
	event string
	agent string
	arg   string
}

// Report computes every local metric. It reads; it never writes.
func (s *Store) Report(now int64) (*Report, error) {
	r := &Report{Now: now, Totals: map[string]int{}, Last7: map[string]int{}}
	db := s.DB

	var since sql.NullInt64
	db.QueryRow(`SELECT min(at) FROM events`).Scan(&since)
	r.LogSince = nullInt(since)

	if err := eachRow(db, `SELECT event, count(*), sum(at >= ?) FROM events GROUP BY event`, []any{now - 7*Day}, func(rs *sql.Rows) error {
		var e string
		var n, w int
		if err := rs.Scan(&e, &n, &w); err != nil {
			return err
		}
		r.Totals[e], r.Last7[e] = n, w
		return nil
	}); err != nil {
		return nil, err
	}

	// Agents and sessions.
	agents, err := s.Agents()
	if err != nil {
		return nil, err
	}
	sessions := map[string][]span{}
	lastSeen := map[string]int64{}
	eachRow(db, `SELECT agent, started_at, COALESCE(ended_at, seen_at), ended_at IS NULL FROM sessions`, nil, func(rs *sql.Rows) error {
		var a string
		var st, en int64
		var open bool
		rs.Scan(&a, &st, &en, &open)
		if open && en >= now-SessionStale {
			en = now // still running
		}
		sessions[a] = append(sessions[a], span{st, en})
		if en > lastSeen[a] {
			lastSeen[a] = en
		}
		return nil
	})
	maxConc := map[string]int{}
	for a, ss := range sessions {
		maxConc[a] = maxOverlap(ss)
		if maxConc[a] > 1 {
			r.SharedWorktrees++
		}
		if maxConc[a] > r.MaxConcurrency || (maxConc[a] == r.MaxConcurrency && a < r.MaxConcurrentBox) {
			r.MaxConcurrency, r.MaxConcurrentBox = maxConc[a], a
		}
	}
	perAgent := map[string]map[string]int{}
	eachRow(db, `SELECT agent, event, count(*) FROM events WHERE event IN ('edit', 'warn') GROUP BY 1, 2`, nil, func(rs *sql.Rows) error {
		var a, e string
		var n int
		rs.Scan(&a, &e, &n)
		if perAgent[a] == nil {
			perAgent[a] = map[string]int{}
		}
		perAgent[a][e] = n
		return nil
	})
	for _, a := range agents {
		row := AgentRow{Name: a.Name, Status: a.Status, Retired: a.Retired,
			Sessions: len(sessions[a.Name]), MaxConcurrent: maxConc[a.Name],
			Edits: perAgent[a.Name]["edit"], Warned: perAgent[a.Name]["warn"]}
		row.OnRoster = !a.Retired && a.JoinedAt > now-BoardAge
		row.LastSeen = max(a.JoinedAt, lastSeen[a.Name], a.StatusAt)
		if a.Retired {
			r.Retired++
		} else {
			r.Known++
			if row.OnRoster {
				r.Live++
				if a.Status != "" {
					r.LiveWithStatus++
				}
			}
		}
		if row.OnRoster || row.Sessions > 0 || row.Edits > 0 {
			r.Agents = append(r.Agents, row)
		}
	}
	sort.Slice(r.Agents, func(i, j int) bool {
		a, b := r.Agents[i], r.Agents[j]
		if a.OnRoster != b.OnRoster {
			return a.OnRoster
		}
		if a.LastSeen != b.LastSeen {
			return a.LastSeen > b.LastSeen
		}
		return a.Name < b.Name
	})

	// A collision warning counts as answered when the warned agent sent
	// that peer a message within ten minutes. Sends are logged locally with
	// the recipient as "<name>/" even though the message lives in the hub.
	var evs []ev
	if err := eachRow(db, `SELECT at, event, agent, arg FROM events WHERE event IN ('warn', 'send') ORDER BY at, id`, nil, func(rs *sql.Rows) error {
		var e ev
		if err := rs.Scan(&e.at, &e.event, &e.agent, &e.arg); err != nil {
			return err
		}
		evs = append(evs, e)
		return nil
	}); err != nil {
		return nil, err
	}
	for i, e := range evs {
		if e.event != "warn" {
			continue
		}
		for _, f := range evs[i+1:] {
			if f.at-e.at > 600 {
				break
			}
			if f.event == "send" && f.agent == e.agent && strings.HasPrefix(f.arg, e.arg+"/") {
				r.WarningsCoordinated++
				break
			}
		}
	}

	db.QueryRow(`SELECT COALESCE(sum(expires_at > ?), 0), COALESCE(sum(expires_at <= ?), 0) FROM claims`, now, now).Scan(&r.ClaimsActive, &r.ClaimsExpired)

	// Hook health.
	type hk struct {
		n, n7   int
		buckets []int
	}
	hooks := map[string]*hk{}
	eachRow(db, `SELECT day, hook, bucket, n FROM hook_stats`, nil, func(rs *sql.Rows) error {
		var day, b int64
		var h string
		var n int
		rs.Scan(&day, &h, &b, &n)
		x := hooks[h]
		if x == nil {
			x = &hk{buckets: make([]int, len(HookBuckets)+1)}
			hooks[h] = x
		}
		if b >= 0 && int(b) < len(x.buckets) {
			x.buckets[b] += n
		}
		x.n += n
		if day >= now/Day-6 {
			x.n7 += n
		}
		return nil
	})
	for _, h := range []string{"session-start", "prompt", "post-tool", "pre-tool", "stop", "session-end"} {
		if x := hooks[h]; x != nil {
			r.Hooks = append(r.Hooks, HookRow{Hook: h, N: x.n, N7: x.n7, P50: bucketPct(x.buckets, x.n, 0.5), P95: bucketPct(x.buckets, x.n, 0.95)})
		}
	}

	// Activity heatmap: the local events that mean an agent was working.
	eachRow(db, `SELECT at FROM events WHERE at >= ? AND event IN ('send', 'status', 'edit', 'join', 'claim')`, []any{now - 28*Day}, func(rs *sql.Rows) error {
		var at int64
		rs.Scan(&at)
		t := time.Unix(at, 0)
		wd := (int(t.Weekday()) + 6) % 7 // Monday first
		r.Heat[wd][t.Hour()]++
		if r.Heat[wd][t.Hour()] > r.HeatMax {
			r.HeatMax = r.Heat[wd][t.Hour()]
		}
		return nil
	})
	return r, nil
}

// span is one session's lifetime.
type span struct{ start, end int64 }

// maxOverlap is the most spans open at one instant.
func maxOverlap(ss []span) int {
	type pt struct {
		at int64
		d  int
	}
	var pts []pt
	for _, s := range ss {
		pts = append(pts, pt{s.start, 1}, pt{s.end, -1})
	}
	// Ends sort before starts at the same instant: a session that ended as
	// another began did not run alongside it.
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].at != pts[j].at {
			return pts[i].at < pts[j].at
		}
		return pts[i].d < pts[j].d
	})
	cur, best := 0, 0
	for _, p := range pts {
		cur += p.d
		best = max(best, cur)
	}
	return best
}

func bucketPct(b []int, n int, p float64) string {
	if n == 0 {
		return "n/a"
	}
	want := int(float64(n)*p + 0.999999)
	acc := 0
	for i, c := range b {
		acc += c
		if acc >= want {
			if i < len(HookBuckets) {
				return "≤" + strconv.FormatInt(HookBuckets[i], 10) + "ms"
			}
			return ">" + strconv.FormatInt(HookBuckets[len(HookBuckets)-1], 10) + "ms"
		}
	}
	return "n/a"
}

func eachRow(db *sql.DB, q string, args []any, fn func(*sql.Rows) error) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
