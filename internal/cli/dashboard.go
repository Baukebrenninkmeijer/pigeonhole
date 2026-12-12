package cli

import (
	_ "embed"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

//go:embed dashboard.tmpl
var dashboardTmpl string

// dashboard writes the report as one self-contained HTML page: inline CSS
// and SVG, no scripts, no network. Every value goes through html/template,
// so an agent name or status cannot inject markup. It prints the path.
func (a *App) dashboard() error {
	r, err := a.report()
	if err != nil {
		return err
	}
	out := filepath.Join(store.HoleDir(a.Home), "dashboard.html")
	if err := writeDashboard(out, r, a.Now()); err != nil {
		return fmt.Errorf("cannot write %s: %w", out, err)
	}
	fmt.Fprintln(a.Stdout, out)
	return nil
}

func writeDashboard(path string, r *store.Report, now time.Time) error {
	t, err := template.New("d").Funcs(template.FuncMap{
		"dur": dur,
		"ago": func(t int64) string {
			if t <= 0 {
				return "never"
			}
			return hms(r.Now-t) + " ago"
		},
		"pct": func(a, b int) string { return pct(a, b) },
	}).Parse(dashboardTmpl)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := t.Execute(f, buildView(r, now)); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// view is the report with chart geometry precomputed, so the template only
// places numbers.
type view struct {
	R         *store.Report
	Version   string
	Generated string
	LogSince  string
	HasEvents bool
	HasMail   bool

	TTRMedian, TTRP90 string
	ReadRate          string
	ReplyRate         string
	ReplyMedian       string

	Funnel   []funnelStep
	Channels []store.Count

	Trend trendChart
	TTR   barChart
	Aging []agingBar
	Heat  heatmap

	WarnAnswered string
	Hooks        []hookBar
	Agents       []store.AgentRow
	MoreAgents   int
	LatSingle    string
	LatShared    string
}

type funnelStep struct {
	Label   string
	N       int
	Width   int // percent of sent
	OfPrev  string
	OfTotal string
}

type trendChart struct {
	W, H                 int
	SendArea, ReadLine   string
	SendLine             string
	Grid                 []gridLine
	XLabels              []axisLabel
	Empty                bool
	TotalSend, TotalRead int
	LastX, LastSendY     float64
}

type gridLine struct {
	Y     float64
	Label string
}

type axisLabel struct {
	X     float64
	Label string
}

type barChart struct {
	W, H  int
	Bars  []bar
	Empty bool
}

type bar struct {
	X, Y, W, H float64
	LX, LY     float64
	Label      string
	N          int
	Hot        bool
}

type agingBar struct {
	Label string
	N     int
	Width int
	Hot   bool
}

type heatmap struct {
	W, H   int
	Cells  []heatCell
	Rows   []axisLabel
	Cols   []axisLabel
	Empty  bool
	Legend []int
}

type heatCell struct {
	X, Y  float64
	Level int
	Title string
}

type hookBar struct {
	store.HookRow
	Width int
}

func buildView(r *store.Report, now time.Time) view {
	v := view{
		R:         r,
		Version:   Version,
		Generated: now.Format("Mon 2 Jan 2006, 15:04 MST"),
		HasEvents: r.LogSince > 0,
		HasMail:   r.Funnel.Sent > 0 || r.Unread > 0 || r.Archived > 0,
		TTRMedian: dur(store.Median(r.ReadLatency)),
		TTRP90:    dur(store.Percentile(r.ReadLatency, 0.9)),
		ReadRate:  pct(r.Archived, r.Archived+r.Unread),
		ReplyRate: pct(r.Replied, r.Received),
		LatSingle: dur(store.Median(r.LatencySingle)),
		LatShared: dur(store.Median(r.LatencyShared)),
	}
	v.ReplyMedian = dur(store.Median(r.ReplyLatency))
	if r.LogSince > 0 {
		v.LogSince = time.Unix(r.LogSince, 0).Format("2 Jan 2006")
	}
	v.WarnAnswered = pct(r.WarningsCoordinated, r.Totals["warn"])

	f := r.Funnel
	steps := []struct {
		label string
		n     int
	}{{"sent", f.Sent}, {"noticed", f.Noticed}, {"read", f.Read}, {"replied", f.Replied}}
	for i, s := range steps {
		st := funnelStep{Label: s.label, N: s.n, Width: max(store.Pct(s.n, f.Sent), 0), OfTotal: pct(s.n, f.Sent)}
		if i > 0 {
			st.OfPrev = pct(s.n, steps[i-1].n)
		}
		v.Funnel = append(v.Funnel, st)
	}
	v.Channels = []store.Count{
		{Label: "prompt", N: f.ByChannel["prompt"]},
		{Label: "after a tool call", N: f.ByChannel["post-tool"]},
		{Label: "blocked stop", N: r.Totals["block"]},
		{Label: "session start", N: f.ByChannel["session-start"]},
	}

	v.Trend = buildTrend(r.Days)
	v.TTR = buildBars(r.ReadLatencyHist, 360, 180)
	maxAge := 0
	for _, b := range r.Aging {
		maxAge = max(maxAge, b.N)
	}
	for i, b := range r.Aging {
		w := 0
		if maxAge > 0 {
			w = b.N * 100 / maxAge
		}
		v.Aging = append(v.Aging, agingBar{Label: b.Label, N: b.N, Width: w, Hot: i == len(r.Aging)-1 && b.N > 0})
	}
	v.Heat = buildHeat(r)

	maxRuns := 0
	for _, h := range r.Hooks {
		maxRuns = max(maxRuns, h.N)
	}
	for _, h := range r.Hooks {
		v.Hooks = append(v.Hooks, hookBar{HookRow: h, Width: h.N * 100 / max(maxRuns, 1)})
	}
	v.Agents = r.Agents
	if len(v.Agents) > 40 {
		v.MoreAgents = len(v.Agents) - 40
		v.Agents = v.Agents[:40]
	}
	return v
}

func buildTrend(days []store.DayRow) trendChart {
	c := trendChart{W: 720, H: 220}
	const padL, padR, padT, padB = 40.0, 14.0, 14.0, 30.0
	maxV := 0
	for _, d := range days {
		maxV = max(maxV, d.Send, d.Read)
		c.TotalSend += d.Send
		c.TotalRead += d.Read
	}
	c.Empty = maxV == 0
	top := niceCeil(max(maxV, 1))
	n := len(days)
	if n < 2 {
		c.Empty = true
		return c
	}
	iw := float64(c.W) - padL - padR
	ih := float64(c.H) - padT - padB
	x := func(i int) float64 { return padL + float64(i)*iw/float64(n-1) }
	y := func(v int) float64 { return padT + ih*(1-float64(v)/float64(top)) }
	base := padT + ih
	var area, line, read strings.Builder
	fmt.Fprintf(&area, "M%.1f,%.1f", x(0), base)
	for i, d := range days {
		fmt.Fprintf(&area, " L%.1f,%.1f", x(i), y(d.Send))
		sep := " "
		if i == 0 {
			sep = ""
		}
		fmt.Fprintf(&line, "%s%.1f,%.1f", sep, x(i), y(d.Send))
		fmt.Fprintf(&read, "%s%.1f,%.1f", sep, x(i), y(d.Read))
	}
	fmt.Fprintf(&area, " L%.1f,%.1f Z", x(n-1), base)
	c.SendArea, c.SendLine, c.ReadLine = area.String(), line.String(), read.String()
	c.LastX, c.LastSendY = x(n-1), y(days[n-1].Send)
	for _, g := range []int{0, top / 2, top} {
		c.Grid = append(c.Grid, gridLine{Y: y(g), Label: fmt.Sprint(g)})
	}
	for i := 0; i < n; i += 7 {
		j := n - 1 - i // label from the right so today is always marked
		c.XLabels = append(c.XLabels, axisLabel{X: x(j), Label: time.Unix(days[j].Day*store.Day, 0).UTC().Format("2 Jan")})
	}
	return c
}

// niceCeil rounds up to 2, 4, 6 or 10 times a power of ten: a readable top
// gridline, and even, so the middle gridline is a whole number.
func niceCeil(v int) int {
	p := 1
	for {
		for _, m := range []int{2, 4, 6, 10} {
			if v <= m*p {
				return m * p
			}
		}
		p *= 10
	}
}

func buildBars(b []store.Bucket, w, h int) barChart {
	c := barChart{W: w, H: h}
	const padL, padR, padT, padB = 8.0, 8.0, 20.0, 26.0
	maxV := 0
	for _, x := range b {
		maxV = max(maxV, x.N)
	}
	c.Empty = maxV == 0
	n := float64(len(b))
	slot := (float64(w) - padL - padR) / n
	ih := float64(h) - padT - padB
	for i, x := range b {
		bh := 0.0
		if maxV > 0 {
			bh = ih * float64(x.N) / float64(maxV)
		}
		if x.N > 0 && bh < 2 {
			bh = 2
		}
		bx := padL + float64(i)*slot + slot*0.14
		bw := slot * 0.72
		c.Bars = append(c.Bars, bar{
			X: bx, W: bw, Y: padT + ih - bh, H: bh,
			LX: bx + bw/2, LY: float64(h) - 8,
			Label: x.Label, N: x.N, Hot: i == len(b)-1 && x.N > 0,
		})
	}
	return c
}

func buildHeat(r *store.Report) heatmap {
	const cell, gap, padL, padT = 22.0, 3.0, 34.0, 18.0
	hm := heatmap{Empty: r.HeatMax == 0, Legend: []int{0, 1, 2, 3, 4, 5}}
	hm.W = int(padL + 24*(cell+gap))
	hm.H = int(padT + 7*(cell+gap))
	days := []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
	for d := 0; d < 7; d++ {
		hm.Rows = append(hm.Rows, axisLabel{X: padT + float64(d)*(cell+gap) + cell*0.7, Label: days[d]})
		for h := 0; h < 24; h++ {
			n := r.Heat[d][h]
			lvl := 0
			if n > 0 && r.HeatMax > 0 {
				lvl = 1 + (n*5-1)/r.HeatMax // 1..5
				lvl = min(lvl, 5)
			}
			hm.Cells = append(hm.Cells, heatCell{
				X: padL + float64(h)*(cell+gap), Y: padT + float64(d)*(cell+gap), Level: lvl,
				Title: fmt.Sprintf("%s %02d:00, %d event(s)", days[d], h, n),
			})
		}
	}
	for _, h := range []int{0, 6, 12, 18, 23} {
		hm.Cols = append(hm.Cols, axisLabel{X: padL + float64(h)*(cell+gap) + cell/2, Label: fmt.Sprintf("%02d", h)})
	}
	return hm
}
