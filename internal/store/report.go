package store

import (
	"database/sql"
	"sort"
	"strings"
	"time"
)

// Report is every number stats and the dashboard show. It is computed from
// the events table and the current state of the other tables, nothing else.
// Messages imported from the shell version have no read or notice history,
// so timing and funnel numbers count only mail sent through this version.
type Report struct {
	Now      int64
	LogSince int64 // oldest event, 0 when there are none

	Mailboxes, Retired, Live, LiveWithStatus int

	Unread, UnreadOver1d, Archived int
	ReadLatency                    []int64 // seconds from send to first read, sorted
	ReadLatencyHist                []Bucket

	Totals, Last7 map[string]int // event counts by name

	Funnel Funnel

	Aging        []Bucket // unread by age
	OldestUnread []Waiting

	Received, Replied int
	ReplyLatency      []int64 // seconds, sorted

	SharedMailboxes  int    // worktrees that had more than one session at once
	MaxConcurrency   int    // the most sessions one worktree had at once
	MaxConcurrentBox string // which one
	UnreadShared     int    // unread mail sitting in shared mailboxes
	LatencySingle    []int64
	LatencyShared    []int64

	NoticesWithSession  int // notices that a hook could attribute to a session
	NoticesUnacted      int // ... after which that session read or archived nothing within 30 min
	NoticesActedArchive int // notices followed by any archive by that agent within 30 min (the shell metric)
	WarningsCoordinated int // collision warnings followed by a send to that peer within 10 min
	ClaimsActive        int
	ClaimsExpired       int
	ParticipatingAgents int
	Agents              []AgentRow
	Hooks               []HookRow
	Days                []DayRow // the last 30 UTC days, oldest first
	Heat                [7][24]int
	HeatMax             int
	TopSenders          []Count
	TopRecipients       []Count
	TopPairs            []Count
}

// Bucket is one bar of a histogram.
type Bucket struct {
	Label string
	N     int
}

// Funnel follows mail from send to reply.
type Funnel struct {
	Sent, Noticed, Read, Replied int
	ByChannel                    map[string]int
}

// Waiting is an unread message, described without its body.
type Waiting struct {
	ID       int64
	To, From string
	Age      int64
	Gone     bool // the recipient is off the roster
}

// AgentRow is one line of the per-agent table.
type AgentRow struct {
	Name           string
	Sent, Received int
	Archived       int
	Unread         int
	MedianRead     int64 // -1 when there is no sample
	Sessions       int
	MaxConcurrent  int
	LastSeen       int64
	Status         string
	OnRoster       bool
	Retired        bool
	Gone           bool // receiving mail but not on the roster
}

// HookRow is one hook's invocation count and duration percentiles.
type HookRow struct {
	Hook     string
	N, N7    int
	P50, P95 string
}

// DayRow is one UTC day of activity.
type DayRow struct {
	Day                                 int64 // days since the epoch
	Send, Read, Notify, Edit, Warn, All int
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

// Median of a sorted slice, -1 when empty.
func Median(s []int64) int64 {
	if len(s) == 0 {
		return -1
	}
	return s[(len(s)-1)/2]
}

// Percentile by nearest rank on a sorted slice, -1 when empty.
func Percentile(s []int64, p float64) int64 {
	if len(s) == 0 {
		return -1
	}
	k := int(float64(len(s))*p + 0.999999)
	if k < 1 {
		k = 1
	}
	if k > len(s) {
		k = len(s)
	}
	return s[k-1]
}

type ev struct {
	at      int64
	event   string
	agent   string
	session string
	msgID   int64
	arg     string
}

// Report computes every metric. It reads; it never writes.
func (s *Store) Report(now int64) (*Report, error) {
	r := &Report{Now: now, Totals: map[string]int{}, Last7: map[string]int{}, Funnel: Funnel{ByChannel: map[string]int{}}}
	db := s.DB

	var since sql.NullInt64
	db.QueryRow(`SELECT min(at) FROM events`).Scan(&since)
	r.LogSince = nullInt(since)

	// Event totals.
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
	eachRow(db, `SELECT arg, count(*) FROM events WHERE event = 'notify' AND arg IN ('prompt','post-tool','session-start') GROUP BY arg`, nil, func(rs *sql.Rows) error {
		var c string
		var n int
		rs.Scan(&c, &n)
		r.Funnel.ByChannel[c] = n
		return nil
	})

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
			r.SharedMailboxes++
		}
		if maxConc[a] > r.MaxConcurrency || (maxConc[a] == r.MaxConcurrency && a < r.MaxConcurrentBox) {
			r.MaxConcurrency, r.MaxConcurrentBox = maxConc[a], a
		}
	}
	rows := map[string]*AgentRow{}
	for _, a := range agents {
		row := &AgentRow{Name: a.Name, Status: a.Status, Retired: a.Retired, MedianRead: -1,
			Sessions: len(sessions[a.Name]), MaxConcurrent: maxConc[a.Name]}
		row.OnRoster = !a.Retired && a.JoinedAt > now-BoardAge
		row.LastSeen = max(a.JoinedAt, lastSeen[a.Name], a.StatusAt)
		rows[a.Name] = row
		if a.Retired {
			r.Retired++
			continue
		}
		r.Mailboxes++
		if row.OnRoster {
			r.Live++
			if a.Status != "" {
				r.LiveWithStatus++
			}
		}
	}

	// Messages: unread aging, latency, funnel, replies.
	type mrow struct {
		id, created, read, archived int64
		to, from, via               string
		legacy, replied             bool
		replyAt                     int64
	}
	var msgs []mrow
	err = eachRow(db, `SELECT m.id, m.to_agent, m.from_agent, m.created_at, COALESCE(m.read_at, 0), COALESCE(m.archived_at, 0),
			COALESCE(m.noticed_via, ''), m.legacy_name IS NOT NULL,
			(SELECT min(c.created_at) FROM messages c WHERE c.reply_to = m.id AND c.from_agent = m.to_agent)
		FROM messages m ORDER BY m.id`, nil, func(rs *sql.Rows) error {
		var m mrow
		var replyAt sql.NullInt64
		if err := rs.Scan(&m.id, &m.to, &m.from, &m.created, &m.read, &m.archived, &m.via, &m.legacy, &replyAt); err != nil {
			return err
		}
		m.replied, m.replyAt = replyAt.Valid, replyAt.Int64
		msgs = append(msgs, m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	agingEdges := []struct {
		label string
		max   int64
	}{{"under 1h", 3600}, {"1-24h", Day}, {"1-7d", 7 * Day}, {"over 7d", 1 << 62}}
	r.Aging = make([]Bucket, len(agingEdges))
	for i, e := range agingEdges {
		r.Aging[i].Label = e.label
	}
	latEdges := []struct {
		label string
		max   int64
	}{{"<1m", 60}, {"1-5m", 300}, {"5-15m", 900}, {"15-60m", 3600}, {"1-4h", 4 * 3600}, {"4-24h", Day}, {">1d", 1 << 62}}
	r.ReadLatencyHist = make([]Bucket, len(latEdges))
	for i, e := range latEdges {
		r.ReadLatencyHist[i].Label = e.label
	}
	perRead := map[string][]int64{}
	var waiting []Waiting
	for _, m := range msgs {
		if row := rows[m.to]; row != nil {
			row.Received++
			if m.archived > 0 {
				row.Archived++
			}
		}
		if row := rows[m.from]; row != nil {
			row.Sent++
		}
		if m.archived == 0 {
			r.Unread++
			age := now - m.created
			if age > Day {
				r.UnreadOver1d++
			}
			for i, e := range agingEdges {
				if age < e.max {
					r.Aging[i].N++
					break
				}
			}
			gone := rows[m.to] != nil && !rows[m.to].OnRoster
			waiting = append(waiting, Waiting{ID: m.id, To: m.to, From: m.from, Age: age, Gone: gone})
			if row := rows[m.to]; row != nil {
				row.Unread++
				if maxConc[m.to] > 1 {
					r.UnreadShared++
				}
			}
		} else {
			r.Archived++
		}
		if m.legacy {
			continue
		}
		// The funnel is nested: a message read through `check` without a
		// notice still reached its recipient, so it counts as noticed too.
		r.Funnel.Sent++
		if m.via != "" || m.read > 0 {
			r.Funnel.Noticed++
		}
		if m.read > 0 {
			r.Funnel.Read++
			d := max(m.read-m.created, 0)
			r.ReadLatency = append(r.ReadLatency, d)
			perRead[m.to] = append(perRead[m.to], d)
			if maxConc[m.to] > 1 {
				r.LatencyShared = append(r.LatencyShared, d)
			} else {
				r.LatencySingle = append(r.LatencySingle, d)
			}
			for i, e := range latEdges {
				if d < e.max {
					r.ReadLatencyHist[i].N++
					break
				}
			}
		}
		if m.to != m.from {
			r.Received++
			if m.replied {
				r.Replied++
				if m.read > 0 {
					r.Funnel.Replied++
				}
				r.ReplyLatency = append(r.ReplyLatency, max(m.replyAt-m.created, 0))
			}
		}
	}
	for _, s := range [][]int64{r.ReadLatency, r.LatencySingle, r.LatencyShared, r.ReplyLatency} {
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	}
	for name, l := range perRead {
		sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
		if row := rows[name]; row != nil {
			row.MedianRead = Median(l)
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].Age > waiting[j].Age })
	if len(waiting) > 8 {
		waiting = waiting[:8]
	}
	r.OldestUnread = waiting

	// Correlated events: notices against reads, warnings against sends.
	var evs []ev
	err = eachRow(db, `SELECT at, event, agent, session, COALESCE(msg_id, 0), arg FROM events
		WHERE event IN ('notify', 'read', 'archive', 'warn', 'send') ORDER BY at, id`, nil, func(rs *sql.Rows) error {
		var e ev
		if err := rs.Scan(&e.at, &e.event, &e.agent, &e.session, &e.msgID, &e.arg); err != nil {
			return err
		}
		evs = append(evs, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, e := range evs {
		switch e.event {
		case "notify":
			archived, sessionActed := false, false
			for _, f := range evs[i+1:] {
				if f.at-e.at > 1800 {
					break
				}
				if f.agent != e.agent {
					continue
				}
				if f.event == "archive" {
					archived = true
				}
				if (f.event == "read" || f.event == "archive") && e.session != "" && f.session == e.session {
					sessionActed = true
				}
			}
			if archived {
				r.NoticesActedArchive++
			}
			if e.session != "" {
				r.NoticesWithSession++
				if !sessionActed {
					r.NoticesUnacted++
				}
			}
		case "warn":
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
	}

	// Claims.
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

	// Daily series, heatmap and top lists.
	today := now / Day
	r.Days = make([]DayRow, 30)
	for i := range r.Days {
		r.Days[i].Day = today - 29 + int64(i)
	}
	eachRow(db, `SELECT at / 86400, event, count(*) FROM events WHERE at >= ? GROUP BY 1, 2`, []any{(today - 29) * Day}, func(rs *sql.Rows) error {
		var d int64
		var e string
		var n int
		rs.Scan(&d, &e, &n)
		i := d - (today - 29)
		if i < 0 || i >= 30 {
			return nil
		}
		row := &r.Days[i]
		switch e {
		case "send":
			row.Send += n
		case "read":
			row.Read += n
		case "notify", "block":
			row.Notify += n
		case "edit":
			row.Edit += n
		case "warn":
			row.Warn += n
		}
		row.All += n
		return nil
	})
	eachRow(db, `SELECT at FROM events WHERE at >= ? AND event IN ('send', 'read', 'archive', 'status', 'edit', 'join')`, []any{now - 28*Day}, func(rs *sql.Rows) error {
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
	senders, recips, pairs := map[string]int{}, map[string]int{}, map[string]int{}
	eachRow(db, `SELECT agent, arg FROM events WHERE event = 'send'`, nil, func(rs *sql.Rows) error {
		var a, arg string
		rs.Scan(&a, &arg)
		to, _, _ := strings.Cut(arg, "/")
		senders[a]++
		recips[to]++
		pairs[a+" → "+to]++
		return nil
	})
	r.TopSenders, r.TopRecipients, r.TopPairs = top(senders, 10), top(recips, 10), top(pairs, 8)

	for _, row := range rows {
		row.Gone = !row.OnRoster && row.Unread > 0
		if row.OnRoster || row.Sent > 0 || row.Received > 0 || row.Sessions > 0 {
			r.Agents = append(r.Agents, *row)
		}
	}
	r.ParticipatingAgents = len(r.Agents)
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
				return "≤" + itoa(HookBuckets[i]) + "ms"
			}
			return ">" + itoa(HookBuckets[len(HookBuckets)-1]) + "ms"
		}
	}
	return "n/a"
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

func top(m map[string]int, n int) []Count {
	out := make([]Count, 0, len(m))
	for k, v := range m {
		out = append(out, Count{k, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Label < out[j].Label
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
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
